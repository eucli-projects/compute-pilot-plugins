import json
import os
import re
import shutil
import signal
import subprocess
import sys
import threading
import time
import urllib.error
import urllib.parse
import urllib.request

BUILD_CFG_PATH = "/tmp/build_assets_cfg.json"
COMFY_DIR = "/content/ComfyUI"
SMOKE_PORT = 18199
SMOKE_LOG_PATH = "/tmp/comfy_smoke.log"
_SECRET_RE = re.compile(r"(Bearer\s+)\S+", re.IGNORECASE)
_HF_RESOLVE_RE = re.compile(r"^https?://huggingface\.co/([^/]+/[^/]+)/resolve/([^/]+)/(.+)$")


def _redact(text: str) -> str:
    return _SECRET_RE.sub(r"\1<redacted>", text)


def log(msg: str) -> None:
    print(f"[build-assets] {_redact(msg)}", flush=True)


def run(cmd: list[str], check: bool = True, **kwargs) -> subprocess.CompletedProcess:
    log(f"$ {' '.join(_redact(c) for c in cmd)}")
    kwargs.setdefault("stdin", subprocess.DEVNULL)
    return subprocess.run(cmd, check=check, **kwargs)


def sanitize_subdir(raw_subdir: str) -> str:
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

    def _api_json(self, url: str, method: str = "GET", payload: dict | None = None) -> dict:
        headers = {"Authorization": f"Bearer {self._access_token()}"}
        data: bytes | None = None
        if payload is not None:
            data = json.dumps(payload).encode("utf-8")
            headers["Content-Type"] = "application/json; charset=utf-8"
        req = urllib.request.Request(url, data=data, headers=headers, method=method)
        with urllib.request.urlopen(req, timeout=60) as resp:
            raw = resp.read().decode("utf-8", errors="replace").strip()
            return json.loads(raw) if raw else {}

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

    def ensure_folder(self, path_str: str) -> str:
        parts = [p for p in path_str.strip("/").split("/") if p]
        parent = "root"
        for part in parts:
            existing = self.find_child(parent, part, folder_only=True)
            if existing:
                parent = existing["id"]
                continue
            created = self._api_json(
                "https://www.googleapis.com/drive/v3/files?supportsAllDrives=true&fields=id,name",
                method="POST",
                payload={
                    "name": part,
                    "mimeType": "application/vnd.google-apps.folder",
                    "parents": [parent],
                },
            )
            parent = created["id"]
        return parent

    def download_text(self, file_id: str) -> str:
        url = f"https://www.googleapis.com/drive/v3/files/{file_id}?alt=media&supportsAllDrives=true"
        req = urllib.request.Request(url, headers={"Authorization": f"Bearer {self._access_token()}"})
        with urllib.request.urlopen(req, timeout=60) as resp:
            return resp.read().decode("utf-8", errors="replace").strip()

    def download_file(self, file_id: str, dst_path: str) -> int:
        url = f"https://www.googleapis.com/drive/v3/files/{file_id}?alt=media&supportsAllDrives=true"
        req = urllib.request.Request(url, headers={"Authorization": f"Bearer {self._access_token()}"})
        total = 0
        with urllib.request.urlopen(req, timeout=300) as resp, open(dst_path, "wb") as out:
            while True:
                chunk = resp.read(4 * 1024 * 1024)
                if not chunk:
                    break
                out.write(chunk)
                total += len(chunk)
        return total

    def upload_text(self, folder_id: str, name: str, text: str, mime_type: str = "application/json") -> dict:
        tmp_path = f"/tmp/_gdrive_text_{os.getpid()}.tmp"
        with open(tmp_path, "w", encoding="utf-8") as fp:
            fp.write(text)
        try:
            return self.upload_file(folder_id, name, tmp_path, mime_type=mime_type)
        finally:
            try:
                os.remove(tmp_path)
            except OSError:
                pass

    def upload_file(
        self,
        folder_id: str,
        name: str,
        local_path: str,
        mime_type: str = "application/octet-stream",
    ) -> dict:
        total_size = os.path.getsize(local_path)
        existing = self.find_child(folder_id, name, folder_only=False)
        if existing:
            init_url = f"https://www.googleapis.com/upload/drive/v3/files/{existing['id']}?uploadType=resumable&supportsAllDrives=true"
            init_method = "PATCH"
            meta = {"name": name}
        else:
            init_url = "https://www.googleapis.com/upload/drive/v3/files?uploadType=resumable&supportsAllDrives=true"
            init_method = "POST"
            meta = {"name": name, "parents": [folder_id]}

        init_body = json.dumps(meta).encode("utf-8")
        init_req = urllib.request.Request(
            init_url,
            data=init_body,
            headers={
                "Authorization": f"Bearer {self._access_token()}",
                "Content-Type": "application/json; charset=UTF-8",
                "X-Upload-Content-Type": mime_type,
                "X-Upload-Content-Length": str(total_size),
            },
            method=init_method,
        )
        with urllib.request.urlopen(init_req, timeout=60) as resp:
            upload_uri = resp.headers.get("Location", "").strip()
        if not upload_uri:
            raise RuntimeError(f"Drive resumable upload init missing Location header for {name}")

        if total_size == 0:
            put_req = urllib.request.Request(
                upload_uri,
                data=b"",
                headers={"Content-Length": "0", "Content-Type": mime_type},
                method="PUT",
            )
            with urllib.request.urlopen(put_req, timeout=60) as resp:
                return json.loads(resp.read().decode("utf-8", errors="replace") or "{}")

        chunk_size = 32 * 1024 * 1024  # 32 MiB (multiple of 256 KiB required by Drive resumable API)
        offset = 0
        t0 = time.time()
        last_log = t0
        result_meta: dict = {}

        with open(local_path, "rb") as fp:
            while offset < total_size:
                chunk = fp.read(chunk_size)
                if not chunk:
                    break
                end_byte = offset + len(chunk) - 1
                put_req = urllib.request.Request(
                    upload_uri,
                    data=chunk,
                    headers={
                        "Authorization": f"Bearer {self._access_token()}",
                        "Content-Type": mime_type,
                        "Content-Length": str(len(chunk)),
                        "Content-Range": f"bytes {offset}-{end_byte}/{total_size}",
                    },
                    method="PUT",
                )
                try:
                    with urllib.request.urlopen(put_req, timeout=300) as resp:
                        raw = resp.read().decode("utf-8", errors="replace").strip()
                        if raw:
                            result_meta = json.loads(raw)
                except urllib.error.HTTPError as exc:
                    if exc.code == 308:
                        pass  # Drive returns 308 Resume Incomplete for intermediate chunks
                    else:
                        detail = exc.read().decode("utf-8", errors="replace")[:500]
                        raise RuntimeError(f"Drive chunk upload HTTP {exc.code} for {name}: {detail}") from exc

                offset += len(chunk)
                now = time.time()
                if total_size > chunk_size and (now - last_log >= 8 or offset >= total_size):
                    pct = (offset / total_size) * 100.0
                    log(f"  uploading {name}: {offset / (1024 * 1024):.1f}/{total_size / (1024 * 1024):.1f} MiB ({pct:.0f}%)")
                    last_log = now
        return result_meta

    def delete_file(self, file_id: str) -> None:
        req = urllib.request.Request(
            f"https://www.googleapis.com/drive/v3/files/{file_id}?supportsAllDrives=true",
            headers={"Authorization": f"Bearer {self._access_token()}"},
            method="DELETE",
        )
        with urllib.request.urlopen(req, timeout=60):
            pass


def bump_patch(version: str) -> str:
    m = re.match(r"^v?(\d+)\.(\d+)\.(\d+)$", version.strip())
    if not m:
        return "v1.0.0"
    major, minor, patch = int(m.group(1)), int(m.group(2)), int(m.group(3))
    return f"v{major}.{minor}.{patch + 1}"


def extract_version_from_tar(tar_name: str, profile: str) -> str:
    prefix = f"{profile}-"
    if tar_name.startswith(prefix) and tar_name.endswith(".tar"):
        return tar_name[len(prefix):-4]
    return ""


def install_non_torch_requirements() -> None:
    wheel_dir = os.path.join(COMFY_DIR, "_wheels")
    req_files = [
        os.path.join(COMFY_DIR, "requirements.txt"),
        os.path.join(COMFY_DIR, "requirements_extra.txt"),
    ]
    filtered = "/tmp/build_reqs_no_torch.txt"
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


def detect_node_import_failures(log_text: str) -> list[str]:
    """Scan ComfyUI startup output for custom node import failures or fatal dependency conflicts."""
    failures: list[str] = []
    for raw_line in log_text.splitlines():
        line = raw_line.strip()
        if not line:
            continue
        if "(IMPORT FAILED)" in line:
            failures.append(line)
        elif "Cannot import " in line and "for custom nodes:" in line:
            failures.append(line)
    return failures


def _http_ok(url: str, timeout: float = 3.0) -> bool:
    try:
        with urllib.request.urlopen(url, timeout=timeout) as resp:
            return resp.status == 200
    except Exception:
        return False


def _stop_process(proc: subprocess.Popen) -> None:
    if proc.poll() is not None:
        return
    try:
        if hasattr(os, "killpg"):
            os.killpg(proc.pid, signal.SIGTERM)
        else:
            proc.terminate()
    except Exception:
        try:
            proc.terminate()
        except Exception:
            pass
    try:
        proc.wait(timeout=10)
    except subprocess.TimeoutExpired:
        try:
            if hasattr(os, "killpg"):
                os.killpg(proc.pid, signal.SIGKILL)
            else:
                proc.kill()
        except Exception:
            pass
        proc.wait(timeout=5)


def smoke_test_comfyui(timeout_sec: int = 150) -> None:
    """
    Pre-pack safety gate: install dependencies and dry-boot ComfyUI in CPU mode,
    verifying /system_stats, /object_info, and zero custom-node IMPORT FAILED errors
    before allowing the bundle to be tarred and uploaded to Google Drive.
    """
    log("Running pre-pack dependency install + ComfyUI CPU smoke-start gate...")
    install_non_torch_requirements()

    if os.path.exists(SMOKE_LOG_PATH):
        os.remove(SMOKE_LOG_PATH)

    cmd = [
        sys.executable, "main.py",
        "--cpu",
        "--listen", "127.0.0.1",
        "--port", str(SMOKE_PORT),
        "--disable-auto-launch",
    ]
    log(f"Smoke-starting ComfyUI: {' '.join(cmd)}")
    log_fp = open(SMOKE_LOG_PATH, "wb")
    proc = subprocess.Popen(
        cmd,
        cwd=COMFY_DIR,
        stdin=subprocess.DEVNULL,
        stdout=log_fp,
        stderr=subprocess.STDOUT,
        start_new_session=True,
    )
    try:
        deadline = time.time() + timeout_sec
        healthy = False
        while time.time() < deadline:
            if proc.poll() is not None:
                break
            if _http_ok(f"http://127.0.0.1:{SMOKE_PORT}/system_stats") and _http_ok(f"http://127.0.0.1:{SMOKE_PORT}/object_info", timeout=10.0):
                healthy = True
                break
            time.sleep(2)
    finally:
        _stop_process(proc)
        log_fp.close()

    smoke_log = ""
    if os.path.exists(SMOKE_LOG_PATH):
        with open(SMOKE_LOG_PATH, "r", encoding="utf-8", errors="replace") as rf:
            smoke_log = rf.read()

    tail = smoke_log[-3000:] if len(smoke_log) > 3000 else smoke_log
    if not healthy:
        raise RuntimeError(f"Smoke-start gate FAILED: ComfyUI did not become healthy before packing.\n--- Smoke log tail ---\n{tail}")

    import_failures = detect_node_import_failures(smoke_log)
    if import_failures:
        summary = "\n  - ".join(import_failures)
        raise RuntimeError(
            f"Smoke-start gate ABORTED packing due to {len(import_failures)} custom node import failure(s):\n  - {summary}\n--- Smoke log tail ---\n{tail}"
        )

    # Clean transient smoke artifacts so the packed bundle remains spotless
    for rel in ("temp", "output"):
        d = os.path.join(COMFY_DIR, rel)
        if os.path.isdir(d):
            for entry in os.listdir(d):
                p = os.path.join(d, entry)
                if os.path.isdir(p):
                    shutil.rmtree(p, ignore_errors=True)
                else:
                    try:
                        os.remove(p)
                    except OSError:
                        pass
    log("Smoke-start gate PASSED: ComfyUI booted cleanly with zero custom-node import conflicts.")


def build_profile_bundle(
    gdrive: GDriveClient,
    drive_root: str,
    profile: str,
    requested_version: str,
    incremental: bool,
    custom_nodes: list[str],
    keep_versions: int,
    skip_smoke_check: bool = False,
    workflows: dict | None = None,
    replace_workflows: bool = False,
) -> None:
    profile_dir_path = f"{drive_root}/env/{profile}"
    profile_folder_id = gdrive.ensure_folder(profile_dir_path)

    manifest = {"latest": "", "history": []}
    manifest_item = gdrive.find_child(profile_folder_id, "latest.json", folder_only=False)
    if manifest_item:
        try:
            raw = gdrive.download_text(manifest_item["id"])
            if raw:
                manifest = json.loads(raw)
        except Exception as exc:
            log(f"Warning: could not parse existing latest.json ({exc}); starting fresh manifest.")

    if os.path.exists(COMFY_DIR):
        shutil.rmtree(COMFY_DIR)

    restored = False
    if incremental and manifest.get("latest"):
        old_item = gdrive.find_child(profile_folder_id, str(manifest["latest"]), folder_only=False)
        if old_item:
            log(f"Incremental build: downloading base bundle {profile_dir_path}/{manifest['latest']} via Drive API...")
            nbytes = gdrive.download_file(old_item["id"], "/tmp/base_bundle.tar")
            log(f"Downloaded base bundle ({nbytes / (1024 * 1024):.1f} MiB)")
            run(["tar", "-xf", "/tmp/base_bundle.tar", "-C", "/content"])
            os.remove("/tmp/base_bundle.tar")
            restored = True

    if not restored:
        log("Fresh build: cloning ComfyUI...")
        run(["git", "clone", "--depth", "1", "https://github.com/comfyanonymous/ComfyUI.git", COMFY_DIR])

    nodes_dir = os.path.join(COMFY_DIR, "custom_nodes")
    os.makedirs(nodes_dir, exist_ok=True)
    extra_reqs: list[str] = []
    for repo_url in custom_nodes:
        repo_url = str(repo_url).strip()
        if not repo_url:
            continue
        name = repo_url.rstrip("/").split("/")[-1]
        if name.endswith(".git"):
            name = name[:-4]
        target = os.path.join(nodes_dir, name)
        if not os.path.exists(target):
            run(["git", "clone", "--depth", "1", repo_url, target])
        else:
            log(f"Custom node directory already present: {name}")
        req_file = os.path.join(target, "requirements.txt")
        if os.path.exists(req_file):
            with open(req_file, "r", encoding="utf-8") as f:
                extra_reqs.extend(f.readlines())

    if extra_reqs:
        extra_path = os.path.join(COMFY_DIR, "requirements_extra.txt")
        existing_lines: set[str] = set()
        if os.path.exists(extra_path):
            with open(extra_path, "r", encoding="utf-8") as f:
                existing_lines = set(f.readlines())
        with open(extra_path, "a", encoding="utf-8") as out:
            for line in extra_reqs:
                if line not in existing_lines:
                    out.write(line)
                    existing_lines.add(line)

    wf_dest = os.path.join(COMFY_DIR, "user", "default", "workflows")
    if replace_workflows and os.path.isdir(wf_dest):
        for old_wf in os.listdir(wf_dest):
            if old_wf.endswith(".json"):
                try:
                    os.remove(os.path.join(wf_dest, old_wf))
                except OSError:
                    pass

    packed_wf_count = 0
    if isinstance(workflows, dict) and workflows:
        os.makedirs(wf_dest, exist_ok=True)
        for raw_name, raw_content in sorted(workflows.items()):
            clean_name = os.path.basename(str(raw_name).strip())
            if not clean_name or not clean_name.endswith(".json") or clean_name in (".", ".."):
                raise ValueError(f"unsafe workflow filename: {raw_name!r}")
            if isinstance(raw_content, str):
                parsed = json.loads(raw_content)
                text = json.dumps(parsed, ensure_ascii=False, indent=2) + "\n"
            else:
                text = json.dumps(raw_content, ensure_ascii=False, indent=2) + "\n"
            with open(os.path.join(wf_dest, clean_name), "w", encoding="utf-8") as wf_out:
                wf_out.write(text)
            packed_wf_count += 1

    wf_stage = "/tmp/upload_workflows"
    if os.path.isdir(wf_stage):
        os.makedirs(wf_dest, exist_ok=True)
        for fname in sorted(os.listdir(wf_stage)):
            if fname.endswith(".json"):
                shutil.copy2(os.path.join(wf_stage, fname), os.path.join(wf_dest, fname))
                packed_wf_count += 1

    if packed_wf_count > 0:
        log(f"Packed {packed_wf_count} workflow file(s) into ComfyUI/user/default/workflows/")

    if not skip_smoke_check:
        smoke_test_comfyui()
    else:
        log("WARNING: skip_smoke_check=true; skipping pre-pack ComfyUI conflict gate.")

    if requested_version:
        new_ver = requested_version if requested_version.startswith("v") else f"v{requested_version}"
    elif manifest.get("latest"):
        old_ver = extract_version_from_tar(str(manifest["latest"]), profile)
        new_ver = bump_patch(old_ver)
    else:
        new_ver = "v1.0.0"

    tar_name = f"{profile}-{new_ver}.tar"
    tar_path = f"/tmp/{tar_name}"
    log(f"Packing uncompressed bundle {tar_name} (excluding weights/git/temp/output)...")
    run([
        "tar",
        "--exclude=ComfyUI/.git",
        "--exclude=ComfyUI/output/*",
        "--exclude=ComfyUI/temp/*",
        "--exclude=ComfyUI/models/*/*.safetensors",
        "--exclude=ComfyUI/models/*/*.ckpt",
        "--exclude=ComfyUI/models/*/*.pt",
        "--exclude=ComfyUI/models/*/*.pth",
        "--exclude=ComfyUI/models/*/*.bin",
        "--exclude=ComfyUI/models/*/*.gguf",
        "--exclude=ComfyUI/models/*/*.onnx",
        "--exclude=ComfyUI/models/*/*/*.safetensors",
        "-cf", tar_path,
        "-C", "/content",
        "ComfyUI",
    ])

    tar_mib = os.path.getsize(tar_path) / (1024 * 1024)
    log(f"Uploading {tar_name} ({tar_mib:.1f} MiB) -> {profile_dir_path}/{tar_name} via Drive API...")
    gdrive.upload_file(profile_folder_id, tar_name, tar_path, mime_type="application/x-tar")
    os.remove(tar_path)

    history = [h for h in (manifest.get("history") or []) if h != tar_name]
    history.insert(0, tar_name)
    keep = max(1, int(keep_versions or 3))
    pruned = history[keep:]
    history = history[:keep]

    new_manifest = {"latest": tar_name, "history": history}
    gdrive.upload_text(profile_folder_id, "latest.json", json.dumps(new_manifest, indent=2) + "\n")

    for old_name in pruned:
        old_item = gdrive.find_child(profile_folder_id, str(old_name), folder_only=False)
        if old_item:
            log(f"Pruning expired bundle version: {old_name}")
            try:
                gdrive.delete_file(old_item["id"])
            except Exception as exc:
                log(f"Warning: failed to delete expired bundle {old_name}: {exc}")

    log(f"Published profile '{profile}' version {new_ver} ({tar_name}).")


def download_model_to_drive(
    gdrive: GDriveClient,
    drive_root: str,
    model_url: str,
    model_filename: str,
    subdir: str,
) -> None:
    if not model_url or not model_filename:
        return
    clean_sub = sanitize_subdir(subdir)
    clean_name = os.path.basename(model_filename.strip())
    if not clean_name:
        raise ValueError("model_filename is required")

    dl_dir = "/content/_dl_tmp"
    os.makedirs(dl_dir, exist_ok=True)
    local_tmp = os.path.join(dl_dir, clean_name)
    hf_tok = os.environ.get("HF_TOKEN", "").strip()

    hf_match = _HF_RESOLVE_RE.match(model_url)
    if hf_match:
        repo_id, revision, hf_file = hf_match.group(1), hf_match.group(2), urllib.parse.unquote(hf_match.group(3))
        log(f"Downloading {clean_name} via huggingface_hub...")
        from huggingface_hub import hf_hub_download
        downloaded = hf_hub_download(
            repo_id=repo_id,
            filename=hf_file,
            revision=revision,
            local_dir=dl_dir,
            token=hf_tok or None,
        )
        if os.path.abspath(downloaded) != os.path.abspath(local_tmp):
            os.replace(downloaded, local_tmp)
    else:
        log(f"Downloading {clean_name} via Python HTTPS stream...")
        headers = {"User-Agent": "colab-gateway/1.0"}
        if hf_tok and "huggingface.co" in model_url:
            headers["Authorization"] = f"Bearer {hf_tok}"
        req = urllib.request.Request(model_url, headers=headers)
        with urllib.request.urlopen(req, timeout=300) as resp, open(local_tmp, "wb") as out:
            while True:
                chunk = resp.read(4 * 1024 * 1024)
                if not chunk:
                    break
                out.write(chunk)

    size_mb = os.path.getsize(local_tmp) / (1024 * 1024)
    log(f"Downloaded {clean_name}: {size_mb:.1f} MiB")
    if size_mb < 1:
        raise RuntimeError(f"Downloaded model file unexpectedly small ({size_mb:.2f} MiB)")

    dest_folder_path = f"{drive_root}/models/{clean_sub}"
    dest_folder_id = gdrive.ensure_folder(dest_folder_path)
    log(f"Uploading {clean_name} -> {dest_folder_path}/{clean_name} via Drive API...")
    gdrive.upload_file(dest_folder_id, clean_name, local_tmp)
    os.remove(local_tmp)
    log(f"Model uploaded to Drive: {dest_folder_path}/{clean_name}")


def main() -> None:
    try:
        if os.path.exists(BUILD_CFG_PATH):
            os.chmod(BUILD_CFG_PATH, 0o600)
        with open(BUILD_CFG_PATH, "r", encoding="utf-8") as f:
            cfg = json.load(f)

        oauth = cfg.get("drive_oauth") or {}
        if not (oauth.get("client_id") and oauth.get("client_secret") and oauth.get("refresh_token")):
            raise RuntimeError("drive_oauth (client_id, client_secret, refresh_token) is required")

        gdrive = GDriveClient(
            str(oauth["client_id"]),
            str(oauth["client_secret"]),
            str(oauth["refresh_token"]),
        )
        drive_root = str(cfg.get("drive_root", "ComfyUI_Colab")).strip() or "ComfyUI_Colab"
        profile = str(cfg.get("profile", "image")).strip() or "image"
        pack_env = bool(cfg.get("pack_env", True))
        incremental = bool(cfg.get("incremental", True))
        version = str(cfg.get("version", "")).strip()
        custom_nodes = cfg.get("custom_nodes") or []
        workflows = cfg.get("workflows") or {}
        replace_workflows = bool(cfg.get("replace_workflows", False))
        keep_versions = int(cfg.get("keep_versions", 3))
        skip_smoke_check = bool(cfg.get("skip_smoke_check", False))

        if pack_env:
            build_profile_bundle(
                gdrive,
                drive_root,
                profile,
                version,
                incremental,
                custom_nodes,
                keep_versions,
                skip_smoke_check=skip_smoke_check,
                workflows=workflows,
                replace_workflows=replace_workflows,
            )

        model_url = str(cfg.get("model_url", "")).strip()
        model_filename = str(cfg.get("model_filename", "")).strip()
        model_subdir = str(cfg.get("model_subdir", "checkpoints")).strip() or "checkpoints"
        if model_url and model_filename:
            download_model_to_drive(gdrive, drive_root, model_url, model_filename, model_subdir)

        print("BUILD_ASSETS_DONE", flush=True)
    finally:
        for p in (BUILD_CFG_PATH, SMOKE_LOG_PATH):
            try:
                if os.path.exists(p):
                    os.remove(p)
            except Exception:
                pass
        shutil.rmtree("/tmp/upload_workflows", ignore_errors=True)


if __name__ == "__main__":
    main()
