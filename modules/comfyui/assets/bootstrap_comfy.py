import json
import os
import re
import shutil
import subprocess
import sys
import threading
import time
import urllib.parse
import urllib.request

BOOT_CFG_PATH = "/tmp/gateway_boot.json"
COMFY_DIR = "/content/ComfyUI"
_LOG_LOCK = threading.Lock()
_SECRET_RE = re.compile(r"(Bearer\s+)\S+", re.IGNORECASE)


def _redact(text: str) -> str:
    return _SECRET_RE.sub(r"\1<redacted>", text)


def log(msg: str) -> None:
    with _LOG_LOCK:
        print(f"[bootstrap] {_redact(msg)}", flush=True)


def run(cmd: list[str], check: bool = True, stream: bool = True, **kwargs) -> subprocess.CompletedProcess:
    log(f"$ {' '.join(_redact(c) for c in cmd)}")
    kwargs.setdefault("stdin", subprocess.DEVNULL)
    if not stream:
        return subprocess.run(cmd, check=check, **kwargs)

    proc = subprocess.Popen(
        cmd,
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
        text=True,
        errors="replace",
        **kwargs,
    )
    assert proc.stdout is not None
    collected: list[str] = []
    for raw_line in proc.stdout:
        line = raw_line.strip()
        if line:
            collected.append(line)
            log(f"  {line}")
    rc = proc.wait()
    if check and rc != 0:
        tail = "\n".join(collected[-25:])
        raise subprocess.CalledProcessError(rc, cmd, output=tail)
    return subprocess.CompletedProcess(cmd, rc, stdout="\n".join(collected))


class GDriveClient:
    """Pure-Python Google Drive API v3 client using stdlib urllib (zero rclone binary)."""

    def __init__(self, client_id: str, client_secret: str, refresh_token: str) -> None:
        self.client_id = client_id
        self.client_secret = client_secret
        self.refresh_token = refresh_token
        self._token = ""
        self._token_exp = 0.0
        self._lock = threading.Lock()

    def _access_token(self) -> str:
        with self._lock:
            if self._token and time.time() < self._token_exp - 60:
                return self._token
            body = urllib.parse.urlencode({
                "client_id": self.client_id,
                "client_secret": self.client_secret,
                "refresh_token": self.refresh_token,
                "grant_type": "refresh_token",
            }).encode("utf-8")
            req = urllib.request.Request(
                "https://oauth2.googleapis.com/token",
                data=body,
                headers={"Content-Type": "application/x-www-form-urlencoded"},
                method="POST",
            )
            with urllib.request.urlopen(req, timeout=30) as resp:
                data = json.loads(resp.read().decode("utf-8"))
            self._token = data["access_token"]
            self._token_exp = time.time() + float(data.get("expires_in", 3600))
            return self._token

    def _api_json(self, url: str) -> dict:
        req = urllib.request.Request(url, headers={"Authorization": f"Bearer {self._access_token()}"})
        with urllib.request.urlopen(req, timeout=30) as resp:
            return json.loads(resp.read().decode("utf-8"))

    def find_child(self, parent_id: str, name: str, folder_only: bool = False) -> dict | None:
        esc = name.replace("\\", "\\\\").replace("'", "\\'")
        q = f"'{parent_id}' in parents and name = '{esc}' and trashed = false"
        if folder_only:
            q += " and mimeType = 'application/vnd.google-apps.folder'"
        params = urllib.parse.urlencode({
            "q": q,
            "fields": "files(id,name,mimeType,size)",
            "pageSize": "5",
            "supportsAllDrives": "true",
            "includeItemsFromAllDrives": "true",
        })
        res = self._api_json(f"https://www.googleapis.com/drive/v3/files?{params}")
        files = res.get("files") or []
        return files[0] if files else None

    def resolve_path(self, path_str: str) -> dict | None:
        parts = [p for p in path_str.strip("/").split("/") if p]
        parent = "root"
        last: dict | None = None
        for idx, part in enumerate(parts):
            is_mid = idx < len(parts) - 1
            item = self.find_child(parent, part, folder_only=is_mid)
            if not item:
                return None
            parent = item["id"]
            last = item
        return last

    def list_files(self, folder_id: str) -> list[dict]:
        q = f"'{folder_id}' in parents and mimeType != 'application/vnd.google-apps.folder' and trashed = false"
        params = urllib.parse.urlencode({
            "q": q,
            "fields": "files(id,name,size)",
            "pageSize": "100",
            "supportsAllDrives": "true",
            "includeItemsFromAllDrives": "true",
        })
        res = self._api_json(f"https://www.googleapis.com/drive/v3/files?{params}")
        return res.get("files") or []

    def download_text(self, file_id: str) -> str:
        url = f"https://www.googleapis.com/drive/v3/files/{file_id}?alt=media&supportsAllDrives=true"
        req = urllib.request.Request(url, headers={"Authorization": f"Bearer {self._access_token()}"})
        with urllib.request.urlopen(req, timeout=60) as resp:
            return resp.read().decode("utf-8", errors="replace").strip()

    def download_file(self, file_id: str, dst_path: str) -> int:
        url = f"https://www.googleapis.com/drive/v3/files/{file_id}?alt=media&supportsAllDrives=true"
        req = urllib.request.Request(url, headers={"Authorization": f"Bearer {self._access_token()}"})
        total = 0
        with urllib.request.urlopen(req, timeout=180) as resp, open(dst_path, "wb") as out:
            while True:
                chunk = resp.read(4 * 1024 * 1024)
                if not chunk:
                    break
                out.write(chunk)
                total += len(chunk)
        return total


def resolve_bundle_file(gdrive: GDriveClient | None, drive_root: str, profile: str, version: str) -> tuple[dict | None, str]:
    if gdrive is None:
        return None, ""
    profile_dir = f"{drive_root}/env/{profile}"
    if version:
        name = version if version.endswith(".tar") else f"{profile}-{version}.tar"
        path = f"{profile_dir}/{name}"
        item = gdrive.resolve_path(path)
        if item:
            return item, path
        raise RuntimeError(f"Requested bundle version not found in Drive: {path}")

    manifest_item = gdrive.resolve_path(f"{profile_dir}/latest.json")
    if manifest_item:
        raw = gdrive.download_text(manifest_item["id"])
        if raw:
            manifest = json.loads(raw)
            latest = str(manifest.get("latest", "")).strip()
            if latest:
                path = f"{profile_dir}/{latest}"
                item = gdrive.resolve_path(path)
                if item:
                    return item, path
    return None, ""


def restore_comfy_and_deps(gdrive: GDriveClient | None, drive_root: str, profile: str, version: str) -> None:
    t0 = time.time()
    if not os.path.isdir(os.path.join(COMFY_DIR, "comfy")):
        item, path = resolve_bundle_file(gdrive, drive_root, profile, version)
        if item and gdrive is not None:
            log(f"Restoring Profile bundle via Drive API: {path}...")
            t_dl = time.time()
            nbytes = gdrive.download_file(item["id"], "/tmp/comfy_bundle.tar")
            log(f"Downloaded bundle ({nbytes / (1024 * 1024):.1f} MiB in {time.time() - t_dl:.1f}s)")
            run(["tar", "-xf", "/tmp/comfy_bundle.tar", "-C", "/content"])
            os.remove("/tmp/comfy_bundle.tar")
        else:
            log("No Profile bundle found; cloning fresh ComfyUI...")
            run(["git", "clone", "--depth", "1", "https://github.com/comfyanonymous/ComfyUI.git", COMFY_DIR])

    install_non_torch_requirements()
    log(f"ComfyUI env ready in {time.time() - t0:.1f}s")


def install_non_torch_requirements() -> None:
    wheel_dir = os.path.join(COMFY_DIR, "_wheels")
    req_files = [
        os.path.join(COMFY_DIR, "requirements.txt"),
        os.path.join(COMFY_DIR, "requirements_extra.txt"),
    ]
    filtered = "/tmp/comfy_reqs_no_torch.txt"
    lines: list[str] = []
    for rf in req_files:
        if not os.path.exists(rf):
            continue
        with open(rf, "r", encoding="utf-8") as src:
            for line in src:
                s = line.strip()
                if not s or s.startswith("#"):
                    continue
                low = s.lower()
                pkg_name = re.split(r"[<>=!~;\[\s]", low, maxsplit=1)[0].strip()
                if pkg_name in {"torch", "torchvision", "torchaudio", "xformers"}:
                    continue
                lines.append(line)

    if not lines:
        return

    with open(filtered, "w", encoding="utf-8") as dst:
        dst.writelines(lines)

    uv = shutil.which("uv")
    if uv:
        cmd = [uv, "pip", "install", "--system", "-q", "-r", filtered]
        if os.path.isdir(wheel_dir):
            cmd.extend(["--find-links", wheel_dir])
        run(cmd)
    else:
        cmd = [sys.executable, "-m", "pip", "install", "-q", "-r", filtered]
        if os.path.isdir(wheel_dir):
            cmd.extend(["--find-links", wheel_dir])
        run(cmd)


def sync_private_loras(gdrive: GDriveClient | None, drive_root: str) -> None:
    if gdrive is None:
        return
    folder = gdrive.resolve_path(f"{drive_root}/models/loras")
    if not folder:
        return
    files = gdrive.list_files(folder["id"])
    if not files:
        return
    dst_dir = os.path.join(COMFY_DIR, "models", "loras")
    os.makedirs(dst_dir, exist_ok=True)
    for f in files:
        name = f.get("name", "").strip()
        if not name or name.startswith("."):
            continue
        dst = os.path.join(dst_dir, name)
        if os.path.exists(dst) and os.path.getsize(dst) > 0:
            continue
        log(f"Syncing private LoRA from Drive: {name}")
        gdrive.download_file(f["id"], dst)


def comfy_healthy() -> bool:
    try:
        with urllib.request.urlopen("http://127.0.0.1:8188/system_stats", timeout=2) as resp:
            return resp.status == 200
    except Exception:
        return False


def start_comfyui() -> None:
    if comfy_healthy():
        log("ComfyUI already running on 127.0.0.1:8188")
        return

    comfy_log_path = "/tmp/comfyui.log"
    if os.path.exists(comfy_log_path):
        os.remove(comfy_log_path)
    cmd = [
        sys.executable, "main.py",
        "--listen", "127.0.0.1",
        "--port", "8188",
        "--disable-auto-launch",
    ]
    log(f"Starting ComfyUI: {' '.join(cmd)}")
    with open(comfy_log_path, "ab") as log_fp:
        proc = subprocess.Popen(
            cmd,
            cwd=COMFY_DIR,
            stdin=subprocess.DEVNULL,
            stdout=log_fp,
            stderr=subprocess.STDOUT,
            start_new_session=True,
        )

    read_pos = 0
    deadline = time.time() + 180
    while time.time() < deadline:
        try:
            with open(comfy_log_path, "r", encoding="utf-8", errors="replace") as rf:
                rf.seek(read_pos)
                chunk = rf.read()
                if chunk:
                    read_pos += len(chunk)
                    for line in chunk.splitlines():
                        s = line.strip()
                        if s:
                            log(f"[comfy] {s}")
        except OSError:
            pass

        if comfy_healthy():
            log("ComfyUI is UP and healthy!")
            return
        if proc.poll() is not None:
            raise RuntimeError(f"ComfyUI exited prematurely with rc={proc.returncode}")
        time.sleep(2)

    tail = ""
    try:
        with open(comfy_log_path, "r", encoding="utf-8", errors="replace") as f:
            tail = f.read()[-2000:]
    except Exception:
        pass
    raise RuntimeError(f"ComfyUI failed to start within 180s.\nLast logs:\n{tail}")


def start_watchdog(watchdog_code: str) -> None:
    pid_file = "/tmp/watchdog.pid"
    if os.path.exists(pid_file):
        try:
            with open(pid_file, encoding="utf-8") as pid_fp:
                old_pid = int(pid_fp.read().strip())
            os.kill(old_pid, 0)
            log(f"Watchdog already running (pid={old_pid})")
            return
        except Exception:
            pass

    if watchdog_code:
        with open("/tmp/watchdog.py", "w", encoding="utf-8") as f:
            f.write(watchdog_code)

    if not os.path.exists("/tmp/watchdog.py"):
        log("WARNING: /tmp/watchdog.py missing; skipping remote watchdog.")
        return

    env = os.environ.copy()
    env.pop("HF_TOKEN", None)
    with open("/tmp/watchdog.log", "ab") as log_fp:
        proc = subprocess.Popen(
            [sys.executable, "/tmp/watchdog.py"],
            stdin=subprocess.DEVNULL,
            stdout=log_fp,
            stderr=subprocess.STDOUT,
            env=env,
            start_new_session=True,
        )
    with open(pid_file, "w", encoding="utf-8") as f:
        f.write(str(proc.pid))
    log(f"Remote watchdog started (pid={proc.pid}, TBE_RUNTIME_ADDR={'SET' if env.get('TBE_RUNTIME_ADDR') else 'UNSET'})")


def model_agent_healthy(port: int, token: str) -> bool:
    if not token:
        return False
    req = urllib.request.Request(
        f"http://127.0.0.1:{port}/health",
        headers={"Authorization": f"Bearer {token}"},
    )
    try:
        with urllib.request.urlopen(req, timeout=2) as resp:
            return resp.status == 200
    except Exception:
        return False


def start_model_agent(agent_code: str, agent_token: str, agent_port: int) -> None:
    if not agent_code or not agent_token:
        log("WARNING: model_agent code or token missing; skipping remote model agent.")
        return

    port = int(agent_port or 18199)
    if model_agent_healthy(port, agent_token):
        log(f"Remote model agent already healthy on 127.0.0.1:{port}")
        return

    pid_file = "/tmp/model_agent.pid"
    if os.path.exists(pid_file):
        try:
            with open(pid_file, encoding="utf-8") as pid_fp:
                old_pid = int(pid_fp.read().strip())
            os.kill(old_pid, 15)
            time.sleep(0.5)
        except Exception:
            pass

    with open("/tmp/model_agent.py", "w", encoding="utf-8") as fp:
        fp.write(agent_code)
    cfg_path = "/tmp/model_agent_cfg.json"
    with open(cfg_path, "w", encoding="utf-8") as cfg_fp:
        json.dump({"token": agent_token, "port": port, "concurrency": 3}, cfg_fp)
    os.chmod(cfg_path, 0o600)

    env = os.environ.copy()
    env.pop("HF_TOKEN", None)
    with open("/tmp/model_agent.log", "ab") as log_fp:
        proc = subprocess.Popen(
            [sys.executable, "/tmp/model_agent.py"],
            stdin=subprocess.DEVNULL,
            stdout=log_fp,
            stderr=subprocess.STDOUT,
            env=env,
            start_new_session=True,
        )
    with open(pid_file, "w", encoding="utf-8") as pid_fp:
        pid_fp.write(str(proc.pid))

    deadline = time.time() + 15
    while time.time() < deadline:
        if model_agent_healthy(port, agent_token):
            log(f"Remote model agent ready on 127.0.0.1:{port} (pid={proc.pid})")
            return
        if proc.poll() is not None:
            raise RuntimeError(f"Remote model agent exited prematurely with rc={proc.returncode}")
        time.sleep(0.3)

    raise RuntimeError(f"Remote model agent failed to become healthy on 127.0.0.1:{port} within 15s")


def main() -> None:
    t_total = time.time()
    cfg = {}
    if os.path.exists(BOOT_CFG_PATH):
        os.chmod(BOOT_CFG_PATH, 0o600)
        with open(BOOT_CFG_PATH, "r", encoding="utf-8") as f:
            cfg = json.load(f)

    watchdog_code = str(cfg.pop("watchdog_code", ""))
    model_agent_code = str(cfg.pop("model_agent_code", ""))
    model_agent_token = str(cfg.pop("model_agent_token", "")).strip()
    model_agent_port = int(cfg.pop("model_agent_port", 18199) or 18199)
    ui_workflows = cfg.pop("ui_workflows", None) or {}
    if (watchdog_code or model_agent_code or model_agent_token or ui_workflows) and os.path.exists(BOOT_CFG_PATH):
        with open(BOOT_CFG_PATH, "w", encoding="utf-8") as f:
            json.dump(cfg, f)
        os.chmod(BOOT_CFG_PATH, 0o600)

    drive_root = str(cfg.get("drive_root", "ComfyUI_Colab")).strip() or "ComfyUI_Colab"
    profile = str(cfg.get("profile", "image")).strip() or "image"
    version = str(cfg.get("version", "")).strip()
    skip_models = bool(cfg.get("skip_models", False))

    gdrive: GDriveClient | None = None
    oauth = cfg.get("drive_oauth") or {}
    if oauth.get("client_id") and oauth.get("client_secret") and oauth.get("refresh_token"):
        gdrive = GDriveClient(
            str(oauth["client_id"]),
            str(oauth["client_secret"]),
            str(oauth["refresh_token"]),
        )

    # Decoupled fast boot: restore ComfyUI env + workflows + start ComfyUI immediately.
    # Selected model weights are downloaded asynchronously via pull_models.py AFTER ready.
    restore_comfy_and_deps(gdrive, drive_root, profile, version)

    if isinstance(ui_workflows, dict) and ui_workflows:
        wf_dir = os.path.join(COMFY_DIR, "user", "default", "workflows")
        os.makedirs(wf_dir, exist_ok=True)
        synced = 0
        for fname, content in ui_workflows.items():
            safe = os.path.basename(str(fname).strip())
            if not safe or not safe.lower().endswith(".json"):
                continue
            with open(os.path.join(wf_dir, safe), "w", encoding="utf-8") as wf_fp:
                wf_fp.write(str(content))
            synced += 1
        if synced:
            log(f"Synced {synced} Web UI workflow(s) into {wf_dir}")

    if not skip_models:
        sync_private_loras(gdrive, drive_root)

    start_watchdog(watchdog_code)
    start_model_agent(model_agent_code, model_agent_token, model_agent_port)
    start_comfyui()
    log(f"Total remote bootstrap elapsed: {time.time() - t_total:.1f}s")
    print("COMFY_READY", flush=True)


if __name__ == "__main__":
    main()
