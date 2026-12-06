"""Harness-owned stand-in for the cmd/buildexecd sandbox control plane.

It is NOT the SUT. Isolation (namespaces, KCI), the audit chain and real command
execution are exercised only by the real daemon in SEC05/SEC07/SEC08; this stand-in
speaks the documented unix-socket wire contract (cmd/buildexecd/AGENTS.md §5) so the
agent-side binding (``agent/adapters/shell_adapter.py``) can be driven as a black box
across a real process boundary:

    Bearer token  -> scheduler-provisioned {session_id: token} sessions file
    per-session instance ownership (foreign or unknown instance -> 403 ERR_AUTH_INVALID)
    POST /v1/sandboxes?template=… · exec (fixed ``find`` argv only) · GET|PUT …/file
    POST …/snapshot (content-addressed) · DELETE …/sandboxes/{id}

No command other than the fixed ``find`` argv is emulated: anything else answers 502
ERR_SANDBOX_EXEC_FAILED. The journal records method/path/session/status per request and
never an authorization header.

Run as a process:
    python3 -B harness/fake_buildexecd.py --socket S --sessions F [--journal J] [--max-file-bytes N]
"""

from __future__ import annotations

import argparse
import hashlib
import http.server
import io
import json
import os
import posixpath
import re
import shutil
import signal
import socket
import socketserver
import subprocess
import sys
import tarfile
import tempfile
import threading
import time
from pathlib import Path
from typing import Any, Mapping
from urllib.parse import parse_qs, urlsplit

DEFAULT_MAX_FILE_BYTES = 64 << 20
_READINESS_TIMEOUT_S = 20.0
_JSON = "application/json"
_OCTETS = "application/octet-stream"
_FORBIDDEN = frozenset(':*?"<>|')
_RESOURCE_RE = re.compile(r"/v1/sandboxes/([^/]+)/(exec|file|snapshot)\Z")
_INSTANCE_RE = re.compile(r"/v1/sandboxes/([^/]+)\Z")


def _rel_path(path: str) -> str | None:
    """Mirror of ``sandbox.ValidateRelPath`` (kept independent of the agent-side copy)."""
    if (not path or len(path.encode("utf-8")) > 4096 or "\x00" in path
            or "\\" in path or path.startswith("/")):
        return None
    parts = posixpath.normpath(path).split("/")
    if any(part in ("", ".", "..") or (_FORBIDDEN & set(part)) for part in parts):
        return None
    return "/".join(parts)


def _observation(**overrides: Any) -> dict[str, Any]:
    payload = {"exit_code": 0, "signal": "", "stdout": "", "stderr": "", "truncated": False,
               "timed_out": False, "canceled": False, "duration_ms": 1, "max_rss_kib": 1024,
               "violations": []}
    payload.update(overrides)
    return payload


def _json(status: int, payload: Any) -> tuple[int, bytes, str]:
    return status, json.dumps(payload).encode("utf-8"), _JSON


class _ControlPlane:
    def __init__(self, sessions_file: str | Path, max_file_bytes: int,
                 journal_path: str | Path):
        table = json.loads(Path(sessions_file).read_text(encoding="utf-8"))
        self.tokens = {token: session for session, token in table.items()}
        self.max_file_bytes = max_file_bytes
        self.instances: dict[str, dict[str, Any]] = {}
        self._sequence = 0
        self._lock = threading.Lock()
        self._journal = open(journal_path, "a", encoding="utf-8")

    def journal(self, method: str, path: str, session: str | None, status: int) -> None:
        self._journal.write(json.dumps({
            "method": method, "path": path, "session": session, "status": status,
        }) + "\n")
        self._journal.flush()

    def close(self) -> None:
        self._journal.close()

    def handle(self, method: str, path: str, authorization: str | None,
               body: bytes) -> tuple[str | None, int, bytes, str]:
        url = urlsplit(path)
        if not authorization or not authorization.startswith("Bearer ") or len(authorization) <= 7:
            return None, *_json(401, {"code": "ERR_AUTH_INVALID"})
        session = self.tokens.get(authorization.removeprefix("Bearer "))
        if session is None:
            return None, *_json(403, {"code": "ERR_AUTH_INVALID"})
        return (session, *self._route(method, url, session, body))

    def _route(self, method: str, url, session: str, body: bytes) -> tuple[int, bytes, str]:
        if method == "POST" and url.path == "/v1/sandboxes":
            return self._create(session, body)
        resource = _RESOURCE_RE.match(url.path)
        if resource:
            with self._lock:
                instance = self.instances.get(resource.group(1))
                # 守护端先判归属：未知实例与跨会话实例同样是 403。
                if instance is None or instance["session"] != session:
                    return _json(403, {"code": "ERR_AUTH_INVALID"})
                kind, query = resource.group(2), parse_qs(url.query)
                if kind == "exec" and method == "POST":
                    return self._exec(instance, body)
                if kind == "file" and method == "GET":
                    return self._read(instance, query)
                if kind == "file" and method == "PUT":
                    return self._write(resource.group(1), instance, query, body)
                if kind == "snapshot" and method == "POST":
                    return self._snapshot(resource.group(1), instance)
            return _json(405, {"code": "ERR_REQUEST_INVALID"})
        instance = _INSTANCE_RE.match(url.path)
        if instance and method == "DELETE":
            return self._destroy(instance.group(1), session)
        return _json(405, {"code": "ERR_REQUEST_INVALID"})

    def _create(self, session: str, body: bytes) -> tuple[int, bytes, str]:
        files: dict[str, bytes] = {}
        if body:
            try:
                with tarfile.open(fileobj=io.BytesIO(body)) as archive:
                    for member in archive:
                        clean = _rel_path(member.name.rstrip("/"))
                        if member.isfile() and clean:
                            files[clean] = archive.extractfile(member).read()
            except tarfile.TarError:
                return _json(400, {"code": "ERR_SNAPSHOT_INVALID"})
        with self._lock:
            self._sequence += 1
            sandbox_id = f"sbx-{self._sequence}"
            self.instances[sandbox_id] = {"session": session, "files": files}
        return _json(201, {"sandbox_id": sandbox_id, "session_id": session})

    def _destroy(self, sandbox_id: str, session: str) -> tuple[int, bytes, str]:
        with self._lock:
            instance = self.instances.get(sandbox_id)
            if instance is None or instance["session"] != session:
                return _json(403, {"code": "ERR_AUTH_INVALID"})
            del self.instances[sandbox_id]
        return _json(200, {
            "sandbox_id": sandbox_id, "verified_zero_state": True,
            "removed_paths": [f"workspaces/{sandbox_id}"], "killed_groups": 0, "failures": [],
        })

    @staticmethod
    def _exec(instance: dict[str, Any], body: bytes) -> tuple[int, bytes, str]:
        try:
            request = json.loads(body)
        except ValueError:
            request = None
        if (not isinstance(request, dict) or set(request) != {"cmd", "timeout_seconds"}
                or not isinstance(request["cmd"], list)
                or not all(isinstance(item, str) for item in request["cmd"])):
            return _json(400, {"code": "ERR_SCHEMA_STRICT"})
        cmd = request["cmd"]
        if len(cmd) == 4 and cmd[0] == "find" and cmd[2:] == ["-type", "f"]:
            target = cmd[1]
            if target != "." and not _rel_path(target):
                return _json(400, {"code": "ERR_SCHEMA_STRICT"})
            names = sorted(rel for rel in instance["files"]
                           if target == "." or rel.startswith(target + "/"))
            stdout = "".join(("./" + rel if target == "." else rel) + "\n" for rel in names)
            return _json(200, _observation(stdout=stdout))
        return _json(502, {
            "code": "ERR_SANDBOX_EXEC_FAILED",
            "detail": "stand-in emulates only the fixed find argv",
            "result": _observation(exit_code=-1),
        })

    def _read(self, instance: dict[str, Any], query: dict) -> tuple[int, bytes, str]:
        clean = _rel_path((query.get("path") or [""])[0])
        if not clean:
            return _json(400, {"code": "ERR_SCHEMA_STRICT"})
        data = instance["files"].get(clean)
        if data is None:
            return _json(404, {"code": "ERR_SANDBOX_NOT_FOUND"})
        if len(data) > self.max_file_bytes:
            return _json(413, {"code": "ERR_SANDBOX_FILE_TOO_LARGE"})
        return 200, data, _OCTETS

    def _write(self, sandbox_id: str, instance: dict[str, Any], query: dict,
               body: bytes) -> tuple[int, bytes, str]:
        clean = _rel_path((query.get("path") or [""])[0])
        if not clean:
            return _json(400, {"code": "ERR_SCHEMA_STRICT"})
        if len(body) > self.max_file_bytes:
            return _json(413, {"code": "ERR_SANDBOX_FILE_TOO_LARGE"})
        instance["files"][clean] = body
        return _json(200, {"sandbox_id": sandbox_id})

    @staticmethod
    def _snapshot(sandbox_id: str, instance: dict[str, Any]) -> tuple[int, bytes, str]:
        buffer = io.BytesIO()
        with tarfile.open(fileobj=buffer, mode="w", format=tarfile.USTAR_FORMAT) as archive:
            for rel, data in sorted(instance["files"].items()):
                info = tarfile.TarInfo(rel)
                info.size, info.mode, info.mtime, info.uid, info.gid = len(data), 0o644, 0, 10001, 10001
                archive.addfile(info, io.BytesIO(data))
        return _json(201, {"sandbox_id": sandbox_id,
                          "snapshot_id": hashlib.sha256(buffer.getvalue()).hexdigest(),
                          "session_id": instance["session"]})


class _Handler(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def _dispatch(self):
        plane = self.server.plane
        length = int(self.headers.get("Content-Length") or 0)
        body = self.rfile.read(length) if length else b""
        session, status, payload, content_type = plane.handle(
            self.command, self.path, self.headers.get("Authorization"), body)
        plane.journal(self.command, self.path.split("?", 1)[0], session, status)
        self.send_response(status)
        self.send_header("Content-Type", content_type)
        self.send_header("Content-Length", str(len(payload)))
        self.end_headers()
        self.wfile.write(payload)

    do_GET = do_POST = do_PUT = do_DELETE = _dispatch

    def log_message(self, *args):
        pass


class _Server(socketserver.ThreadingUnixStreamServer):
    daemon_threads = True
    allow_reuse_address = True


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(
        description="stand-in for the buildexecd sandbox control plane")
    parser.add_argument("--socket", required=True)
    parser.add_argument("--sessions", required=True)
    parser.add_argument("--journal", required=True)
    parser.add_argument("--max-file-bytes", type=int, default=DEFAULT_MAX_FILE_BYTES)
    args = parser.parse_args(argv)

    socket_path = Path(args.socket)
    socket_path.unlink(missing_ok=True)
    plane = _ControlPlane(args.sessions, args.max_file_bytes, args.journal)
    server = _Server(str(socket_path), _Handler)
    server.plane = plane
    signal.signal(signal.SIGTERM, lambda *_: sys.exit(0))
    try:
        server.serve_forever(poll_interval=0.2)
    except KeyboardInterrupt:
        pass
    finally:
        server.server_close()
        socket_path.unlink(missing_ok=True)
        plane.close()
    return 0


class FakeBuildexecd:
    """Start the stand-in as a real local process and wait for its unix socket."""

    def __init__(self, sessions: Mapping[str, str], *,
                 max_file_bytes: int = DEFAULT_MAX_FILE_BYTES):
        self.sessions = dict(sessions)
        self.max_file_bytes = max_file_bytes
        # sun_path 上限 104 字节（darwin）：固定落在短路径的 /tmp 下。
        self.dir = Path(tempfile.mkdtemp(prefix="faked-bx-", dir="/tmp"))
        self.socket_path = self.dir / "bx.sock"
        self.sessions_file = self.dir / "sessions.json"
        self.journal_path = self.dir / "journal.jsonl"
        self.log_path = self.dir / "daemon.log"
        self._proc: subprocess.Popen | None = None

    def start(self) -> "FakeBuildexecd":
        fd = os.open(self.sessions_file, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
        with open(fd, "w", encoding="utf-8") as handle:
            json.dump(self.sessions, handle)
        with open(self.log_path, "ab") as log:
            self._proc = subprocess.Popen(
                [sys.executable, "-B", str(Path(__file__).resolve()),
                 "--socket", str(self.socket_path), "--sessions", str(self.sessions_file),
                 "--journal", str(self.journal_path),
                 "--max-file-bytes", str(self.max_file_bytes)],
                stdin=subprocess.DEVNULL, stdout=log, stderr=subprocess.STDOUT)
        deadline = time.monotonic() + _READINESS_TIMEOUT_S
        while time.monotonic() < deadline:
            if self.listening():
                return self
            if self._proc.poll() is not None:
                break
            time.sleep(0.05)
        raise RuntimeError("fake buildexecd did not come up: " + self.log_text()[-2000:])

    def listening(self) -> bool:
        try:
            with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as probe:
                probe.settimeout(1)
                probe.connect(str(self.socket_path))
            return True
        except OSError:
            return False

    def log_text(self) -> str:
        return self.log_path.read_text(encoding="utf-8", errors="replace") if self.log_path.exists() else ""

    def journal(self) -> list[dict]:
        if not self.journal_path.exists():
            return []
        return [json.loads(line) for line in self.journal_path.read_text(
            encoding="utf-8").splitlines() if line.strip()]

    def stop(self) -> None:
        proc, self._proc = self._proc, None
        if proc is not None and proc.poll() is None:
            proc.terminate()
            try:
                proc.wait(timeout=10)
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait(timeout=10)
        shutil.rmtree(self.dir, ignore_errors=True)

    def __enter__(self) -> "FakeBuildexecd":
        return self.start()

    def __exit__(self, *exc) -> None:
        self.stop()


if __name__ == "__main__":
    sys.exit(main())
