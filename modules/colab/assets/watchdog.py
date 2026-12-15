import base64
import contextlib
import datetime
import json
import os
import struct
import time
import urllib.parse
import urllib.request
import uuid

BOOT_CFG_PATH = "/tmp/gateway_boot.json"
TEMP_DIR = "/content/ComfyUI/temp"
OUTPUT_DIR = "/content/ComfyUI/output"
HEARTBEAT_FILE = "/tmp/gateway_heartbeat"
RESCUE_MAGIC = b"CGW1"


def log(msg: str) -> None:
    ts = datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%d %H:%M:%S")
    print(f"[watchdog {ts}] {msg}", flush=True)


def find_tbe_addr() -> str:
    addr = os.environ.get("TBE_RUNTIME_ADDR", "").strip()
    if addr:
        return addr
    try:
        for pid in os.listdir("/proc"):
            if not pid.isdigit():
                continue
            try:
                with open(f"/proc/{pid}/environ", "rb") as env_fp:
                    raw = env_fp.read()
                for entry in raw.split(b"\x00"):
                    if entry.startswith(b"TBE_RUNTIME_ADDR="):
                        val = entry.split(b"=", 1)[1].decode("utf-8", errors="ignore").strip()
                        if val:
                            return val
            except Exception:
                continue
    except Exception:
        pass
    return ""


def comfy_is_busy() -> bool:
    try:
        with urllib.request.urlopen("http://127.0.0.1:8188/queue", timeout=3) as resp:
            data = json.loads(resp.read().decode("utf-8"))
            running = data.get("queue_running") or []
            pending = data.get("queue_pending") or []
            return len(running) > 0 or len(pending) > 0
    except Exception:
        return False


def latest_comfy_prompt_id() -> str:
    try:
        with urllib.request.urlopen("http://127.0.0.1:8188/history?max_items=1", timeout=3) as resp:
            data = json.loads(resp.read().decode("utf-8"))
            if isinstance(data, dict) and data:
                return ",".join(sorted(str(k) for k in data))
    except Exception:
        pass
    return ""


def latest_activity_mtime() -> float:
    latest = 0.0
    if os.path.exists(HEARTBEAT_FILE):
        with contextlib.suppress(Exception):
            latest = max(latest, os.path.getmtime(HEARTBEAT_FILE))
    for scan_dir in (OUTPUT_DIR, TEMP_DIR):
        if not os.path.isdir(scan_dir):
            continue
        try:
            for root, _, files in os.walk(scan_dir):
                for name in files:
                    if name.startswith("."):
                        continue
                    latest = max(latest, os.path.getmtime(os.path.join(root, name)))
        except Exception:
            pass
    return latest


def collect_unfetched_outputs() -> list[tuple[str, str]]:
    found: list[tuple[str, str]] = []
    if not os.path.isdir(OUTPUT_DIR):
        return found
    for root, _, files in os.walk(OUTPUT_DIR):
        for name in files:
            if name.startswith("ComfyUI_temp_") or name.startswith("."):
                continue
            full = os.path.join(root, name)
            rel = os.path.relpath(full, OUTPUT_DIR).replace("\\", "/")
            found.append((full, rel))
    return found


def encrypt_cgw1(orig_rel: str, data: bytes, key_b64: str) -> bytes:
    from cryptography.hazmat.primitives.ciphers.aead import AESGCM

    key = base64.b64decode(key_b64)
    name_bytes = orig_rel.encode("utf-8")
    plain = struct.pack(">H", len(name_bytes)) + name_bytes + data
    nonce = os.urandom(12)
    ct = AESGCM(key).encrypt(nonce, plain, RESCUE_MAGIC)
    return RESCUE_MAGIC + nonce + ct


def drive_access_token(oauth: dict) -> str:
    body = urllib.parse.urlencode({
        "client_id": oauth["client_id"],
        "client_secret": oauth["client_secret"],
        "refresh_token": oauth["refresh_token"],
        "grant_type": "refresh_token",
    }).encode("utf-8")
    req = urllib.request.Request(
        "https://oauth2.googleapis.com/token",
        data=body,
        headers={"Content-Type": "application/x-www-form-urlencoded"},
        method="POST",
    )
    with urllib.request.urlopen(req, timeout=30) as resp:
        return json.loads(resp.read().decode("utf-8"))["access_token"]


def drive_ensure_folder(token: str, path_str: str) -> str:
    parent = "root"
    for part in [p for p in path_str.strip("/").split("/") if p]:
        esc = part.replace("\\", "\\\\").replace("'", "\\'")
        q = f"'{parent}' in parents and name = '{esc}' and mimeType = 'application/vnd.google-apps.folder' and trashed = false"
        params = urllib.parse.urlencode({"q": q, "fields": "files(id)", "pageSize": "1"})
        req = urllib.request.Request(
            f"https://www.googleapis.com/drive/v3/files?{params}",
            headers={"Authorization": f"Bearer {token}"},
        )
        with urllib.request.urlopen(req, timeout=30) as resp:
            files = json.loads(resp.read().decode("utf-8")).get("files") or []
        if files:
            parent = files[0]["id"]
            continue
        meta = json.dumps({
            "name": part,
            "mimeType": "application/vnd.google-apps.folder",
            "parents": [parent],
        }).encode("utf-8")
        creq = urllib.request.Request(
            "https://www.googleapis.com/drive/v3/files?fields=id",
            data=meta,
            headers={
                "Authorization": f"Bearer {token}",
                "Content-Type": "application/json; charset=UTF-8",
            },
            method="POST",
        )
        with urllib.request.urlopen(creq, timeout=30) as resp:
            parent = json.loads(resp.read().decode("utf-8"))["id"]
    return parent


def drive_upload_bytes(token: str, folder_id: str, filename: str, payload: bytes) -> None:
    boundary = f"cgw_{uuid.uuid4().hex}"
    meta = json.dumps({"name": filename, "parents": [folder_id]}).encode("utf-8")
    body = (
        f"--{boundary}\r\n"
        f"Content-Type: application/json; charset=UTF-8\r\n\r\n"
    ).encode("utf-8") + meta + (
        f"\r\n--{boundary}\r\n"
        f"Content-Type: application/octet-stream\r\n\r\n"
    ).encode("utf-8") + payload + f"\r\n--{boundary}--\r\n".encode("utf-8")
    req = urllib.request.Request(
        "https://www.googleapis.com/upload/drive/v3/files?uploadType=multipart&fields=id",
        data=body,
        headers={
            "Authorization": f"Bearer {token}",
            "Content-Type": f"multipart/related; boundary={boundary}",
        },
        method="POST",
    )
    with urllib.request.urlopen(req, timeout=120) as resp:
        resp.read()


def rescue_outputs(cfg: dict) -> None:
    items = collect_unfetched_outputs()
    if not items:
        log("No unfetched outputs; skipping rescue.")
        return

    oauth = cfg.get("drive_oauth") or {}
    rescue_dir = str(cfg.get("rescue_drive_dir", "")).strip()
    rescue_key = str(cfg.get("rescue_key_b64", "")).strip()
    if not (oauth.get("refresh_token") and rescue_dir and rescue_key):
        log("Encrypted rescue credentials not configured; refusing plaintext cloud upload.")
        return

    try:
        token = drive_access_token(oauth)
        stamp = datetime.datetime.now(datetime.timezone.utc).strftime("%Y%m%d_%H%M%S")
        folder_id = drive_ensure_folder(token, f"{rescue_dir}/rescue/{stamp}")
        for full_path, rel_path in items:
            with open(full_path, "rb") as f:
                raw = f.read()
            enc = encrypt_cgw1(rel_path, raw, rescue_key)
            opaque = f"{uuid.uuid4().hex}.cenc"
            drive_upload_bytes(token, folder_id, opaque, enc)
            os.remove(full_path)
            log(f"Rescued encrypted output -> {rescue_dir}/rescue/{stamp}/{opaque}")
        log(f"Encrypted rescue complete ({len(items)} file(s)).")
    except Exception as exc:
        log(f"Encrypted rescue failed: {exc}")


def cleanup_credentials() -> None:
    for path in (BOOT_CFG_PATH, "/tmp/rclone.conf"):
        try:
            if os.path.exists(path):
                os.remove(path)
        except Exception:
            pass


def unassign_runtime() -> None:
    addr = find_tbe_addr()
    if addr:
        url = f"http://{addr}/unassign"
        log(f"Requesting runtime unassign via POST {url}...")
        req = urllib.request.Request(url, data=b"", method="POST")
        try:
            with urllib.request.urlopen(req, timeout=15) as resp:
                log(f"Unassign HTTP status: {resp.status}")
                return
        except Exception as exc:
            log(f"Direct TBE unassign failed: {exc}")

    try:
        from google.colab import runtime
        log("Calling google.colab.runtime.unassign()...")
        runtime.unassign()
    except Exception as exc:
        log(f"Fallback runtime.unassign() failed: {exc}")


def main() -> None:
    cfg = {}
    if os.path.exists(BOOT_CFG_PATH):
        with contextlib.suppress(Exception), open(BOOT_CFG_PATH, "r", encoding="utf-8") as cfg_fp:
            cfg = json.load(cfg_fp)

    idle_limit = int(cfg.get("remote_idle_seconds", 780))
    grace_limit = int(cfg.get("remote_grace_seconds", 600))
    hard_max = int(cfg.get("hard_max_seconds", 0) or 0)

    start_time = time.time()
    last_active = start_time
    last_prompt_sig = latest_comfy_prompt_id()
    hard_label = f"{hard_max}s" if hard_max > 0 else "unlimited"
    log(
        f"Started: idle={idle_limit}s grace={grace_limit}s hard_max={hard_label} "
        f"rescue_enabled={bool(cfg.get('rescue_key_b64'))} tbe={find_tbe_addr() or '(missing)'}"
    )

    while True:
        time.sleep(20)
        now = time.time()

        if comfy_is_busy():
            last_active = now

        cur_prompt_sig = latest_comfy_prompt_id()
        if cur_prompt_sig and cur_prompt_sig != last_prompt_sig:
            last_prompt_sig = cur_prompt_sig
            last_active = now

        mtime = latest_activity_mtime()
        if mtime > last_active:
            last_active = mtime

        uptime = now - start_time
        idle = now - last_active

        if hard_max > 0 and uptime >= hard_max:
            log(f"Hard max uptime reached ({int(uptime)}s >= {hard_max}s).")
            break

        if uptime >= grace_limit and idle >= idle_limit:
            log(f"Idle timeout reached (idle={int(idle)}s >= {idle_limit}s).")
            break

    rescue_outputs(cfg)
    cleanup_credentials()
    unassign_runtime()


if __name__ == "__main__":
    main()
