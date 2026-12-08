"""KCI 反向 agent：在沙箱内长轮询桥接任务并回传执行结果。"""

from __future__ import annotations

import base64
import binascii
import json
import logging
import os
import secrets
import signal
import socket
import stat
import subprocess
import sys
import threading
from pathlib import Path
from typing import Any

import requests


HOME = Path(os.environ.get("HOME", "/home/dev"))
AGENT_TOKEN = os.environ.get("AGENT_TOKEN", "")
AGENT_VERSION = os.environ.get("AGENT_VERSION", "dev")
MAX_OUTPUT_BYTES = 64 * 1024 * 1024
STOP = threading.Event()
ACTIVE_PROCESS = None
ACTIVE_LOCK = threading.Lock()
SESSION = None
# 任务身份前缀：agent 以 root 运行，setpriv 由 0→1000 时内核清空
# permitted/effective/ambient 三组 cap，任务无法再 setuid 回 agent 身份。
TASK_IDENTITY_PREFIX = (
    "setpriv",
    "--reuid=1000",
    "--regid=1000",
    "--clear-groups",
    "--no-new-privs",
    "--",
)
WORKER_STATUS = 0


class FatalAuthError(Exception):
    pass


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
            returncode, raw_stdout, raw_stderr, timed_out = run_process(
                task_command(argv), budget, home, task_environment(env)
            )
            stdout, stderr, truncated = cap_output(raw_stdout, raw_stderr, output_cap)
            if STOP.is_set():
                return result(task, 143, stdout, stderr, truncated, "terminated")
            if timed_out:
                return result(task, 124, stdout, stderr, truncated, "timeout")
            return result(task, returncode, stdout, stderr, truncated)
        if kind in ("read", "write"):
            return run_file_task(task, home)
        raise ValueError("unsupported task kind")
    except Exception as exc:
        return result(task, 1, error=f"{type(exc).__name__}: {exc}"[:400])


def kill_active_process(process: subprocess.Popen) -> None:
    try:
        os.killpg(process.pid, signal.SIGKILL)
    except ProcessLookupError:
        pass


def run_process(
    argv: list[str],
    budget: int,
    home: Path,
    env: dict[str, str] | None,
    stdin_data: bytes | None = None,
):
    global ACTIVE_PROCESS
    # 进程组句柄同时供超时与 SIGTERM 回收。
    process = subprocess.Popen(
        argv,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        cwd=home,
        env=env,
        stdin=subprocess.PIPE if stdin_data is not None else None,
        start_new_session=True,
    )
    with ACTIVE_LOCK:
        ACTIVE_PROCESS = process
    timed_out = False
    try:
        try:
            stdout, stderr = process.communicate(input=stdin_data, timeout=budget)
        except subprocess.TimeoutExpired:
            timed_out = True
            kill_active_process(process)
            stdout, stderr = process.communicate()
        return process.returncode, stdout, stderr, timed_out
    finally:
        with ACTIVE_LOCK:
            ACTIVE_PROCESS = None


def task_command(argv: list[str]) -> list[str]:
    # 非 root 无法降权到任务身份，等于把 agent 令牌暴露给任务；
    # 启动阶段已拒绝该情形（见 ensure_privileged），这里只保留 root 路径。
    return [*TASK_IDENTITY_PREFIX, *argv]


def ensure_privileged() -> None:
    """agent 必须以 root 启动，才能用 setpriv 把任务降到 1000 并清空 cap。"""
    if os.geteuid() == 0:
        return
    if os.environ.get("AGENT_ALLOW_NONROOT") == "1":
        logging.warning("agent runs unprivileged: tasks keep agent identity (debug only)")
        return
    logging.error("agent requires root to drop task privileges; set AGENT_ALLOW_NONROOT=1 only for local tests")
    raise SystemExit(2)


def task_environment(env: dict[str, str] | None) -> dict[str, str]:
    sanitized = dict(os.environ) if env is None else dict(env)
    sanitized.pop("AGENT_TOKEN", None)
    sanitized.pop("BRIDGE_TOKEN", None)
    return sanitized


def execute_file_operation(task: dict[str, Any], home: Path) -> dict[str, Any]:
    try:
        output_cap = positive_int(task.get("output_cap_bytes", 256 * 1024), MAX_OUTPUT_BYTES)
        if task.get("kind") == "read":
            data, truncated = read_home_file(task.get("path"), output_cap, home)
            return result(task, stdout=data, truncated=truncated)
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
    except Exception as exc:
        return result(task, 1, error=f"{type(exc).__name__}: {exc}"[:400])


def run_file_task(task: dict[str, Any], home: Path) -> dict[str, Any]:
    # 任务负载走 stdin：单参数上限 128KiB，base64 后的写入内容极易越界。
    worker = [
        sys.executable,
        str(Path(__file__).resolve()),
        "--file-worker",
        str(home),
    ]
    payload = json.dumps(task, separators=(",", ":")).encode()
    returncode, stdout, stderr, timed_out = run_process(
        task_command(worker), 60, home, task_environment(None), stdin_data=payload
    )
    if timed_out:
        return result(task, 124, error="timeout")
    if returncode != 0:
        return result(task, returncode, stderr=stderr, error=stderr.decode(errors="replace")[:400])
    try:
        payload = json.loads(stdout)
    except (json.JSONDecodeError, UnicodeDecodeError) as exc:
        return result(task, 1, error=f"invalid file worker response: {exc}")
    if not isinstance(payload, dict):
        return result(task, 1, error="invalid file worker response")
    return payload


def file_worker_main() -> None:
    task = json.loads(sys.stdin.buffer.read().decode())
    payload = execute_file_operation(task, Path(sys.argv[2]))
    sys.stdout.write(json.dumps(payload, separators=(",", ":")))


def backoff_seconds(failures: int) -> int:
    return min(30, 1 << min(max(failures - 1, 0), 5))


def deliver_result(session: requests.Session, base_url: str, payload: dict[str, Any]) -> bool:
    failures = 0
    while not STOP.is_set():
        try:
            response = session.post(
                base_url + "/agent/result",
                json=payload,
                headers=auth_headers(),
                timeout=15,
            )
            reject_unauthorized(response)
            if response.status_code == 404:
                return False
            if response.status_code in (400, 413):
                return True
            if response.status_code == 409 or response.ok:
                return True
            response.raise_for_status()
        except requests.RequestException:
            failures += 1
            STOP.wait(backoff_seconds(failures))
    return False


def run_agent() -> None:
    global SESSION
    base_url = os.environ.get("BRIDGE_URL", "").rstrip("/")
    if not base_url:
        raise RuntimeError("BRIDGE_URL required")
    if not AGENT_TOKEN:
        raise RuntimeError("AGENT_TOKEN required")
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
                    json={
                        "name": socket.gethostname(),
                        "home": str(HOME),
                        "version": AGENT_VERSION,
                        "euid": os.geteuid(),
                    },
                    headers=auth_headers(),
                    timeout=15,
                )
                reject_unauthorized(response)
                response.raise_for_status()
                agent_id = response.json()["agent_id"]
                logging.info("registered agent %s", agent_id)
            response = session.post(
                base_url + "/agent/task",
                json={"agent_id": agent_id, "wait_seconds": 30, "recover": recover},
                    headers=auth_headers(),
                timeout=35,
            )
            reject_unauthorized(response)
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


def reject_unauthorized(response: requests.Response) -> None:
    # 401 凭据错误、403 被桥拒收（例如非 root agent）都不可重试。
    if response.status_code in (401, 403):
        raise FatalAuthError("agent authentication failed")


def agent_worker() -> None:
    global WORKER_STATUS
    try:
        run_agent()
    except FatalAuthError as exc:
        logging.error("%s", exc)
        WORKER_STATUS = 1
        STOP.set()
    except Exception as exc:  # noqa: BLE001 - 线程内异常必须让进程以非 0 退出
        logging.exception("agent worker failed: %s", exc)
        WORKER_STATUS = 1
        STOP.set()


def handle_signal(signum: int, frame: Any) -> None:
    STOP.set()
    with ACTIVE_LOCK:
        process = ACTIVE_PROCESS
    if process is not None:
        kill_active_process(process)
    if SESSION is not None:
        SESSION.close()


def auth_headers() -> dict[str, str]:
    return {"Authorization": f"Bearer {AGENT_TOKEN}"}


if __name__ == "__main__":
    if len(sys.argv) == 3 and sys.argv[1] == "--file-worker":
        file_worker_main()
    else:
        logging.basicConfig(level=logging.INFO, format="%(asctime)s %(levelname)s %(message)s")
        ensure_privileged()
        signal.signal(signal.SIGTERM, handle_signal)
        signal.signal(signal.SIGINT, handle_signal)
        worker = threading.Thread(target=agent_worker, daemon=True)
        worker.start()
        while not STOP.wait(0.5):
            pass
        worker.join(timeout=1)
        sys.exit(WORKER_STATUS)
