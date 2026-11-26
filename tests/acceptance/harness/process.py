"""Process & subprocess helpers: black-box command execution only.

All OS-level interactions with SUT binaries go through here so that raw
stdout/stderr/exit-codes land in the evidence store automatically.
"""

from __future__ import annotations

import json
import os
import signal
import socket
import subprocess
import time
from dataclasses import dataclass, field
from pathlib import Path
from typing import Optional, Union
import urllib.request


@dataclass
class ProcResult:
    cmd: list
    exit_code: int
    stdout: str
    stderr: str
    duration_ms: int
    timed_out: bool = False

    @property
    def ok(self) -> bool:
        return self.exit_code == 0 and not self.timed_out

    def as_dict(self) -> dict:
        return {
            "cmd": self.cmd,
            "exit_code": self.exit_code,
            "stdout": self.stdout,
            "stderr": self.stderr,
            "duration_ms": self.duration_ms,
            "timed_out": self.timed_out,
        }

    def combined(self) -> str:
        return (self.stdout or "") + ("\n--- stderr ---\n" + self.stderr if self.stderr else "")


def run(cmd: Union[str, list], timeout: int = 120, env: Optional[dict] = None,
        cwd: Optional[Union[str, Path]] = None, check: bool = False,
        stdin_text: Optional[str] = None) -> ProcResult:
    cmd_list = [str(cmd)] if isinstance(cmd, (str, Path)) else [str(c) for c in cmd]
    merged_env = dict(os.environ)
    if env:
        merged_env.update(env)
    t0 = time.monotonic()
    try:
        proc = subprocess.run(
            cmd_list, capture_output=True, text=True, timeout=timeout,
            env=merged_env, cwd=str(cwd) if cwd else None,
            input=stdin_text,
        )
        result = ProcResult(cmd_list, proc.returncode, proc.stdout or "", proc.stderr or "",
                            int((time.monotonic() - t0) * 1000))
    except subprocess.TimeoutExpired as exc:
        result = ProcResult(cmd_list, -1, (exc.stdout or b"").decode() if isinstance(exc.stdout, bytes) else (exc.stdout or ""),
                            (exc.stderr or b"").decode() if isinstance(exc.stderr, bytes) else (exc.stderr or ""),
                            int((time.monotonic() - t0) * 1000), timed_out=True)
    if check and not result.ok:
        raise RuntimeError(f"command failed ({result.exit_code}): {cmd_list}\n{result.combined()}")
    return result


def _kill_hard(proc: subprocess.Popen) -> None:
    try:
        os.kill(proc.pid, signal.SIGKILL)
    except ProcessLookupError:
        pass


class BackgroundProc:
    """A supervised background process (daemon under test or helper)."""

    def __init__(self, cmd: list, log_path: Path, env: Optional[dict] = None,
                 cwd: Optional[Union[str, Path]] = None):
        self.cmd = [str(c) for c in cmd]
        self.log_path = Path(log_path)
        self.log_path.parent.mkdir(parents=True, exist_ok=True)
        merged_env = dict(os.environ)
        if env:
            merged_env.update(env)
        self.log_file = open(self.log_path, "ab")
        self.popen = subprocess.Popen(
            self.cmd, stdout=self.log_file, stderr=subprocess.STDOUT,
            env=merged_env, cwd=str(cwd) if cwd else None,
            start_new_session=True,
        )

    @property
    def pid(self) -> int:
        return self.popen.pid

    def poll(self) -> Optional[int]:
        return self.popen.poll()

    def is_running(self) -> bool:
        return self.poll() is None

    def wait(self, timeout: float) -> int:
        try:
            return self.popen.wait(timeout=timeout)
        except subprocess.TimeoutExpired:
            raise

    def terminate(self) -> None:
        if self.is_running():
            self.popen.terminate()

    def kill(self) -> None:
        """SIGKILL the whole process group (fault injection)."""
        try:
            os.killpg(os.getpgid(self.popen.pid), signal.SIGKILL)
        except (ProcessLookupError, PermissionError):
            _kill_hard(self.popen)
        try:
            self.popen.wait(timeout=10)
        except subprocess.TimeoutExpired:
            _kill_hard(self.popen)

    def stop(self) -> int:
        if self.is_running():
            self.terminate()
            try:
                self.popen.wait(timeout=10)
            except subprocess.TimeoutExpired:
                self.kill()
        try:
            self.log_file.close()
        except OSError:
            pass
        return self.popen.returncode if self.popen.returncode is not None else 0

    def log_text(self, tail_bytes: int = 200_000) -> str:
        try:
            with open(self.log_path, "rb") as f:
                f.seek(0, os.SEEK_END)
                size = f.tell()
                f.seek(max(0, size - tail_bytes))
                return f.read().decode("utf-8", errors="replace")
        except FileNotFoundError:
            return ""


def wait_unix_socket(path, timeout: float = 15.0, interval: float = 0.25) -> bool:
    """Wait for a unix domain socket file to appear and accept connections.

    cmd/buildexecd listens on a unix socket (no TCP listener exists); the
    socket file is removed on graceful exit and created at Serve() start.
    """
    deadline = time.monotonic() + timeout
    target = Path(path) if not isinstance(path, Path) else path
    while time.monotonic() < deadline:
        if target.exists():
            try:
                with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as s:
                    s.settimeout(2)
                    s.connect(str(target))
                    return True
            except OSError:
                pass
        time.sleep(interval)
    return False


def wait_tcp(addr: str, timeout: float = 15.0, interval: float = 0.25) -> bool:
    host, _, port = addr.rpartition(":")
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        try:
            with socket.create_connection((host, int(port)), timeout=2):
                return True
        except OSError:
            time.sleep(interval)
    return False


def wait_http(url: str, timeout: float = 15.0, interval: float = 0.3,
              expect_status: Optional[int] = None) -> bool:
    deadline = time.monotonic() + timeout
    last_error: Optional[str] = None
    while time.monotonic() < deadline:
        try:
            with urllib.request.urlopen(url, timeout=3) as resp:
                if expect_status is None or resp.status == expect_status:
                    return True
        except urllib.error.HTTPError as exc:
            if expect_status is not None and exc.code == expect_status:
                return True
            last_error = f"HTTP {exc.code}"
        except Exception as exc:  # noqa: BLE001 — connectivity probe
            last_error = str(exc)
        time.sleep(interval)
    return False


def wait_until(predicate, timeout: float = 30.0, interval: float = 0.2):
    """Poll until predicate() is truthy; returns its value or None."""
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        value = predicate()
        if value:
            return value
        time.sleep(interval)
    return None


def read_json(path: Union[str, Path]) -> Optional[dict]:
    try:
        return json.loads(Path(path).read_text(encoding="utf-8"))
    except FileNotFoundError:
        return None
    except (json.JSONDecodeError, OSError):
        return None


def read_jsonl(path: Union[str, Path]) -> list[dict]:
    out = []
    p = Path(path)
    if not p.exists():
        return out
    for line in p.read_text(encoding="utf-8", errors="replace").splitlines():
        line = line.strip()
        if not line:
            continue
        try:
            out.append(json.loads(line))
        except json.JSONDecodeError:
            out.append({"_unparsable": line})
    return out


def port_in_use(port: int) -> bool:
    try:
        with socket.create_connection(("127.0.0.1", port), timeout=1):
            return True
    except OSError:
        return False
