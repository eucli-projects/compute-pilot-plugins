import concurrent.futures
import contextlib
import json
import os
import re
import shutil
import threading
import time
import urllib.parse
import urllib.request

COMFY_DIR = "/content/ComfyUI"
HEARTBEAT_FILE = "/tmp/gateway_heartbeat"
PROGRESS_PREFIX = "CP_MODEL_PROGRESS "
_PRINT_LOCK = threading.Lock()
_SECRET_RE = re.compile(r"(Bearer\s+)\S+", re.IGNORECASE)
_HF_RESOLVE_RE = re.compile(r"^https?://huggingface\.co/([^/]+/[^/]+)/resolve/([^/]+)/(.+)$")


def _redact(text: str) -> str:
    return _SECRET_RE.sub(r"\1<redacted>", text)


def _touch_heartbeat() -> None:
    with contextlib.suppress(OSError), open(HEARTBEAT_FILE, "wb"):
        pass


def emit_progress(
    filename: str,
    subdir: str,
    status: str,
    downloaded_bytes: int = 0,
    total_bytes: int = 0,
    percent: int = 0,
    speed_mbps: float = 0.0,
    error: str = "",
) -> None:
    payload: dict = {
        "filename": filename,
        "subdir": subdir,
        "status": status,
        "downloaded_bytes": max(0, int(downloaded_bytes)),
        "total_bytes": max(0, int(total_bytes)),
        "percent": max(0, min(100, int(percent))),
        "speed_mbps": round(max(0.0, float(speed_mbps)), 2),
    }
    if error:
        payload["error"] = _redact(error)
    with _PRINT_LOCK:
        print(PROGRESS_PREFIX + json.dumps(payload, ensure_ascii=False), flush=True)


def log(msg: str) -> None:
    with _PRINT_LOCK:
        print(f"[models] {_redact(msg)}", flush=True)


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


def _probe_content_length(url: str, hf_tok: str) -> int:
    headers = {"User-Agent": "colab-gateway/1.0"}
    if hf_tok and "huggingface.co" in url:
        headers["Authorization"] = f"Bearer {hf_tok}"
    req = urllib.request.Request(url, headers=headers, method="HEAD")
    with contextlib.suppress(Exception), urllib.request.urlopen(req, timeout=12) as resp:
        cl = resp.headers.get("Content-Length")
        if cl and cl.isdigit():
            return int(cl)
    return 0


def _pull_one_model(idx: int, item: dict, stage_root: str, hf_tok: str) -> None:
    url = str(item.get("url", "")).strip()
    filename = os.path.basename(str(item.get("filename", "")).strip())
    subdir = _sanitize_subdir(str(item.get("subdir", "checkpoints")))
    if not url or not filename:
        return

    final_dir = os.path.join(COMFY_DIR, "models", subdir)
    os.makedirs(final_dir, exist_ok=True)
    final_path = os.path.join(final_dir, filename)
    if os.path.exists(final_path) and os.path.getsize(final_path) > 1024 * 1024:
        sz = os.path.getsize(final_path)
        emit_progress(filename, subdir, "cached", sz, sz, 100, 0.0)
        log(f"Cached: {subdir}/{filename} ({sz / (1024 * 1024):.1f} MiB)")
        return

    job_dir = os.path.join(stage_root, f"job_{int(time.time())}_{idx:02d}")
    os.makedirs(job_dir, exist_ok=True)
    stage_path = os.path.join(job_dir, filename)

    t0 = time.time()
    total_bytes = _probe_content_length(url, hf_tok)
    emit_progress(filename, subdir, "downloading", 0, total_bytes, 0, 0.0)
    _touch_heartbeat()

    try:
        hf_match = _HF_RESOLVE_RE.match(url)
        if hf_match:
            repo_id, revision, hf_file = (
                hf_match.group(1),
                hf_match.group(2),
                urllib.parse.unquote(hf_match.group(3)),
            )
            log(f"Pulling {subdir}/{filename} via huggingface_hub (Xet high-perf)...")
            stop_hb = threading.Event()

            def _hb() -> None:
                while not stop_hb.wait(1.0):
                    _touch_heartbeat()
                    cur_bytes = _dir_size_bytes(job_dir)
                    elapsed = max(0.1, time.time() - t0)
                    speed = (cur_bytes / (1024 * 1024)) / elapsed
                    pct = min(99, int(cur_bytes * 100 / total_bytes)) if total_bytes > 0 else 0
                    emit_progress(filename, subdir, "downloading", cur_bytes, total_bytes, pct, speed)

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
                hb_thread.join(timeout=1.5)

            if os.path.abspath(downloaded) != os.path.abspath(stage_path):
                os.replace(downloaded, stage_path)
        else:
            log(f"Pulling {subdir}/{filename} via HTTPS stream...")
            headers = {"User-Agent": "colab-gateway/1.0"}
            if hf_tok and "huggingface.co" in url:
                headers["Authorization"] = f"Bearer {hf_tok}"
            req = urllib.request.Request(url, headers=headers)
            part_path = stage_path + ".part"
            downloaded_bytes = 0
            last_emit = t0
            with urllib.request.urlopen(req, timeout=300) as resp, open(part_path, "wb") as out:
                cl = resp.headers.get("Content-Length")
                if total_bytes == 0 and cl and cl.isdigit():
                    total_bytes = int(cl)
                while True:
                    chunk = resp.read(2 * 1024 * 1024)
                    if not chunk:
                        break
                    out.write(chunk)
                    downloaded_bytes += len(chunk)
                    now = time.time()
                    if now - last_emit >= 1.0:
                        _touch_heartbeat()
                        elapsed = max(0.1, now - t0)
                        speed = (downloaded_bytes / (1024 * 1024)) / elapsed
                        pct = min(99, int(downloaded_bytes * 100 / total_bytes)) if total_bytes > 0 else 0
                        emit_progress(filename, subdir, "downloading", downloaded_bytes, total_bytes, pct, speed)
                        last_emit = now
            os.replace(part_path, stage_path)

        final_size = os.path.getsize(stage_path)
        os.replace(stage_path, final_path)
        elapsed = max(0.01, time.time() - t0)
        speed = (final_size / (1024 * 1024)) / elapsed
        emit_progress(filename, subdir, "done", final_size, final_size, 100, speed)
        log(f"Ready: {subdir}/{filename} ({final_size / (1024 * 1024):.1f} MiB in {elapsed:.1f}s, {speed:.1f} MiB/s)")
    except Exception as exc:
        emit_progress(filename, subdir, "failed", 0, total_bytes, 0, 0.0, str(exc))
        log(f"Failed: {subdir}/{filename}: {exc}")
    finally:
        shutil.rmtree(job_dir, ignore_errors=True)
        _touch_heartbeat()


def main() -> None:
    cfg_path = os.environ.get("CP_PULL_CFG", "/tmp/pull_models.json")
    if not os.path.exists(cfg_path):
        raise RuntimeError(f"model pull config not found: {cfg_path}")
    try:
        with open(cfg_path, "r", encoding="utf-8") as fp:
            cfg = json.load(fp)
    finally:
        with contextlib.suppress(OSError):
            os.remove(cfg_path)

    models = cfg.get("models") or []
    if not models:
        return

    hf_tok = os.environ.get("HF_TOKEN", "").strip()
    os.environ["HF_XET_HIGH_PERFORMANCE"] = "1"
    os.environ["HF_HUB_DISABLE_PROGRESS_BARS"] = "1"

    stage_root = "/content/_dl_stage"
    os.makedirs(stage_root, exist_ok=True)
    max_workers = max(1, min(int(cfg.get("concurrency", 3) or 3), len(models)))

    with concurrent.futures.ThreadPoolExecutor(max_workers=max_workers) as pool:
        futs = [pool.submit(_pull_one_model, idx, item, stage_root, hf_tok) for idx, item in enumerate(models)]
        for fut in concurrent.futures.as_completed(futs):
            fut.result()


if __name__ == "__main__":
    main()
