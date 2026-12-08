"""KCI 桥：把宿主侧 buildexecd 的 REST 调用转成 e2b SDK 对 KCI 沙箱的操作。

存在原因：KCI 的 envd 执行面只在平台内网可达，宿主无法直连；
本桥部署在 AgentEngine 运行时内（云内），对外用 Bearer 令牌鉴权。
"""

from __future__ import annotations

import base64
import hmac
import json
import os
import tarfile
import tempfile
import threading
import time
from pathlib import PurePosixPath
from typing import Any

from e2b import Sandbox
from e2b.exceptions import FileNotFoundException, TimeoutException
from flask import Flask, Response, jsonify, request
from werkzeug.wsgi import FileWrapper

app = Flask(__name__)
app.config["MAX_CONTENT_LENGTH"] = 64 * 1024 * 1024
BRIDGE_TOKEN = os.environ["BRIDGE_TOKEN"]
TEMPLATE = os.environ["KCI_TEMPLATE_ID"]
API_KEY = os.environ["KCI_API_KEY"]
API_URL = os.environ.get("KCI_API_URL", "https://mgr.cn-beijing-6.sandbox.ksyun.com")
SANDBOX_HOME = PurePosixPath(os.environ.get("SANDBOX_HOME", "/home/user"))
if not SANDBOX_HOME.is_absolute() or str(SANDBOX_HOME) == "/":
    raise RuntimeError("SANDBOX_HOME must be an absolute non-root path")
MAX_EXPORT_FILE_BYTES = 64 * 1024 * 1024
MAX_EXPORT_TOTAL_BYTES = 1024 * 1024 * 1024
MAX_EXPORT_FILES = 200_000

_sandboxes: dict[str, Sandbox] = {}
_active_sessions: set[str] = set()
_session_guard = threading.Lock()


def _auth() -> bool:
    got = request.headers.get("Authorization", "")
    return hmac.compare_digest(got, f"Bearer {BRIDGE_TOKEN}")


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


def _remote_path(raw: str) -> str:
    if not raw or "\0" in raw or "\\" in raw:
        raise ValueError("invalid file path")
    rel = PurePosixPath(raw)
    if rel.is_absolute() or str(rel) == "." or ".." in rel.parts:
        raise ValueError("invalid file path")
    return str(SANDBOX_HOME.joinpath(rel))


def _canonical_path(box: Sandbox, raw: str) -> str:
    remote = _remote_path(raw)
    result = box.commands.run(
        f"realpath -m -- {_shquote(remote)}",
        timeout=10,
        cwd=str(SANDBOX_HOME),
        shell=["/bin/sh", "-c"],
    )
    if result.exit_code != 0:
        raise RuntimeError("realpath failed")
    canonical = PurePosixPath((result.stdout or "").strip())
    if canonical == SANDBOX_HOME or SANDBOX_HOME not in canonical.parents:
        raise ValueError("file path leaves sandbox home")
    return str(canonical)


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
    try:
        box = Sandbox.create(
            TEMPLATE,
            api_key=API_KEY,
            api_url=API_URL,
            timeout=ttl,
            allow_internet_access=False,
        )
    except Exception:  # noqa: BLE001 - SDK 异常转换为固定上游错误
        return _upstream_error("create sandbox")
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
        remote = _canonical_path(box, path)
    except ValueError as exc:
        return jsonify(error=str(exc)), 400
    try:
        data = box.files.read(remote, format="bytes")
    except FileNotFoundException:
        return jsonify(error="not found"), 404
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
        remote = _canonical_path(box, path)
    except ValueError as exc:
        return jsonify(error=str(exc)), 400
    try:
        box.files.write(remote, data)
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
    buf = tempfile.TemporaryFile()
    try:
        listing = box.commands.run(
            f"find {_shquote(str(SANDBOX_HOME))} -type f -printf '%P\\0'",
            timeout=60,
            cwd=str(SANDBOX_HOME),
            shell=["/bin/sh", "-c"],
        )
        if listing.exit_code != 0:
            return _upstream_error("list export files")
        file_count = 0
        total_bytes = 0
        with tarfile.open(fileobj=buf, mode="w") as tar:
            for rel in (listing.stdout or "").split("\0"):
                if not rel or rel == ".sbx-probe":
                    continue
                file_count += 1
                if file_count > MAX_EXPORT_FILES:
                    raise ExportLimitError("export file count exceeded")
                with tempfile.TemporaryFile() as payload:
                    size = 0
                    with box.files.read(
                        _canonical_path(box, rel), format="stream"
                    ) as stream:
                        for chunk in stream:
                            size += len(chunk)
                            if size > MAX_EXPORT_FILE_BYTES:
                                raise ExportLimitError("export file too large")
                            payload.write(chunk)
                    total_bytes += size
                    if total_bytes > MAX_EXPORT_TOTAL_BYTES:
                        raise ExportLimitError("export total size exceeded")
                    payload.seek(0)
                    info = tarfile.TarInfo(rel)
                    info.size = size
                    info.mode = 0o644
                    info.mtime = 0
                    tar.addfile(info, payload)
    except ExportLimitError as exc:
        buf.close()
        return jsonify(error=str(exc)), 413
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
