"""KCI 反向 agent：在沙箱内长轮询桥接任务并回传执行结果。"""

from __future__ import annotations

import base64
import binascii
import logging
import os
import secrets
import signal
import socket
import stat
import subprocess
import threading
from pathlib import Path
from typing import Any

import requests


HOME = Path(os.environ.get("HOME", "/home/dev"))
DEFAULT_BRIDGE_URL = "http://<bridge-host>:8080"
MAX_OUTPUT_BYTES = 64 * 1024 * 1024
STOP = threading.Event()
ACTIVE_PROCESS = None
ACTIVE_LOCK = threading.Lock()
SESSION = None


def validate_argv(argv: Any) -> list[str]:
    if (
        not isinstance(argv, list)
        or not argv
        or any(not isinstance(arg, str) or not arg or "\0" in arg for arg in argv)
    ):
        raise ValueError("invalid argv")
    return argv


def positive_int(value: Any, maximum: int) -> int:
    if type(value) is not int or not 1 <= value <= maximum:
        raise ValueError("invalid integer")
    return value


def cap_output(stdout: bytes, stderr: bytes, limit: int) -> tuple[bytes, bytes, bool]:
    if limit <= 0:
        raise ValueError("invalid output cap")
    truncated = len(stdout) + len(stderr) > limit
    stdout = stdout[:limit]
    stderr = stderr[: limit - len(stdout)]
    return stdout, stderr, truncated


def resolve_home_path(raw: Any, home: Path = HOME) -> Path:
    if not isinstance(raw, str) or not raw or "\0" in raw or "\\" in raw:
        raise ValueError("invalid path")
    relative = Path(raw)
    if relative.is_absolute() or str(relative) == "." or ".." in relative.parts:
        raise ValueError("path leaves HOME")
    root = home.resolve()
    resolved = root.joinpath(relative).resolve()
    if resolved == root or root not in resolved.parents:
        raise ValueError("path leaves HOME")
    return resolved


def open_directory(home: Path, parts: tuple[str, ...], create: bool) -> int:
    flags = os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW
    directory = os.open(home, flags)
    try:
        for part in parts:
            try:
                next_directory = os.open(part, flags, dir_fd=directory)
            except FileNotFoundError:
                if not create:
                    raise
                os.mkdir(part, 0o755, dir_fd=directory)
                next_directory = os.open(part, flags, dir_fd=directory)
            os.close(directory)
            directory = next_directory
        return directory
    except Exception:
        os.close(directory)
        raise


def read_home_file(raw: str, limit: int, home: Path = HOME) -> tuple[bytes, bool]:
    resolve_home_path(raw, home)
    parts = Path(raw).parts
    directory = open_directory(home, parts[:-1], False)
    try:
        file_descriptor = os.open(parts[-1], os.O_RDONLY | os.O_NOFOLLOW, dir_fd=directory)
        with os.fdopen(file_descriptor, "rb") as source:
            if not stat.S_ISREG(os.fstat(source.fileno()).st_mode):
                raise ValueError("not a regular file")
            data = source.read(limit + 1)
        return data[:limit], len(data) > limit
    finally:
        os.close(directory)


def write_home_file(raw: str, data: bytes, home: Path = HOME) -> None:
    resolve_home_path(raw, home)
    parts = Path(raw).parts
    directory = open_directory(home, parts[:-1], True)
    temporary = ".kci-agent-write-" + secrets.token_hex(8)
    try:
        try:
            file_descriptor = os.open(
                temporary,
                os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW,
                0o644,
                dir_fd=directory,
            )
            with os.fdopen(file_descriptor, "wb") as target:
                target.write(data)
                target.flush()
                os.fsync(target.fileno())
            os.replace(
                temporary,
                parts[-1],
                src_dir_fd=directory,
                dst_dir_fd=directory,
            )
            os.fsync(directory)
        finally:
            try:
                os.unlink(temporary, dir_fd=directory)
            except FileNotFoundError:
                pass
    finally:
        os.close(directory)


def result(task: dict[str, Any], exit_code: int = 0, stdout: bytes = b"",
           stderr: bytes = b"", truncated: bool = False, error: str = "") -> dict[str, Any]:
    return {
        "task_id": task.get("task_id", ""),
        "exit_code": exit_code,
        "stdout_b64": base64.b64encode(stdout).decode(),
        "stderr_b64": base64.b64encode(stderr).decode(),
        "truncated": truncated,
        "error": error,
    }


def execute_task(task: dict[str, Any], home: Path = HOME) -> dict[str, Any]:
    try:
        kind = task.get("kind")
        output_cap = positive_int(task.get("output_cap_bytes", 256 * 1024), MAX_OUTPUT_BYTES)
        if kind == "ping":
            return result(task, stdout=b"ok")
        if kind == "exec":
            argv = validate_argv(task.get("argv"))
            budget = positive_int(task.get("budget_seconds", 60), 900)
            env = task.get("env")
            if env is not None and (
                not isinstance(env, dict)
                or any(not isinstance(key, str) or not isinstance(value, str) for key, value in env.items())
            ):
                raise ValueError("invalid env")
            returncode, raw_stdout, raw_stderr, timed_out = run_process(argv, budget, home, env)
            stdout, stderr, truncated = cap_output(raw_stdout, raw_stderr, output_cap)
            if STOP.is_set():
                return result(task, 143, stdout, stderr, truncated, "terminated")
            if timed_out:
                return result(task, 124, stdout, stderr, truncated, "timeout")
            return result(task, returncode, stdout, stderr, truncated)
        if kind == "read":
            data, truncated = read_home_file(task.get("path"), output_cap, home)
            return result(task, stdout=data, truncated=truncated)
        if kind == "write":
            encoded = task.get("data_b64")
            if not isinstance(encoded, str):
                raise ValueError("invalid data_b64")
            try:
                data = base64.b64decode(encoded, validate=True)
            except binascii.Error as exc:
                raise ValueError("invalid data_b64") from exc
            if len(data) > output_cap:
                raise ValueError("write exceeds output cap")
            write_home_file(task.get("path"), data, home)
            return result(task)
        raise ValueError("unsupported task kind")
    except Exception as exc:
        return result(task, 1, error=f"{type(exc).__name__}: {exc}"[:400])


def kill_active_process(process: subprocess.Popen) -> None:
    try:
        os.killpg(process.pid, signal.SIGKILL)
    except ProcessLookupError:
        pass


def run_process(argv: list[str], budget: int, home: Path, env: dict[str, str] | None):
    global ACTIVE_PROCESS
    # 进程组句柄同时供超时与 SIGTERM 回收。
    process = subprocess.Popen(
        argv,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        cwd=home,
        env=env,
        start_new_session=True,
    )
    with ACTIVE_LOCK:
        ACTIVE_PROCESS = process
    timed_out = False
    try:
        try:
            stdout, stderr = process.communicate(timeout=budget)
        except subprocess.TimeoutExpired:
            timed_out = True
            kill_active_process(process)
            stdout, stderr = process.communicate()
        return process.returncode, stdout, stderr, timed_out
    finally:
        with ACTIVE_LOCK:
            ACTIVE_PROCESS = None


def backoff_seconds(failures: int) -> int:
    return min(30, 1 << min(max(failures - 1, 0), 5))


def deliver_result(session: requests.Session, base_url: str, payload: dict[str, Any]) -> bool:
    failures = 0
    while not STOP.is_set():
        try:
            response = session.post(base_url + "/agent/result", json=payload, timeout=15)
            if response.status_code == 404:
                return False
            if response.status_code == 409 or response.ok:
                return True
            response.raise_for_status()
        except requests.RequestException:
            failures += 1
            STOP.wait(backoff_seconds(failures))
    return False


def run_agent() -> None:
    global SESSION
    base_url = os.environ.get("BRIDGE_URL", DEFAULT_BRIDGE_URL).rstrip("/")
    session = requests.Session()
    SESSION = session
    agent_id = None
    failures = 0
    recover = False
    while not STOP.is_set():
        try:
            if agent_id is None:
                response = session.post(
                    base_url + "/agent/hello",
                    json={"name": socket.gethostname()},
                    timeout=15,
                )
                response.raise_for_status()
                agent_id = response.json()["agent_id"]
                logging.info("registered agent %s", agent_id)
            response = session.post(
                base_url + "/agent/task",
                json={"agent_id": agent_id, "wait_seconds": 30, "recover": recover},
                timeout=35,
            )
            if response.status_code == 204:
                recover = False
                failures = 0
                continue
            if response.status_code == 404:
                recover = False
                agent_id = None
                continue
            if response.status_code == 409:
                STOP.wait(1)
                continue
            response.raise_for_status()
            payload = execute_task(response.json())
            recover = False
            payload["agent_id"] = agent_id
            if not deliver_result(session, base_url, payload) and not STOP.is_set():
                agent_id = None
            failures = 0
        except (requests.RequestException, ValueError, KeyError) as exc:
            recover = True
            failures += 1
            logging.warning("request failed: %s", str(exc)[:200])
            STOP.wait(backoff_seconds(failures))
    session.close()


def handle_signal(signum: int, frame: Any) -> None:
    STOP.set()
    with ACTIVE_LOCK:
        process = ACTIVE_PROCESS
    if process is not None:
        kill_active_process(process)
    if SESSION is not None:
        SESSION.close()


if __name__ == "__main__":
    logging.basicConfig(level=logging.INFO, format="%(asctime)s %(levelname)s %(message)s")
    signal.signal(signal.SIGTERM, handle_signal)
    signal.signal(signal.SIGINT, handle_signal)
    worker = threading.Thread(target=run_agent, daemon=True)
    worker.start()
    while not STOP.wait(0.5):
        pass
    worker.join(timeout=1)
