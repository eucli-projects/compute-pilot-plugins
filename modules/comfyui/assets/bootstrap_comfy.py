import concurrent.futures
import contextlib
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
_HF_RESOLVE_RE = re.compile(r"^https?://huggingface\.co/([^/]+/[^/]+)/resolve/([^/]+)/(.+)$")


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


def _dir_size_bytes(root: str) -> int:
    total = 0
    for r, _, files in os.walk(root):
        for fn in files:
            with contextlib.suppress(OSError):
                total += os.path.getsize(os.path.join(r, fn))
    return total


def _sanitize_subdir(raw_subdir: str) -> str:
    s = str(raw_subdir or "").strip().replace("\\", "/")
    if not s:
        return "checkpoints"
    if s.startswith("/") or ":" in s:
        raise ValueError(f"unsafe model subdir: {raw_subdir!r}")
    parts = [p.strip() for p in s.strip("/").split("/") if p.strip()]
    if not parts:
        return "checkpoints"
    for p in parts:
        if p in (".", "..") or any(ord(c) < 32 for c in p):
            raise ValueError(f"unsafe model subdir segment: {raw_subdir!r}")
    return "/".join(parts)


def _pull_one_model(idx: int, m: dict, stage_root: str, hf_tok: str) -> tuple[str, str, str] | None:
    url = str(m.get("url", "")).strip()
    filename = os.path.basename(str(m.get("filename", "")).strip())
    subdir = _sanitize_subdir(str(m.get("subdir", "checkpoints")))
    if not url or not filename:
        return None

    final_path = os.path.join(COMFY_DIR, "models", subdir, filename)
    if os.path.exists(final_path) and os.path.getsize(final_path) > 1024 * 1024:
        log(f"Model already cached locally: {subdir}/{filename}")
        return None

    job_dir = os.path.join(stage_root, f"job_{idx:02d}")
    os.makedirs(job_dir, exist_ok=True)
    stage_path = os.path.join(job_dir, filename)

    t0 = time.time()
    hf_match = _HF_RESOLVE_RE.match(url)
    if hf_match:
        repo_id, revision, hf_file = hf_match.group(1), hf_match.group(2), urllib.parse.unquote(hf_match.group(3))
        log(f"Pulling {subdir}/{filename} via official huggingface_hub (Xet high-perf)...")
        stop_hb = threading.Event()

        def _hb() -> None:
            while not stop_hb.wait(10):
                mb = _dir_size_bytes(job_dir) / (1024 * 1024)
                el = max(0.1, time.time() - t0)
                log(f"  downloading {filename}... {mb:.0f} MiB ({el:.0f}s elapsed)")

        hb_thread = threading.Thread(target=_hb, daemon=True)
        hb_thread.start()
        try:
            from huggingface_hub import hf_hub_download
            downloaded = hf_hub_download(
                repo_id=repo_id,
                filename=hf_file,
                revision=revision,
                local_dir=job_dir,
                token=hf_tok or None,
            )
        finally:
            stop_hb.set()
            hb_thread.join(timeout=1)

        if os.path.abspath(downloaded) != os.path.abspath(stage_path):
            os.replace(downloaded, stage_path)
    else:
        log(f"Pulling {subdir}/{filename} via Python HTTPS stream...")
        headers = {"User-Agent": "colab-gateway/1.0"}
        if hf_tok and "huggingface.co" in url:
            headers["Authorization"] = f"Bearer {hf_tok}"
        req = urllib.request.Request(url, headers=headers)
        part_path = stage_path + ".part"
        downloaded_bytes = 0
        last_log = t0
        with urllib.request.urlopen(req, timeout=300) as resp, open(part_path, "wb") as out:
            while True:
                chunk = resp.read(4 * 1024 * 1024)
                if not chunk:
                    break
                out.write(chunk)
                downloaded_bytes += len(chunk)
                now = time.time()
                if now - last_log >= 10:
                    log(f"  downloading {filename}... {downloaded_bytes / (1024 * 1024):.0f} MiB")
                    last_log = now
        os.replace(part_path, stage_path)

    size_mib = os.path.getsize(stage_path) / (1024 * 1024)
    elapsed = max(0.01, time.time() - t0)
    log(f"Model ready: {subdir}/{filename} ({size_mib:.1f} MiB in {elapsed:.1f}s, {size_mib/elapsed:.1f} MiB/s)")
    return (stage_path, subdir, filename)


def pull_direct_models(models: list[dict], stage_root: str, max_workers: int = 3) -> list[tuple[str, str, str]]:
    if not models:
        return []
    hf_tok = os.environ.get("HF_TOKEN", "").strip()
    os.environ["HF_XET_HIGH_PERFORMANCE"] = "1"
    os.environ["HF_HUB_DISABLE_PROGRESS_BARS"] = "1"

    deduped: list[dict] = []
    seen: set[tuple[str, str]] = set()
    for m in models:
        url = str(m.get("url", "")).strip()
        filename = os.path.basename(str(m.get("filename", "")).strip())
        if not url or not filename:
            continue
        subdir = _sanitize_subdir(str(m.get("subdir", "checkpoints")))
        key = (subdir.lower(), filename.lower())
        if key in seen:
            continue
        seen.add(key)
        deduped.append({"url": url, "filename": filename, "subdir": subdir})

    if not deduped:
        return []

    workers = max(1, min(int(max_workers or 3), len(deduped)))
    if workers > 1:
        log(f"Downloading {len(deduped)} model file(s) concurrently (workers={workers})...")

    staged: list[tuple[str, str, str]] = []
    errors: list[str] = []
    with concurrent.futures.ThreadPoolExecutor(max_workers=workers) as pool:
        future_map = {
            pool.submit(_pull_one_model, idx, item, stage_root, hf_tok): item
            for idx, item in enumerate(deduped)
        }
        for fut in concurrent.futures.as_completed(future_map):
            item = future_map[fut]
            try:
                res = fut.result()
                if res is not None:
                    staged.append(res)
            except Exception as exc:
                errors.append(f"{item['subdir']}/{item['filename']}: {exc}")

    if errors:
        raise RuntimeError("Failed to download model(s): " + "; ".join(errors))
    return staged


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


def main() -> None:
    t_total = time.time()
    cfg = {}
    if os.path.exists(BOOT_CFG_PATH):
        os.chmod(BOOT_CFG_PATH, 0o600)
        with open(BOOT_CFG_PATH, "r", encoding="utf-8") as f:
            cfg = json.load(f)

    watchdog_code = str(cfg.pop("watchdog_code", ""))
    ui_workflows = cfg.pop("ui_workflows", None) or {}
    if (watchdog_code or ui_workflows) and os.path.exists(BOOT_CFG_PATH):
        with open(BOOT_CFG_PATH, "w", encoding="utf-8") as f:
            json.dump(cfg, f)
        os.chmod(BOOT_CFG_PATH, 0o600)

    drive_root = str(cfg.get("drive_root", "ComfyUI_Colab")).strip() or "ComfyUI_Colab"
    profile = str(cfg.get("profile", "image")).strip() or "image"
    version = str(cfg.get("version", "")).strip()
    direct_models = cfg.get("direct_models") or []
    skip_models = bool(cfg.get("skip_models", False))
    dl_workers = int(cfg.get("model_download_concurrency", 3) or 3)

    gdrive: GDriveClient | None = None
    oauth = cfg.get("drive_oauth") or {}
    if oauth.get("client_id") and oauth.get("client_secret") and oauth.get("refresh_token"):
        gdrive = GDriveClient(
            str(oauth["client_id"]),
            str(oauth["client_secret"]),
            str(oauth["refresh_token"]),
        )

    stage_root = "/content/_dl_stage"
    os.makedirs(stage_root, exist_ok=True)

    # Parallel boot pipeline: pure-Python Drive restore + official huggingface_hub Xet model pull
    staged_models: list[tuple[str, str, str]] = []
    with concurrent.futures.ThreadPoolExecutor(max_workers=2) as pool:
        f_env = pool.submit(restore_comfy_and_deps, gdrive, drive_root, profile, version)
        f_models = None
        if not skip_models and direct_models:
            f_models = pool.submit(pull_direct_models, direct_models, stage_root, dl_workers)
        f_env.result()
        if f_models is not None:
            staged_models = f_models.result()

    for stage_path, subdir, filename in staged_models:
        dst_dir = os.path.join(COMFY_DIR, "models", subdir)
        os.makedirs(dst_dir, exist_ok=True)
        os.replace(stage_path, os.path.join(dst_dir, filename))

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
    start_comfyui()
    log(f"Total remote bootstrap elapsed: {time.time() - t_total:.1f}s")
    print("COMFY_READY", flush=True)


if __name__ == "__main__":
    main()
