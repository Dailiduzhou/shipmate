"""KCI 桥：把宿主侧 buildexecd 的 REST 调用转成 e2b SDK 对 KCI 沙箱的操作。

存在原因：KCI 的 envd 执行面只在平台内网可达，宿主无法直连；
本桥部署在 AgentEngine 运行时内（云内），对外用 Bearer 令牌鉴权。
"""

from __future__ import annotations

import base64
import hmac
import logging
import io
import json
import os
import socket
import tarfile
import tempfile
import threading
import time
import uuid
from collections import deque
from pathlib import PurePosixPath
from typing import Any

import requests

from e2b import Sandbox
from e2b.exceptions import FileNotFoundException, TimeoutException
from flask import Flask, Response, jsonify, request
from werkzeug.wsgi import FileWrapper

app = Flask(__name__)
logging.basicConfig(
    level=os.environ.get("LOG_LEVEL", "INFO"),
    format="%(asctime)s %(levelname)s %(message)s",
)
app.config["MAX_CONTENT_LENGTH"] = 64 * 1024 * 1024
BRIDGE_TOKEN = os.environ["BRIDGE_TOKEN"]
AGENT_TOKEN = os.environ.get("AGENT_TOKEN", "")
TEMPLATE = os.environ["KCI_TEMPLATE_ID"]
API_KEY = os.environ["KCI_API_KEY"]
API_URL = os.environ.get("KCI_API_URL", "https://mgr.cn-beijing-6.sandbox.ksyun.com")
SANDBOX_HOME = PurePosixPath(os.environ.get("SANDBOX_HOME", "/home/user"))
if not SANDBOX_HOME.is_absolute() or str(SANDBOX_HOME) == "/":
    raise RuntimeError("SANDBOX_HOME must be an absolute non-root path")
MAX_EXPORT_FILE_BYTES = 64 * 1024 * 1024
MAX_REVERSE_FILE_BYTES = 40 * 1024 * 1024
MAX_EXPORT_TOTAL_BYTES = 1024 * 1024 * 1024
MAX_EXPORT_FILES = 200_000
EXEC_MODE = os.environ.get("EXEC_MODE", "reverse")
if EXEC_MODE not in ("envd", "reverse"):
    raise RuntimeError("EXEC_MODE must be envd or reverse")
if EXEC_MODE == "reverse" and not AGENT_TOKEN:
    raise RuntimeError("AGENT_TOKEN required in reverse mode")
AGENT_BIND_TIMEOUT_SECONDS = int(os.environ.get("AGENT_BIND_TIMEOUT_SECONDS", "30"))
AGENT_STALE_SECONDS = int(os.environ.get("AGENT_STALE_SECONDS", "75"))
AGENT_PING_TIMEOUT_SECONDS = int(os.environ.get("AGENT_PING_TIMEOUT_SECONDS", "2"))
AGENT_TASK_GRACE_SECONDS = int(os.environ.get("AGENT_TASK_GRACE_SECONDS", "5"))

_sandboxes: dict[str, Sandbox] = {}
_active_sessions: set[str] = set()
_session_guard = threading.Lock()
_agents: dict[str, dict[str, Any]] = {}
_idle_agents = deque()
_reverse_bindings: dict[str, str] = {}
_sandbox_homes: dict[str, PurePosixPath] = {}
_create_lock = threading.Lock()
_agent_condition = threading.Condition(threading.RLock())


def _auth(expected_token: str | None = None, allow_trust_any: bool = False) -> bool:
    """按调用面校验 Bearer 令牌。"""
    if allow_trust_any and os.environ.get("TRUST_ANY") == "1":
        return True
    expected = BRIDGE_TOKEN if expected_token is None else expected_token
    got = request.headers.get("Authorization", "")
    return bool(expected) and hmac.compare_digest(got, f"Bearer {expected}")


def _sbx(sid: str) -> Sandbox:
    box = _sandboxes.get(sid)
    if box is None:
        raise KeyError(sid)
    return box


def _json_body() -> dict[str, Any]:
    body = request.get_json(silent=True)
    if not isinstance(body, dict):
        raise ValueError("invalid json object")
    return body


def _bounded_int(body: dict[str, Any], key: str, default: int, maximum: int) -> int:
    value = body.get(key, default)
    if type(value) is not int or not 1 <= value <= maximum:
        raise ValueError(f"invalid {key}")
    return value


def _relative_path(raw: str) -> str:
    if not raw or "\0" in raw or "\\" in raw:
        raise ValueError("invalid file path")
    rel = PurePosixPath(raw)
    if rel.is_absolute() or str(rel) == "." or ".." in rel.parts:
        raise ValueError("invalid file path")
    return str(rel)


def _bytes(value: Any) -> bytes:
    if value is None:
        return b""
    if isinstance(value, bytes):
        return value
    if isinstance(value, bytearray):
        return bytes(value)
    return str(value).encode()


def _upstream_error(operation: str) -> tuple[Any, int]:
    return jsonify(error=f"{operation} failed"), 502


class ExportLimitError(Exception):
    pass


_SAFE_FILE_SCRIPT = r'''
import base64
import os
import secrets
import stat
import sys

root, rel, op, limit = sys.argv[1], sys.argv[2], sys.argv[3], int(sys.argv[4])


def open_dirs(fd, parts, create):
    for part in parts:
        try:
            next_fd = os.open(part, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=fd)
        except FileNotFoundError:
            if not create:
                raise
            os.mkdir(part, 0o755, dir_fd=fd)
            next_fd = os.open(part, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=fd)
        os.close(fd)
        fd = next_fd
    return fd


root_fd = os.open("/", os.O_RDONLY | os.O_DIRECTORY)
directory = open_dirs(root_fd, [part for part in root.split("/") if part], False)
parts = rel.split("/")
directory = open_dirs(directory, parts[:-1], op == "write")
try:
    if op == "read":
        try:
            file_fd = os.open(parts[-1], os.O_RDONLY | os.O_NOFOLLOW, dir_fd=directory)
        except FileNotFoundError:
            sys.exit(10)
        with os.fdopen(file_fd, "rb") as source:
            if not stat.S_ISREG(os.fstat(source.fileno()).st_mode):
                sys.exit(10)
            data = source.read(limit + 1)
        if len(data) > limit:
            sys.exit(20)
        sys.stdout.buffer.write(base64.b64encode(data))
    else:
        data = sys.stdin.buffer.read(limit + 1)
        if len(data) > limit:
            sys.exit(20)
        temporary = ".kci-write-" + secrets.token_hex(8)
        try:
            file_fd = os.open(
                temporary,
                os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW,
                0o644,
                dir_fd=directory,
            )
            with os.fdopen(file_fd, "wb") as target:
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
'''


def _file_command(rel: str, op: str) -> str:
    return " ".join(
        (
            "python3 -c",
            _shquote(_SAFE_FILE_SCRIPT),
            _shquote(str(SANDBOX_HOME)),
            _shquote(rel),
            _shquote(op),
            str(MAX_EXPORT_FILE_BYTES),
        )
    )


def _safe_read(box: Sandbox, raw: str) -> bytes:
    rel = _relative_path(raw)
    result = box.commands.run(
        _file_command(rel, "read"),
        timeout=60,
        cwd=str(SANDBOX_HOME),
        shell=["/bin/sh", "-c"],
    )
    if result.exit_code == 10:
        raise FileNotFoundError(rel)
    if result.exit_code == 20:
        raise ExportLimitError("file too large")
    if result.exit_code != 0:
        raise RuntimeError("safe read failed")
    return base64.b64decode(result.stdout or "", validate=True)


def _safe_write(box: Sandbox, raw: str, data: bytes) -> None:
    rel = _relative_path(raw)
    handle = box.commands.run(
        _file_command(rel, "write"),
        background=True,
        stdin=True,
        timeout=60,
        cwd=str(SANDBOX_HOME),
        shell=["/bin/sh", "-c"],
    )
    try:
        handle.send_stdin(data)
        handle.close_stdin()
        result = handle.wait()
    except Exception:
        handle.kill()
        raise
    if result.exit_code != 0:
        raise RuntimeError("safe write failed")


class ReverseTimeout(Exception):
    pass


class ReverseConflict(Exception):
    pass


class ReverseUnavailable(Exception):
    pass


class ReverseAgentError(Exception):
    pass


def _error_summary(value: Any) -> str:
    text = " ".join(str(value).split())
    for secret in (BRIDGE_TOKEN, AGENT_TOKEN, API_KEY):
        if secret:
            text = text.replace(secret, "[REDACTED]")
    return text[:400]


def _discard_agent_locked(agent_id: str) -> None:
    global _idle_agents
    state = _agents.pop(agent_id, None)
    if state is not None:
        sandbox_id = state["sandbox_id"]
        if sandbox_id and _reverse_bindings.get(sandbox_id) == agent_id:
            _reverse_bindings.pop(sandbox_id, None)
            _sandbox_homes.pop(sandbox_id, None)
    _idle_agents = deque(item for item in _idle_agents if item != agent_id)


def _cleanup_new_agents_locked(started: float) -> None:
    for agent_id, state in list(_agents.items()):
        if state["created_at"] >= started and state["sandbox_id"] is None:
            _discard_agent_locked(agent_id)


def _cleanup_new_agents(started: float) -> None:
    if started <= 0:
        return
    with _agent_condition:
        _cleanup_new_agents_locked(started)


def _purge_agents_locked() -> None:
    now = time.monotonic()
    for agent_id, state in list(_agents.items()):
        current = state["current"]
        deadline = current["expires_at"] if current else state["last_seen"] + AGENT_STALE_SECONDS
        if now <= deadline:
            continue
        _discard_agent_locked(agent_id)


def _agent_reaper() -> None:
    while True:
        with _agent_condition:
            _purge_agents_locked()
            _agent_condition.notify_all()
            _agent_condition.wait(0.5)


_reaper_thread = threading.Thread(target=_agent_reaper, daemon=True)
_reaper_thread.start()


def _bind_agent(sandbox_id: str, started: float) -> str | None:
    deadline = time.monotonic() + AGENT_BIND_TIMEOUT_SECONDS
    with _agent_condition:
        while True:
            _purge_agents_locked()
            while _idle_agents:
                agent_id = _idle_agents.popleft()
                state = _agents.get(agent_id)
                if state is None or state["sandbox_id"] is not None or state["created_at"] < started:
                    continue
                state["sandbox_id"] = sandbox_id
                _reverse_bindings[sandbox_id] = agent_id
                _sandbox_homes[sandbox_id] = state["home"]
                try:
                    result = _reverse_task(
                        sandbox_id,
                        "ping",
                        {
                            "budget_seconds": AGENT_PING_TIMEOUT_SECONDS,
                            "output_cap_bytes": 16,
                        },
                        AGENT_PING_TIMEOUT_SECONDS,
                    )
                    _reverse_error(result)
                    if result["exit_code"] != 0 or base64.b64decode(result["stdout_b64"]) != b"ok":
                        raise RuntimeError("reverse ping failed")
                except Exception as exc:
                    app.logger.warning("discard reverse agent %s: %s", agent_id, _error_summary(exc))
                    _discard_agent_locked(agent_id)
                    continue
                app.logger.info("reverse bind sandbox=%s agent=%s; create serialized", sandbox_id, agent_id)
                return agent_id
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                _cleanup_new_agents_locked(started)
                return None
            _agent_condition.wait(remaining)


def _home_for(sandbox_id: str) -> PurePosixPath:
    if EXEC_MODE == "envd":
        return SANDBOX_HOME
    home = _sandbox_homes.get(sandbox_id)
    if home is None:
        raise ReverseUnavailable("reverse agent offline")
    return home


def _reverse_task(sandbox_id: str, kind: str, payload: dict[str, Any], timeout: int) -> dict[str, Any]:
    with _agent_condition:
        _purge_agents_locked()
        agent_id = _reverse_bindings.get(sandbox_id)
        state = _agents.get(agent_id)
        if state is None:
            raise ReverseUnavailable("reverse agent offline")
        if state["current"] is not None or state["tasks"]:
            raise ReverseConflict("sandbox has an in-flight reverse task")
        task = {
            "task_id": uuid.uuid4().hex,
            "kind": kind,
            **payload,
            "result": None,
            "expires_at": time.monotonic() + timeout + 5,
        }
        state["tasks"].append(task)
        _agent_condition.notify_all()
        deadline = time.monotonic() + timeout
        while task["result"] is None:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                if state["current"] is not None and state["current"]["task_id"] == task["task_id"]:
                    state["current"] = None
                state["tasks"] = deque(
                    item for item in state["tasks"] if item["task_id"] != task["task_id"]
                )
                _agent_condition.notify_all()
                raise ReverseTimeout("reverse task timeout")
            _agent_condition.wait(remaining)
        return task["result"]


def _task_wire(task: dict[str, Any]) -> dict[str, Any]:
    return {key: value for key, value in task.items() if key not in ("result", "expires_at")}


def _result_body(body: dict[str, Any]) -> dict[str, Any]:
    task_id = body.get("task_id")
    exit_code = body.get("exit_code")
    stdout_b64 = body.get("stdout_b64", "")
    stderr_b64 = body.get("stderr_b64", "")
    truncated = body.get("truncated", False)
    error = body.get("error", "")
    if not isinstance(task_id, str) or not task_id or type(exit_code) is not int:
        raise ValueError("invalid agent result")
    if not isinstance(stdout_b64, str) or not isinstance(stderr_b64, str):
        raise ValueError("invalid agent result")
    if not isinstance(truncated, bool) or not isinstance(error, str):
        raise ValueError("invalid agent result")
    try:
        base64.b64decode(stdout_b64, validate=True)
        base64.b64decode(stderr_b64, validate=True)
    except ValueError as exc:
        raise ValueError("invalid agent result") from exc
    return {
        "task_id": task_id,
        "exit_code": exit_code,
        "stdout_b64": stdout_b64,
        "stderr_b64": stderr_b64,
        "truncated": truncated,
        "error": error,
    }


@app.post("/agent/hello")
def agent_hello() -> Any:
    if not _auth(AGENT_TOKEN):
        return jsonify(error="unauthorized"), 401
    try:
        body = _json_body()
    except ValueError as exc:
        return jsonify(error=str(exc)), 400
    name = _bounded_label(body.get("name"), 64)
    if not name:
        return jsonify(error="invalid name"), 400
    home_value = body.get("home")
    if not isinstance(home_value, str):
        return jsonify(error="invalid home"), 400
    agent_version = _bounded_label(body.get("version", "unknown"), 32)
    agent_euid = body.get("euid")
    if not isinstance(agent_euid, int) or agent_euid != 0:
        # 非 root 的 agent 无法把任务降权，令牌会暴露给任务进程，直接拒收。
        app.logger.warning("agent hello rejected euid=%r name=%s", agent_euid, _bounded_label(name, 64))
        return jsonify(error="agent must run as root"), 403
    home = PurePosixPath(home_value)
    if not home.is_absolute() or str(home) == "/":
        return jsonify(error="invalid home"), 400
    agent_id = uuid.uuid4().hex
    with _agent_condition:
        _agents[agent_id] = {
            "name": name,
            "version": agent_version,
            "home": home,
            "created_at": time.monotonic(),
            "last_seen": time.monotonic(),
            "sandbox_id": None,
            "tasks": deque(),
            "current": None,
            "polling": False,
        }
        _idle_agents.append(agent_id)
        _agent_condition.notify_all()
    app.logger.info("agent hello name=%s version=%s id=%s", name, agent_version, agent_id[:8])
    return jsonify(agent_id=agent_id)


def _bounded_label(value: Any, limit: int) -> str:
    """把外部标签截断并剔除控制字符，避免日志注入与超长字段。"""
    if not isinstance(value, str):
        return ""
    cleaned = "".join(ch for ch in value if ch.isprintable() and ch not in "\r\n")
    return cleaned[:limit]


def _refresh_task_expiry(task: dict[str, Any]) -> None:
    budget = task.get("budget_seconds", 60)
    task["expires_at"] = time.monotonic() + budget + AGENT_TASK_GRACE_SECONDS


@app.post("/agent/task")
def agent_task() -> Any:
    if not _auth(AGENT_TOKEN):
        return jsonify(error="unauthorized"), 401
    try:
        body = _json_body()
        wait_seconds = _bounded_int(body, "wait_seconds", 30, 30)
    except ValueError as exc:
        return jsonify(error=str(exc)), 400
    agent_id = body.get("agent_id")
    if not isinstance(agent_id, str) or not agent_id:
        return jsonify(error="invalid agent_id"), 400
    recover = body.get("recover", False)
    if not isinstance(recover, bool):
        return jsonify(error="invalid recover"), 400
    with _agent_condition:
        _purge_agents_locked()
        state = _agents.get(agent_id)
        if state is None:
            return jsonify(error="agent not found"), 404
        if state["current"] is not None:
            if recover:
                _refresh_task_expiry(state["current"])
                state["last_seen"] = time.monotonic()
                return jsonify(_task_wire(state["current"]))
            return jsonify(error="agent poll conflict"), 409
        if state["polling"]:
            return jsonify(error="agent poll conflict"), 409
        state["last_seen"] = time.monotonic()
        if not state["tasks"]:
            state["polling"] = True
            deadline = state["last_seen"] + wait_seconds
            try:
                while not state["tasks"]:
                    remaining = deadline - time.monotonic()
                    if remaining <= 0:
                        state["last_seen"] = time.monotonic()
                        return "", 204
                    _agent_condition.wait(remaining)
            finally:
                state["polling"] = False
        task = state["tasks"].popleft()
        state["current"] = task
        _refresh_task_expiry(task)
        state["last_seen"] = time.monotonic()
        return jsonify(_task_wire(task))


@app.post("/agent/result")
def agent_result() -> Any:
    if not _auth(AGENT_TOKEN):
        return jsonify(error="unauthorized"), 401
    try:
        body = _json_body()
        result = _result_body(body)
    except ValueError as exc:
        return jsonify(error=str(exc)), 400
    agent_id = body.get("agent_id")
    if not isinstance(agent_id, str) or not agent_id:
        return jsonify(error="invalid agent_id"), 400
    with _agent_condition:
        state = _agents.get(agent_id)
        if state is None:
            return jsonify(error="agent not found"), 404
        current = state["current"]
        if current is None or current["task_id"] != result["task_id"]:
            return jsonify(error="task result conflict"), 409
        current["result"] = result
        state["current"] = None
        state["last_seen"] = time.monotonic()
        _agent_condition.notify_all()
        return jsonify(ok=True)


def _reverse_error(result: dict[str, Any]) -> None:
    error = result.get("error", "")
    if not error:
        return
    if error.startswith("FileNotFoundError"):
        raise FileNotFoundError(_error_summary(error))
    raise ReverseAgentError(_error_summary(error))


def _reverse_read_data(sandbox_id: str, path: str) -> bytes:
    path = _relative_path(path)
    result = _reverse_task(
        sandbox_id,
        "read",
        {"path": path, "output_cap_bytes": MAX_REVERSE_FILE_BYTES},
        60,
    )
    _reverse_error(result)
    if result["truncated"]:
        raise ExportLimitError("file too large")
    return base64.b64decode(result["stdout_b64"], validate=True)


@app.post("/v1/sandboxes")
def create() -> Any:
    if not _auth():
        return jsonify(error="unauthorized"), 401
    try:
        body = _json_body()
    except ValueError as exc:
        return jsonify(error=str(exc)), 400
    return _create(body)


def _create(body: dict[str, Any]) -> Any:
    try:
        ttl = _bounded_int(body, "ttl_seconds", 3600, 86400)
    except ValueError as exc:
        return jsonify(error=str(exc)), 400
    if body.get("template") != TEMPLATE or body.get("network_mode") != "denied":
        return jsonify(error="template or network_mode rejected"), 400
    if EXEC_MODE == "reverse":
        with _create_lock:
            return _create_box(body, ttl, time.monotonic())
    return _create_box(body, ttl, 0)


def _create_box(body: dict[str, Any], ttl: int, started: float) -> Any:
    try:
        box = Sandbox.create(
            TEMPLATE,
            api_key=API_KEY,
            api_url=API_URL,
            timeout=ttl,
            allow_internet_access=EXEC_MODE == "reverse",
        )
    except TimeoutException:
        _cleanup_new_agents(started)
        return jsonify(error="timeout"), 504
    except Exception:  # noqa: BLE001 - SDK 异常转换为固定上游错误
        _cleanup_new_agents(started)
        return _upstream_error("create sandbox")
    if EXEC_MODE == "reverse":
        app.logger.info(
            "waiting up to %ds for first idle reverse agent; one agent per sandbox, hello FIFO",
            AGENT_BIND_TIMEOUT_SECONDS,
        )
        if _bind_agent(box.sandbox_id, started) is None:
            app.logger.warning("reverse agent bind timeout; one agent per sandbox, hello FIFO")
            try:
                box.kill()
            finally:
                _reverse_bindings.pop(box.sandbox_id, None)
                _sandbox_homes.pop(box.sandbox_id, None)
            return jsonify(error="reverse agent bind timeout"), 504
    _sandboxes[box.sandbox_id] = box
    return jsonify(id=box.sandbox_id)


@app.post("/v1/sandboxes/<sid>/exec")
def exec_cmd(sid: str) -> Any:
    if not _auth():
        return jsonify(error="unauthorized"), 401
    try:
        body = _json_body()
    except ValueError as exc:
        return jsonify(error=str(exc)), 400
    return _exec(sid, body)


def _exec(sid: str, body: dict[str, Any]) -> Any:
    try:
        box = _sbx(sid)
    except KeyError:
        return jsonify(error="not found"), 404
    try:
        argv = body.get("argv")
        if (
            not isinstance(argv, list)
            or not argv
            or any(not isinstance(arg, str) or not arg or "\0" in arg for arg in argv)
        ):
            raise ValueError("invalid argv")
        budget = _bounded_int(body, "budget_seconds", 60, 900)
        output_cap = _bounded_int(body, "output_cap_bytes", 256 * 1024, 8 * 1024 * 1024)
        env = body.get("env")
        if env is not None and (
            not isinstance(env, dict)
            or any(not isinstance(key, str) or not isinstance(value, str) for key, value in env.items())
        ):
            raise ValueError("invalid env")
    except ValueError as exc:
        return jsonify(error=str(exc)), 400
    started = time.monotonic()
    if EXEC_MODE == "reverse":
        try:
            result = _reverse_task(
                sid,
                "exec",
                {
                    "argv": argv,
                    "budget_seconds": budget,
                    "output_cap_bytes": output_cap,
                    "env": env,
                },
                budget + AGENT_TASK_GRACE_SECONDS,
            )
        except ReverseTimeout:
            return jsonify(error="reverse task timeout"), 504
        except ReverseConflict as exc:
            return jsonify(error=str(exc)), 409
        except ReverseUnavailable as exc:
            return jsonify(error=str(exc)), 503
        if result["error"] not in ("", "timeout"):
            return jsonify(error=_error_summary(result["error"])), 502
        return jsonify(
            exit_code=result["exit_code"],
            signal="KILL" if result["error"] == "timeout" else "",
            stdout_b64=result["stdout_b64"],
            stderr_b64=result["stderr_b64"],
            truncated=result["truncated"],
            timed_out=result["error"] == "timeout",
            duration_ms=int((time.monotonic() - started) * 1000),
        )
    try:
        res = box.commands.run(
            " ".join(_shquote(arg) for arg in argv),
            envs=env,
            timeout=budget,
            cwd=str(SANDBOX_HOME),
            shell=["/bin/sh", "-c"],
        )
    except TimeoutException:
        return jsonify(
            exit_code=124,
            signal="KILL",
            stdout_b64="",
            stderr_b64="",
            truncated=False,
            timed_out=True,
            duration_ms=int((time.monotonic() - started) * 1000),
        )
    except Exception:  # noqa: BLE001 - SDK 异常转换为固定上游错误
        return _upstream_error("exec")
    out = _bytes(res.stdout)
    err = _bytes(res.stderr)
    truncated = len(out) + len(err) > output_cap
    out = out[:output_cap]
    err = err[: output_cap - len(out)]
    return jsonify(
        exit_code=res.exit_code,
        signal=getattr(res, "signal", "") or "",
        stdout_b64=base64.b64encode(out).decode(),
        stderr_b64=base64.b64encode(err).decode(),
        truncated=truncated,
        timed_out=False,
        duration_ms=int((time.monotonic() - started) * 1000),
    )


@app.get("/v1/sandboxes/<sid>/file")
def read_file(sid: str) -> Any:
    if not _auth():
        return jsonify(error="unauthorized"), 401
    return _read_file(sid, request.args.get("path", ""))


def _read_file(sid: str, path: str) -> Any:
    try:
        box = _sbx(sid)
    except KeyError:
        return jsonify(error="not found"), 404
    try:
        data = _reverse_read_data(sid, path) if EXEC_MODE == "reverse" else _safe_read(box, path)
    except ValueError as exc:
        return jsonify(error=str(exc)), 400
    except (FileNotFoundException, FileNotFoundError):
        return jsonify(error="not found"), 404
    except ExportLimitError as exc:
        return jsonify(error=str(exc)), 413
    except TimeoutException:
        return jsonify(error="timeout"), 504
    except ReverseTimeout:
        return jsonify(error="reverse task timeout"), 504
    except ReverseConflict as exc:
        return jsonify(error=str(exc)), 409
    except ReverseUnavailable as exc:
        return jsonify(error=str(exc)), 503
    except ReverseAgentError as exc:
        return jsonify(error=str(exc)), 502
    except Exception:  # noqa: BLE001 - SDK 异常转换为固定上游错误
        return _upstream_error("read file")
    return Response(_bytes(data), mimetype="application/octet-stream")


@app.put("/v1/sandboxes/<sid>/file")
def write_file(sid: str) -> Any:
    if not _auth():
        return jsonify(error="unauthorized"), 401
    return _write_file(sid, request.args.get("path", ""), request.get_data(cache=False))


def _write_file(sid: str, path: str, data: bytes) -> Any:
    try:
        box = _sbx(sid)
    except KeyError:
        return jsonify(error="not found"), 404
    try:
        if EXEC_MODE == "reverse":
            _relative_path(path)
            result = _reverse_task(
                sid,
                "write",
                {
                    "path": path,
                    "data_b64": base64.b64encode(data).decode(),
                    "output_cap_bytes": MAX_EXPORT_FILE_BYTES,
                },
                60,
            )
            _reverse_error(result)
        else:
            _safe_write(box, path, data)
    except ValueError as exc:
        return jsonify(error=str(exc)), 400
    except TimeoutException:
        return jsonify(error="timeout"), 504
    except ReverseTimeout:
        return jsonify(error="reverse task timeout"), 504
    except ReverseConflict as exc:
        return jsonify(error=str(exc)), 409
    except ReverseUnavailable as exc:
        return jsonify(error=str(exc)), 503
    except ReverseAgentError as exc:
        return jsonify(error=str(exc)), 502
    except Exception:  # noqa: BLE001 - SDK 异常转换为固定上游错误
        return _upstream_error("write file")
    return jsonify(ok=True)


@app.post("/v1/sandboxes/<sid>/export")
def export(sid: str) -> Any:
    """打包沙箱工作目录为 tar 流（供宿主算 snapshot_id 与做构建上下文）。"""
    if not _auth():
        return jsonify(error="unauthorized"), 401
    return _export(sid)


def _export(sid: str) -> Any:
    try:
        box = _sbx(sid)
    except KeyError:
        return jsonify(error="not found"), 404
    reverse = EXEC_MODE == "reverse"
    buf = tempfile.TemporaryFile()
    try:
        if reverse:
            listing = _reverse_task(
                sid,
                "exec",
                {
                    "argv": ["find", str(_home_for(sid)), "-type", "f", "-printf", "%P\\0"],
                    "budget_seconds": 60,
                    "output_cap_bytes": 8 * 1024 * 1024,
                    "env": None,
                },
                60,
            )
            _reverse_error(listing)
            if listing["exit_code"] != 0:
                raise RuntimeError("list export files failed")
            if listing["truncated"]:
                raise ExportLimitError("export listing too large")
            listing_text = base64.b64decode(listing["stdout_b64"], validate=True).decode()
        else:
            listing = box.commands.run(
                f"find {_shquote(str(SANDBOX_HOME))} -type f -printf '%P\\0'",
                timeout=60,
                cwd=str(SANDBOX_HOME),
                shell=["/bin/sh", "-c"],
            )
            if listing.exit_code != 0:
                return _upstream_error("list export files")
            listing_text = listing.stdout or ""
        file_count = 0
        total_bytes = 0
        with tarfile.open(fileobj=buf, mode="w") as tar:
            for rel in listing_text.split("\0"):
                if not rel or rel == ".sbx-probe":
                    continue
                file_count += 1
                if file_count > MAX_EXPORT_FILES:
                    raise ExportLimitError("export file count exceeded")
                payload = _reverse_read_data(sid, rel) if reverse else _safe_read(box, rel)
                size = len(payload)
                total_bytes += size
                if total_bytes > MAX_EXPORT_TOTAL_BYTES:
                    raise ExportLimitError("export total size exceeded")
                info = tarfile.TarInfo(rel)
                info.size = size
                info.mode = 0o644
                info.mtime = 0
                tar.addfile(info, io.BytesIO(payload))
    except ExportLimitError as exc:
        buf.close()
        return jsonify(error=str(exc)), 413
    except TimeoutException:
        buf.close()
        return jsonify(error="timeout"), 504
    except ReverseTimeout:
        buf.close()
        return jsonify(error="reverse task timeout"), 504
    except ReverseConflict as exc:
        buf.close()
        return jsonify(error=str(exc)), 409
    except ReverseUnavailable as exc:
        buf.close()
        return jsonify(error=str(exc)), 503
    except ReverseAgentError as exc:
        buf.close()
        return jsonify(error=str(exc)), 502
    except Exception:  # noqa: BLE001 - 导出中断时返回上游错误
        buf.close()
        return _upstream_error("export")
    buf.seek(0)
    response = Response(
        FileWrapper(buf, buffer_size=64 * 1024),
        mimetype="application/x-tar",
        direct_passthrough=True,
    )
    response.call_on_close(buf.close)
    return response


@app.delete("/v1/sandboxes/<sid>")
def kill(sid: str) -> Any:
    if not _auth():
        return jsonify(error="unauthorized"), 401
    return _delete(sid)


def _delete(sid: str) -> Any:
    try:
        box = _sbx(sid)
    except KeyError:
        return jsonify(error="not found"), 404
    try:
        box.kill()
    except Exception:  # noqa: BLE001 - 保留登记供调用方重试
        return _upstream_error("delete sandbox")
    _sandboxes.pop(sid, None)
    with _agent_condition:
        agent_id = _reverse_bindings.pop(sid, None)
        if agent_id is not None:
            _agents.pop(agent_id, None)
        _sandbox_homes.pop(sid, None)
        _agent_condition.notify_all()
    return "", 204


def _dispatch(operation: dict[str, Any]) -> Any:
    op = operation.get("op")
    if op == "create":
        return _create(operation)
    sandbox_id = operation.get("sandbox_id")
    if not isinstance(sandbox_id, str) or not sandbox_id:
        raise ValueError("invalid sandbox_id")
    if op == "exec":
        return _exec(sandbox_id, operation)
    if op in ("read_file", "write_file"):
        path = operation.get("path")
        if not isinstance(path, str):
            raise ValueError("invalid path")
        if op == "read_file":
            return _read_file(sandbox_id, path)
        encoded = operation.get("data_b64")
        if not isinstance(encoded, str):
            raise ValueError("invalid data_b64")
        try:
            data = base64.b64decode(encoded, validate=True)
        except ValueError as exc:
            raise ValueError("invalid data_b64") from exc
        return _write_file(sandbox_id, path, data)
    if op == "export":
        return _export(sandbox_id)
    if op == "delete":
        return _delete(sandbox_id)
    raise ValueError("unsupported op")


def _runtime_envelope(result: Any, session_id: Any) -> Any:
    return jsonify(
        response=json.dumps(result, ensure_ascii=True, separators=(",", ":")),
        session_id=session_id,
    )


@app.post("/invocations")
def invocations() -> Any:
    if not _auth(allow_trust_any=True):
        return _runtime_envelope({"error": "unauthorized"}, None), 401
    body = request.get_json(silent=True)
    if not isinstance(body, dict):
        return _runtime_envelope({"error": "invalid json object"}, None), 400
    session_id = body.get("session_id")
    raw_operation = body.get("input", body)
    if isinstance(raw_operation, str):
        try:
            operation = json.loads(raw_operation)
        except json.JSONDecodeError:
            return _runtime_envelope({"error": "invalid input"}, session_id), 400
    else:
        operation = raw_operation
    if not isinstance(operation, dict):
        return _runtime_envelope({"error": "invalid input"}, session_id), 400
    if session_id is None:
        session_id = operation.get("session_id")
    if not isinstance(session_id, str) or not session_id:
        return _runtime_envelope({"error": "invalid session_id"}, session_id), 400
    with _session_guard:
        if session_id in _active_sessions:
            return _runtime_envelope({"error": "session busy"}, session_id), 409
        _active_sessions.add(session_id)
    try:
        try:
            response = app.make_response(_dispatch(operation))
        except ValueError as exc:
            return _runtime_envelope({"error": str(exc)}, session_id), 400
        except Exception:  # noqa: BLE001 - 运行时失败统一映射为 502
            return _runtime_envelope({"error": "operation failed"}, session_id), 502
        try:
            response.direct_passthrough = False
            raw = response.get_data()
            if response.is_json:
                result = response.get_json()
            elif response.status_code == 204:
                result = {}
            else:
                result = {
                    "body_b64": base64.b64encode(raw).decode(),
                    "content_type": response.mimetype,
                }
            status = response.status_code
        finally:
            response.close()
        if isinstance(result, dict) and result.get("timed_out") is True:
            status = 504
        elif 200 <= status < 300:
            status = 200
        elif status not in (400, 409, 504):
            status = 502
        return _runtime_envelope(result, session_id), status
    finally:
        with _session_guard:
            _active_sessions.remove(session_id)


def whoami() -> Any:
    """回报收到的凭据形态（前 12 字符与长度），用于排查网关是否改写头部。"""
    got = request.headers.get("Authorization", "")
    return jsonify(scheme=got.split(" ")[0] if got else "",
                   prefix=got[:12], length=len(got),
                   keys=sorted(request.headers.keys()))


def selftest() -> Any:
    """自检：裸 HTTP 探测控制面 + SDK 建沙箱，异常原文直接返回（仅排障用）。"""
    if not _auth():
        return jsonify(error="unauthorized"), 401
    raw: dict[str, Any] = {}
    try:
        probe = requests.post(f"{API_URL.rstrip('/')}/sandboxes",
                              json={"templateID": TEMPLATE},
                              headers={"Authorization": f"Bearer {API_KEY}"},
                              timeout=60)
        raw = {"status": probe.status_code, "body": probe.text[:300]}
        sid = (probe.json() or {}).get("sandboxID")
        if sid:
            requests.delete(f"{API_URL.rstrip('/')}/sandboxes/{sid}",
                            headers={"Authorization": f"Bearer {API_KEY}"}, timeout=30)
    except Exception as exc:  # noqa: BLE001 - 排障接口需要原样呈现失败
        raw = {"error": f"{type(exc).__name__}: {exc}"[:300]}
    try:
        box = Sandbox.create(TEMPLATE, api_key=API_KEY, api_url=API_URL, timeout=120)
    except Exception as exc:  # noqa: BLE001 - 排障接口需要原样呈现失败
        return jsonify(ok=False, error=f"{type(exc).__name__}: {exc}"[:600], raw=raw), 200
    sid = box.sandbox_id
    dns = {}
    for host in ("cn-beijing-6.instance.sandbox.ksyun.com",
                 "sandbox.cn-beijing-6.sandbox.ksyun.com"):
        try:
            dns[host] = socket.getaddrinfo(host, 443)[0][4][0]
        except Exception as exc:  # noqa: BLE001 - 排障：解析失败原样呈现
            dns[host] = f"{type(exc).__name__}: {exc}"[:120]
    execout = {}
    try:
        res = box.commands.run("id; echo HOME=$HOME", timeout=30)
        execout = {"exit": res.exit_code, "stdout": (res.stdout or "")[:200]}
    except Exception as exc:  # noqa: BLE001 - 排障：执行失败原样呈现
        execout = {"error": f"{type(exc).__name__}: {exc}"[:400]}
    try:
        box.kill()
    except Exception:  # noqa: BLE001 - 回收失败不影响自检结论
        pass
    return jsonify(ok=True, sandbox_id=sid, raw=raw, dns=dns, exec=execout)


if os.environ.get("ENABLE_DEBUG_ENDPOINTS") == "1":
    app.add_url_rule("/whoami", view_func=whoami)
    app.add_url_rule("/selftest", view_func=selftest)


@app.get("/")
@app.get("/healthz")
def healthz() -> Any:
    return jsonify(ok=True, template=TEMPLATE)


def _shquote(arg: str) -> str:
    return "'" + arg.replace("'", "'\"'\"'") + "'"


def _port() -> int:
    return int(os.environ.get("PORT") or os.environ.get("_FAAS_RUNTIME_PORT") or "8000")


if __name__ == "__main__":
    app.run(host="0.0.0.0", port=_port())
