import concurrent.futures
import contextlib
import datetime
import hmac
import http.server
import json
import os
import re
import shutil
import threading
import time
import urllib.parse
import urllib.request

AGENT_CFG_PATH = os.environ.get("CP_AGENT_CFG", "/tmp/model_agent_cfg.json")
COMFY_DIR = os.environ.get("CP_COMFY_DIR", "/content/ComfyUI")
HEARTBEAT_FILE = os.environ.get("CP_HEARTBEAT_FILE", "/tmp/gateway_heartbeat")
DEFAULT_AGENT_PORT = 18199
_SECRET_RE = re.compile(r"(Bearer\s+)\S+", re.IGNORECASE)
_HF_RESOLVE_RE = re.compile(r"^https?://huggingface\.co/([^/]+/[^/]+)/resolve/([^/]+)/(.+)$")


def _redact(text: str) -> str:
    return _SECRET_RE.sub(r"\1<redacted>", text)


def _utc_now() -> str:
    return datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


def _log(msg: str) -> None:
    print(f"[model-agent {_utc_now()}] {_redact(msg)}", flush=True)


def _touch_heartbeat() -> None:
    parent = os.path.dirname(HEARTBEAT_FILE)
    if parent:
        with contextlib.suppress(OSError):
            os.makedirs(parent, exist_ok=True)
    with contextlib.suppress(OSError), open(HEARTBEAT_FILE, "wb"):
        pass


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


def _model_key(subdir: str, filename: str) -> str:
    return f"{subdir.lower()}/{filename.lower()}"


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


class ModelDownloadManager:
    def __init__(self, comfy_dir: str, stage_root: str, concurrency: int = 3, cache_min_bytes: int = 1024 * 1024) -> None:
        self.comfy_dir = comfy_dir
        self.stage_root = stage_root
        self.cache_min_bytes = max(1, int(cache_min_bytes))
        self._lock = threading.Lock()
        self._downloads: dict[str, dict] = {}
        self._seq = 0
        self._pool = concurrent.futures.ThreadPoolExecutor(max_workers=max(1, int(concurrency)))
        os.makedirs(self.stage_root, exist_ok=True)

    def _update(self, key: str, **fields: object) -> None:
        with self._lock:
            cur = self._downloads.get(key)
            if cur is None:
                return
            cur.update(fields)
            cur["updated_at"] = _utc_now()

    def snapshot(self) -> tuple[list[dict], int]:
        with self._lock:
            items = [dict(v) for v in self._downloads.values()]
        items.sort(key=lambda d: (str(d.get("subdir", "")), str(d.get("filename", ""))))
        active = sum(1 for d in items if d.get("status") in ("queued", "downloading"))
        if active > 0:
            _touch_heartbeat()
        return items, active

    def enqueue(self, models: list[dict], hf_tok: str) -> tuple[list[str], list[str], list[dict]]:
        enqueued: list[str] = []
        skipped: list[str] = []
        to_submit: list[tuple[int, str, str, str, str]] = []

        with self._lock:
            for item in models:
                if not isinstance(item, dict):
                    continue
                url = str(item.get("url", "")).strip()
                filename = os.path.basename(str(item.get("filename", "")).strip().replace("\\", "/"))
                if not url or not filename or filename in (".", ".."):
                    continue
                subdir = _sanitize_subdir(str(item.get("subdir", "checkpoints")))
                key = _model_key(subdir, filename)
                cur = self._downloads.get(key)
                if cur is not None and cur.get("status") != "failed":
                    skipped.append(f"{subdir}/{filename}")
                    continue

                self._seq += 1
                seq = self._seq
                self._downloads[key] = {
                    "filename": filename,
                    "subdir": subdir,
                    "url": url,
                    "status": "queued",
                    "downloaded_bytes": 0,
                    "total_bytes": 0,
                    "percent": 0,
                    "speed_mbps": 0.0,
                    "error": "",
                    "updated_at": _utc_now(),
                }
                to_submit.append((seq, key, filename, subdir, url))
                enqueued.append(f"{subdir}/{filename}")

        if to_submit:
            _touch_heartbeat()
            for seq, key, filename, subdir, url in to_submit:
                self._pool.submit(self._pull_one, seq, key, filename, subdir, url, hf_tok)

        snap, _ = self.snapshot()
        return enqueued, skipped, snap

    def _pull_one(self, seq: int, key: str, filename: str, subdir: str, url: str, hf_tok: str) -> None:
        final_dir = os.path.join(self.comfy_dir, "models", subdir)
        os.makedirs(final_dir, exist_ok=True)
        final_path = os.path.join(final_dir, filename)
        if os.path.exists(final_path) and os.path.getsize(final_path) >= self.cache_min_bytes:
            sz = os.path.getsize(final_path)
            self._update(
                key,
                status="cached",
                downloaded_bytes=sz,
                total_bytes=sz,
                percent=100,
                speed_mbps=0.0,
                error="",
            )
            _log(f"Cached: {subdir}/{filename} ({sz / (1024 * 1024):.1f} MiB)")
            return

        job_dir = os.path.join(self.stage_root, f"job_{int(time.time())}_{seq:04d}")
        os.makedirs(job_dir, exist_ok=True)
        stage_path = os.path.join(job_dir, filename)
        t0 = time.time()
        total_bytes = _probe_content_length(url, hf_tok)
        self._update(
            key,
            status="downloading",
            downloaded_bytes=0,
            total_bytes=total_bytes,
            percent=0,
            speed_mbps=0.0,
            error="",
        )
        _touch_heartbeat()

        try:
            hf_match = _HF_RESOLVE_RE.match(url)
            if hf_match:
                self._pull_hf(key, filename, subdir, hf_match, job_dir, stage_path, hf_tok, t0, total_bytes)
            else:
                self._pull_http(key, filename, subdir, url, stage_path, hf_tok, t0, total_bytes)

            final_size = os.path.getsize(stage_path)
            os.replace(stage_path, final_path)
            elapsed = max(0.01, time.time() - t0)
            speed = round((final_size / (1024 * 1024)) / elapsed, 2)
            self._update(
                key,
                status="done",
                downloaded_bytes=final_size,
                total_bytes=final_size,
                percent=100,
                speed_mbps=speed,
                error="",
            )
            _log(f"Ready: {subdir}/{filename} ({final_size / (1024 * 1024):.1f} MiB in {elapsed:.1f}s, {speed:.1f} MiB/s)")
        except Exception as exc:
            err_msg = _redact(str(exc))
            self._update(
                key,
                status="failed",
                downloaded_bytes=0,
                total_bytes=total_bytes,
                percent=0,
                speed_mbps=0.0,
                error=err_msg,
            )
            _log(f"Failed: {subdir}/{filename}: {err_msg}")
        finally:
            shutil.rmtree(job_dir, ignore_errors=True)
            _touch_heartbeat()

    def _pull_hf(
        self,
        key: str,
        filename: str,
        subdir: str,
        hf_match: re.Match[str],
        job_dir: str,
        stage_path: str,
        hf_tok: str,
        t0: float,
        total_bytes: int,
    ) -> None:
        repo_id = hf_match.group(1)
        revision = hf_match.group(2)
        hf_file = urllib.parse.unquote(hf_match.group(3))
        _log(f"Pulling {subdir}/{filename} via huggingface_hub (Xet high-perf)...")
        stop_hb = threading.Event()

        def _hb() -> None:
            while not stop_hb.wait(0.8):
                _touch_heartbeat()
                cur_bytes = _dir_size_bytes(job_dir)
                elapsed = max(0.1, time.time() - t0)
                speed = round((cur_bytes / (1024 * 1024)) / elapsed, 2)
                pct = min(99, int(cur_bytes * 100 / total_bytes)) if total_bytes > 0 else 0
                self._update(
                    key,
                    status="downloading",
                    downloaded_bytes=cur_bytes,
                    total_bytes=total_bytes,
                    percent=pct,
                    speed_mbps=speed,
                )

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

    def _pull_http(
        self,
        key: str,
        filename: str,
        subdir: str,
        url: str,
        stage_path: str,
        hf_tok: str,
        t0: float,
        total_bytes: int,
    ) -> None:
        _log(f"Pulling {subdir}/{filename} via HTTPS stream...")
        headers = {"User-Agent": "colab-gateway/1.0"}
        if hf_tok and "huggingface.co" in url:
            headers["Authorization"] = f"Bearer {hf_tok}"
        req = urllib.request.Request(url, headers=headers)
        part_path = stage_path + ".part"
        downloaded_bytes = 0
        last_emit = t0
        chunk_size = 256 * 1024 if (0 < total_bytes < 4 * 1024 * 1024) else 2 * 1024 * 1024
        with urllib.request.urlopen(req, timeout=120) as resp, open(part_path, "wb") as out:
            cl = resp.headers.get("Content-Length")
            if total_bytes == 0 and cl and cl.isdigit():
                total_bytes = int(cl)
            while True:
                chunk = resp.read(chunk_size)
                if not chunk:
                    break
                out.write(chunk)
                downloaded_bytes += len(chunk)
                now = time.time()
                if now - last_emit >= 0.4:
                    _touch_heartbeat()
                    elapsed = max(0.1, now - t0)
                    speed = round((downloaded_bytes / (1024 * 1024)) / elapsed, 2)
                    pct = min(99, int(downloaded_bytes * 100 / total_bytes)) if total_bytes > 0 else 0
                    self._update(
                        key,
                        status="downloading",
                        downloaded_bytes=downloaded_bytes,
                        total_bytes=total_bytes,
                        percent=pct,
                        speed_mbps=speed,
                    )
                    last_emit = now
        os.replace(part_path, stage_path)


class _AgentHTTPServer(http.server.ThreadingHTTPServer):
    allow_reuse_address = True
    daemon_threads = True

    def __init__(self, server_address: tuple[str, int], handler_cls: type[http.server.BaseHTTPRequestHandler], token: str, mgr: ModelDownloadManager) -> None:
        self.agent_token = token
        self.mgr = mgr
        super().__init__(server_address, handler_cls)


class _AgentHandler(http.server.BaseHTTPRequestHandler):
    server: _AgentHTTPServer

    def log_message(self, format: str, *args: object) -> None:
        return

    def _send_json(self, code: int, payload: dict) -> None:
        body = json.dumps(payload, ensure_ascii=False).encode("utf-8")
        self.send_response(code)
        self.send_header("Content-Type", "application/json; charset=utf-8")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def _authorized(self) -> bool:
        expected = self.server.agent_token
        if not expected:
            return False
        auth = str(self.headers.get("Authorization", "")).strip()
        if not auth.lower().startswith("bearer "):
            return False
        got = auth[7:].strip()
        return hmac.compare_digest(got, expected)

    def do_GET(self) -> None:
        if not self._authorized():
            self._send_json(401, {"error": "unauthorized"})
            return
        path = urllib.parse.urlsplit(self.path).path
        if path == "/health":
            self._send_json(200, {"ok": True, "pid": os.getpid(), "comfy_dir": self.server.mgr.comfy_dir})
            return
        if path == "/status":
            downloads, active = self.server.mgr.snapshot()
            self._send_json(200, {"downloads": downloads, "active_count": active})
            return
        self._send_json(404, {"error": "not found"})

    def do_POST(self) -> None:
        if not self._authorized():
            self._send_json(401, {"error": "unauthorized"})
            return
        path = urllib.parse.urlsplit(self.path).path
        if path != "/pull":
            self._send_json(404, {"error": "not found"})
            return
        try:
            length = int(self.headers.get("Content-Length", "0") or "0")
        except ValueError:
            self._send_json(400, {"error": "invalid Content-Length"})
            return
        if length <= 0 or length > 4 * 1024 * 1024:
            self._send_json(400, {"error": "invalid request body size"})
            return
        raw = self.rfile.read(length)
        try:
            body = json.loads(raw.decode("utf-8"))
        except Exception as exc:
            self._send_json(400, {"error": f"invalid json: {exc}"})
            return
        models = body.get("models")
        if not isinstance(models, list) or not models:
            self._send_json(400, {"error": "models array is required"})
            return
        hf_tok = str(body.get("hf_token", "") or "").strip()
        try:
            enqueued, skipped, downloads = self.server.mgr.enqueue(models, hf_tok)
        except Exception as exc:
            self._send_json(400, {"error": _redact(str(exc))})
            return
        self._send_json(202, {"enqueued": enqueued, "skipped": skipped, "downloads": downloads})


def _load_runtime_config() -> tuple[int, str, int]:
    port = int(os.environ.get("CP_AGENT_PORT", str(DEFAULT_AGENT_PORT)) or DEFAULT_AGENT_PORT)
    token = os.environ.get("CP_AGENT_TOKEN", "").strip()
    concurrency = int(os.environ.get("CP_AGENT_CONCURRENCY", "3") or "3")
    if os.path.exists(AGENT_CFG_PATH):
        try:
            with open(AGENT_CFG_PATH, "r", encoding="utf-8") as fp:
                cfg = json.load(fp)
            if not token:
                token = str(cfg.get("token", "")).strip()
            if cfg.get("port"):
                port = int(cfg["port"])
            if cfg.get("concurrency"):
                concurrency = int(cfg["concurrency"])
        finally:
            with contextlib.suppress(OSError):
                os.remove(AGENT_CFG_PATH)
    return port, token, max(1, concurrency)


def main() -> None:
    os.environ["HF_XET_HIGH_PERFORMANCE"] = "1"
    os.environ["HF_HUB_DISABLE_PROGRESS_BARS"] = "1"

    port, token, concurrency = _load_runtime_config()
    if not token:
        raise RuntimeError("model agent bearer token is required")

    stage_root = os.environ.get("CP_STAGE_ROOT", "").strip()
    if not stage_root:
        stage_root = os.path.join(COMFY_DIR, "_dl_stage") if COMFY_DIR != "/content/ComfyUI" else "/content/_dl_stage"
    cache_min = int(os.environ.get("CP_CACHE_MIN_BYTES", str(1024 * 1024)) or str(1024 * 1024))

    mgr = ModelDownloadManager(COMFY_DIR, stage_root, concurrency=concurrency, cache_min_bytes=cache_min)
    server = _AgentHTTPServer(("127.0.0.1", port), _AgentHandler, token, mgr)
    _log(f"Listening on 127.0.0.1:{port} (comfy_dir={COMFY_DIR}, concurrency={concurrency})")
    server.serve_forever()


if __name__ == "__main__":
    main()
