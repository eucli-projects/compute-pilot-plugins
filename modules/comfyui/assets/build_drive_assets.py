import json
import os
import re
import shutil
import subprocess

BUILD_CFG_PATH = "/tmp/build_assets.json"
RCLONE_CONF = "/tmp/rclone.conf"
COMFY_DIR = "/content/ComfyUI"


def log(msg: str) -> None:
    print(f"[build-assets] {msg}", flush=True)


def run(cmd: list[str], check: bool = True) -> subprocess.CompletedProcess:
    log(f"$ {' '.join(cmd)}")
    return subprocess.run(cmd, check=check)


def ensure_rclone() -> str:
    existing = shutil.which("rclone")
    if existing:
        return existing
    run(["bash", "-lc", "curl -fsSL https://rclone.org/install.sh | bash"])
    path = shutil.which("rclone")
    if not path:
        raise RuntimeError("rclone installation failed")
    return path


def rclone_cat(rclone: str, remote_path: str) -> str:
    res = subprocess.run(
        [rclone, "--config", RCLONE_CONF, "cat", remote_path],
        capture_output=True,
        text=True,
    )
    return res.stdout.strip() if res.returncode == 0 else ""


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


def build_profile_bundle(
    rclone: str,
    drive_remote: str,
    drive_root: str,
    profile: str,
    requested_version: str,
    incremental: bool,
    custom_nodes: list[str],
    keep_versions: int,
) -> None:
    profile_dir = f"{drive_remote}:{drive_root}/env/{profile}"
    manifest = {"latest": "", "history": []}
    raw = rclone_cat(rclone, f"{profile_dir}/latest.json")
    if raw:
        try:
            manifest = json.loads(raw)
        except Exception:
            pass

    if os.path.exists(COMFY_DIR):
        shutil.rmtree(COMFY_DIR)

    restored = False
    if incremental and manifest.get("latest"):
        old_tar = f"{profile_dir}/{manifest['latest']}"
        log(f"Incremental build: restoring base bundle {old_tar}...")
        res = run([rclone, "--config", RCLONE_CONF, "copyto", old_tar, "/tmp/base_bundle.tar", "--multi-thread-streams", "8"], check=False)
        if res.returncode == 0:
            run(["tar", "-xf", "/tmp/base_bundle.tar", "-C", "/content"])
            os.remove("/tmp/base_bundle.tar")
            restored = True

    if not restored:
        log("Fresh build: cloning ComfyUI...")
        run(["git", "clone", "--depth", "1", "https://github.com/comfyanonymous/ComfyUI.git", COMFY_DIR])

    # Install additional custom nodes incrementally if requested
    nodes_dir = os.path.join(COMFY_DIR, "custom_nodes")
    os.makedirs(nodes_dir, exist_ok=True)
    extra_reqs: list[str] = []
    for repo_url in custom_nodes:
        repo_url = repo_url.strip()
        if not repo_url:
            continue
        name = repo_url.rstrip("/").split("/")[-1]
        if name.endswith(".git"):
            name = name[:-4]
        target = os.path.join(nodes_dir, name)
        if not os.path.exists(target):
            run(["git", "clone", "--depth", "1", repo_url, target])
        req_file = os.path.join(target, "requirements.txt")
        if os.path.exists(req_file):
            with open(req_file, "r", encoding="utf-8") as f:
                extra_reqs.extend(f.readlines())

    if extra_reqs:
        extra_path = os.path.join(COMFY_DIR, "requirements_extra.txt")
        existing_lines: set[str] = set()
        if os.path.exists(extra_path):
            existing_lines = set(open(extra_path, "r", encoding="utf-8").readlines())
        with open(extra_path, "a", encoding="utf-8") as out:
            for line in extra_reqs:
                if line not in existing_lines:
                    out.write(line)
                    existing_lines.add(line)

    # Copy uploaded workflows into user/default/workflows if present
    wf_stage = "/tmp/upload_workflows"
    if os.path.isdir(wf_stage):
        wf_dest = os.path.join(COMFY_DIR, "user", "default", "workflows")
        os.makedirs(wf_dest, exist_ok=True)
        for fname in os.listdir(wf_stage):
            if fname.endswith(".json"):
                shutil.copy2(os.path.join(wf_stage, fname), os.path.join(wf_dest, fname))

    # Determine new semantic version
    if requested_version:
        new_ver = requested_version if requested_version.startswith("v") else f"v{requested_version}"
    elif manifest.get("latest"):
        old_ver = extract_version_from_tar(manifest["latest"], profile)
        new_ver = bump_patch(old_ver)
    else:
        new_ver = "v1.0.0"

    tar_name = f"{profile}-{new_ver}.tar"
    tar_path = f"/tmp/{tar_name}"
    log(f"Packing uncompressed bundle {tar_name}...")
    run([
        "tar",
        "--exclude=ComfyUI/.git",
        "--exclude=ComfyUI/output/*",
        "--exclude=ComfyUI/temp/*",
        "--exclude=ComfyUI/models/checkpoints/*",
        "-cf", tar_path,
        "-C", "/content",
        "ComfyUI",
    ])

    dest_tar = f"{profile_dir}/{tar_name}"
    log(f"Uploading {tar_path} -> {dest_tar}...")
    run([rclone, "--config", RCLONE_CONF, "copyto", tar_path, dest_tar, "--multi-thread-streams", "8"])
    os.remove(tar_path)

    history = [h for h in (manifest.get("history") or []) if h != tar_name]
    history.insert(0, tar_name)
    keep = max(1, int(keep_versions or 3))
    pruned = history[keep:]
    history = history[:keep]

    new_manifest = {"latest": tar_name, "history": history}
    manifest_tmp = "/tmp/latest.json"
    with open(manifest_tmp, "w", encoding="utf-8") as f:
        json.dump(new_manifest, f, indent=2)
    run([rclone, "--config", RCLONE_CONF, "copyto", manifest_tmp, f"{profile_dir}/latest.json"])
    os.remove(manifest_tmp)

    for old_name in pruned:
        log(f"Pruning expired bundle version: {old_name}")
        run([rclone, "--config", RCLONE_CONF, "deletefile", f"{profile_dir}/{old_name}"], check=False)

    log(f"Published profile '{profile}' version {new_ver} ({tar_name}).")


def run_with_heartbeat(cmd: list[str], label: str, interval: int = 10) -> None:
    import time
    log(f"$ {' '.join(cmd)}")
    proc = subprocess.Popen(cmd)
    start = time.time()
    while proc.poll() is None:
        time.sleep(interval)
        if proc.poll() is None:
            log(f"{label} still running ({int(time.time() - start)}s elapsed)...")
    if proc.returncode != 0:
        raise RuntimeError(f"{label} failed with exit code {proc.returncode}")


def download_model_to_drive(
    rclone: str,
    drive_remote: str,
    drive_root: str,
    model_url: str,
    model_filename: str,
    subdir: str,
) -> None:
    if not model_url or not model_filename:
        return
    dest_dir = f"{drive_remote}:{drive_root}/models/{subdir}"
    run([rclone, "--config", RCLONE_CONF, "mkdir", dest_dir], check=False)
    dest = f"{dest_dir}/{model_filename}"

    # Fast single-pass stream: HuggingFace/HTTP -> Google Drive with 128M upload chunks
    log(f"Streaming model directly to remote storage: {dest}...")
    try:
        run_with_heartbeat(
            [
                rclone, "--config", RCLONE_CONF, "copyurl",
                model_url, dest,
                "--drive-chunk-size", "128M",
                "--stats", "5s",
                "--stats-one-line",
                "-v",
            ],
            "stream-upload",
            interval=8,
        )
        log(f"Model streamed directly: {dest}")
        return
    except Exception as exc:
        log(f"Direct stream copyurl failed ({exc}); falling back to disk + 128M chunked upload...")

    dl_dir = "/content/_dl_tmp"
    os.makedirs(dl_dir, exist_ok=True)
    local_tmp = os.path.join(dl_dir, model_filename)
    if shutil.which("aria2c"):
        run_with_heartbeat(["aria2c", "-x", "16", "-s", "16", "-k", "1M", "--summary-interval=10", "-o", model_filename, "-d", dl_dir, model_url], "download")
    else:
        run_with_heartbeat(["curl", "-fsSL", "--retry", "3", "-o", local_tmp, model_url], "download")

    size_mb = os.path.getsize(local_tmp) / (1024 * 1024)
    log(f"Downloaded {model_filename}: {size_mb:.1f} MiB")
    if size_mb < 50:
        raise RuntimeError(f"Downloaded file unexpectedly small ({size_mb:.1f} MiB)")

    run_with_heartbeat(
        [
            rclone, "--config", RCLONE_CONF, "copyto",
            local_tmp, dest,
            "--drive-chunk-size", "128M",
            "--stats", "5s",
            "--stats-one-line",
            "-v",
        ],
        "upload",
        interval=8,
    )
    os.remove(local_tmp)
    log(f"Model uploaded: {dest}")


def main() -> None:
    try:
        if os.path.exists(RCLONE_CONF):
            os.chmod(RCLONE_CONF, 0o600)
        with open(BUILD_CFG_PATH, "r", encoding="utf-8") as f:
            cfg = json.load(f)

        drive_remote = str(cfg.get("drive_remote", "")).strip()
        if not drive_remote:
            raise RuntimeError("drive_remote is required")
        drive_root = str(cfg.get("drive_root", "ComfyUI_Colab")).strip()
        profile = str(cfg.get("profile", "image")).strip() or "image"
        pack_env = bool(cfg.get("pack_env", True))
        incremental = bool(cfg.get("incremental", True))
        version = str(cfg.get("version", "")).strip()
        custom_nodes = cfg.get("custom_nodes") or []
        keep_versions = int(cfg.get("keep_versions", 3))

        rclone = ensure_rclone()
        if pack_env:
            build_profile_bundle(
                rclone, drive_remote, drive_root, profile, version, incremental, custom_nodes, keep_versions
            )

        model_url = str(cfg.get("model_url", "")).strip()
        model_filename = str(cfg.get("model_filename", "")).strip()
        model_subdir = str(cfg.get("model_subdir", "checkpoints")).strip() or "checkpoints"
        if model_url and model_filename:
            download_model_to_drive(rclone, drive_remote, drive_root, model_url, model_filename, model_subdir)

        print("BUILD_ASSETS_DONE", flush=True)
    finally:
        for p in (RCLONE_CONF, BUILD_CFG_PATH):
            try:
                if os.path.exists(p):
                    os.remove(p)
            except Exception:
                pass


if __name__ == "__main__":
    main()
