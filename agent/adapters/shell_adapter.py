"""``shell`` 工具面绑定：``SandboxProvider`` → buildexecd ``/v1/sandboxes*``。

受信编排进程持有本会话的 buildexecd ``session_token``（与守护端 ``-sessions`` 文件里
同一把），只经 unix 域套接字调用 ``cmd/buildexecd``（契约见 cmd/buildexecd/AGENTS.md §五）：

    POST   /v1/sandboxes?template=<name>        空归档 → 201 {"sandbox_id","session_id"}
    POST   /v1/sandboxes/{id}/exec              {"cmd":[...],"timeout_seconds":N} → 执行观测
    GET    /v1/sandboxes/{id}/file?path=<rel>   工作区普通文件原始字节
    PUT    /v1/sandboxes/{id}/file?path=<rel>   写入工作区普通文件 → 200 {"sandbox_id"}
    POST   /v1/sandboxes/{id}/snapshot         冻结工作区 → 201 {"sandbox_id","snapshot_id"}
    DELETE /v1/sandboxes/{id}                  销毁并核验运行态清零

命令只以固定 argv 下发，路径只接受工作区相对路径；``list_files`` 由沙箱内的固定
``find`` argv 实现。令牌只存在于本适配器：不进入 URL、请求体、异常文本或 Trace。

实例按需物化：首次操作时创建；``destroy`` 之后再次操作会创建全新实例，供被唤醒的
会话在挂起期已销毁的沙箱上续跑。
"""

from __future__ import annotations

import http.client
import json
import os
import posixpath
import re
import socket
from dataclasses import dataclass
from pathlib import Path
from typing import Any, Mapping, Sequence
from urllib.parse import urlencode

from agent.adapters.ports import ExecResult, ToolSchemaError

MaxPathBytes = 4096                      # 与 internal/sandbox.MaxPathBytes 一致
DEFAULT_MAX_FILE_BYTES = 64 << 20       # ArchiveLimits.MaxFileBytes
_MAX_REQUEST_BYTES = 64 << 10           # buildexecd maxSandboxRequestBytes
_MAX_JSON_REPLY = 4 << 20
_EMPTY_TAR = b"\0" * 1024                # 仅含两个结束块的空归档
_LIST_FILES_ARGV = ("find", ".", "-type", "f")

_TOKEN_RE = re.compile(r"[A-Za-z0-9._-]{16,256}\Z")
_SANDBOX_ID_RE = re.compile(r"[A-Za-z0-9._-]{1,128}\Z")
_TEMPLATE_RE = re.compile(r"[A-Za-z0-9._-]{1,64}\Z")
_SNAPSHOT_ID_RE = re.compile(r"[0-9a-f]{64}\Z")
_FORBIDDEN_CHARS = frozenset(':*?"<>|')


class SandboxError(RuntimeError):
    """沙箱面失败（Fail-Closed）；文本不含 session_token。"""


class SandboxRejected(SandboxError):
    """buildexecd 以契约状态码拒绝（403 跨会话、404 不存在、413 超限、503 容量…）。"""

    def __init__(self, action: str, status: int, code: str):
        super().__init__(f"buildexecd rejected {action}: HTTP {status} {code}".rstrip())
        self.action = action
        self.status = status
        self.code = code


class SandboxUnavailable(SandboxError):
    """buildexecd 不可达（unix 套接字连接失败或传输中断）。"""


class SandboxFileTooLarge(SandboxError):
    """文件内容超过单文件上限；客户端上限在发请求之前拒绝。"""

    def __init__(self, action: str, size: int, limit: int):
        super().__init__(f"{action}: {size} bytes exceeds the {limit} byte file limit")
        self.size = size
        self.limit = limit


def validate_rel_path(rel_path: str) -> str:
    """镜像 ``sandbox.ValidateRelPath``：只接受工作区相对路径，返回规范化后的路径。"""
    valid = isinstance(rel_path, str) and 0 < len(rel_path.encode("utf-8")) <= MaxPathBytes
    if valid:
        valid = not ("\x00" in rel_path or "\\" in rel_path or rel_path.startswith("/"))
    if valid:
        parts = posixpath.normpath(rel_path).split("/")
        valid = all(part not in ("", ".", "..") and not (_FORBIDDEN_CHARS & set(part))
                    for part in parts)
    if not valid:
        raise ToolSchemaError("path must be a workspace-relative file path")
    return "/".join(parts)


class ShellAdapter:
    """``SandboxProvider`` 绑定：持令牌、按需创建实例、固定 argv、相对路径。"""

    def __init__(self, socket_path: str | os.PathLike, token: str, session_id: str, *,
                 template: str = "default", max_file_bytes: int = DEFAULT_MAX_FILE_BYTES,
                 timeout_s: float = 30.0) -> None:
        if not isinstance(socket_path, (str, os.PathLike)) or not os.fspath(socket_path):
            raise ValueError("buildexecd unix socket path is required")
        if not isinstance(token, str) or not _TOKEN_RE.fullmatch(token):
            raise ValueError("invalid buildexecd session token format")
        if not isinstance(session_id, str) or not session_id:
            raise ValueError("session_id is required")
        if not isinstance(template, str) or not _TEMPLATE_RE.fullmatch(template):
            raise ValueError("invalid sandbox template name")
        if not isinstance(max_file_bytes, int) or max_file_bytes <= 0:
            raise ValueError("max_file_bytes must be a positive integer")
        if not isinstance(timeout_s, (int, float)) or timeout_s <= 0:
            raise ValueError("timeout_s must be positive")
        self._socket_path = os.fspath(socket_path)
        self._token = token
        self._session_id = session_id
        self._template = template
        self._max_file_bytes = max_file_bytes
        self._timeout_s = float(timeout_s)
        self.sandbox_id: str | None = None

    @classmethod
    def from_sessions_file(cls, socket_path: str | os.PathLike,
                           sessions_file: str | Path, session_id: str,
                           **options: Any) -> "ShellAdapter":
        """按受信调度器预置的 ``{session_id: token}`` 文件取本会话令牌后装配。"""
        try:
            table = json.loads(Path(sessions_file).read_text(encoding="utf-8"))
        except (OSError, ValueError):
            raise ValueError("unreadable buildexecd sessions file") from None
        token = table.get(session_id) if isinstance(table, dict) else None
        if not isinstance(token, str) or not token:
            raise ValueError(f"session {session_id!r} has no token in the buildexecd sessions file")
        return cls(socket_path, token, session_id, **options)

    # ---------------------------------------------------------------- 端口面
    def exec_command(self, argv: Sequence[str], timeout_s: int,
                     max_output_bytes: int) -> ExecResult:
        # 字符串是 Sequence：显式拒绝，避免被拆成单字符 argv。
        if isinstance(argv, (str, bytes)) or not isinstance(argv, Sequence):
            raise ToolSchemaError("exec requires a non-empty argv of strings")
        cmd = list(argv)
        if not cmd or any(not isinstance(item, str) or "\x00" in item for item in cmd):
            raise ToolSchemaError("exec requires a non-empty argv of strings")
        if not isinstance(timeout_s, int) or isinstance(timeout_s, bool) or timeout_s <= 0:
            raise ToolSchemaError("timeout_s must be a positive integer")
        if not isinstance(max_output_bytes, int) or max_output_bytes <= 0:
            raise ToolSchemaError("max_output_bytes must be a positive integer")
        body = json.dumps({"cmd": cmd, "timeout_seconds": timeout_s}).encode("utf-8")
        if len(body) > _MAX_REQUEST_BYTES:
            raise ToolSchemaError("exec request too large")
        reply = self._request("POST", self._path("exec"), body=body,
                             timeout_s=timeout_s + self._timeout_s)
        if reply.status != 200:
            raise self._rejection("sandbox.exec", reply)
        payload = self._decode(reply, "sandbox.exec")
        stdout, exit_code = payload.get("stdout"), payload.get("exit_code")
        if not isinstance(stdout, str) or not isinstance(exit_code, int) or isinstance(exit_code, bool):
            raise SandboxError("buildexecd returned a malformed sandbox.exec response")
        data = stdout.encode("utf-8")
        truncated = bool(payload.get("truncated"))
        if len(data) > max_output_bytes:
            stdout = data[:max_output_bytes].decode("utf-8", "ignore")
            truncated = True
        return ExecResult(exit_code=exit_code, stdout=stdout, truncated=truncated)

    def read_file(self, rel_path: str) -> str | None:
        clean = validate_rel_path(rel_path)
        reply = self._request("GET", self._file_path(clean), max_reply=self._max_file_bytes)
        if reply.status == 200:
            if reply.truncated:
                raise SandboxFileTooLarge("sandbox.read", len(reply.body) + 1, self._max_file_bytes)
            try:
                return reply.body.decode("utf-8")
            except UnicodeDecodeError:
                raise SandboxError(f"workspace file {clean} is not UTF-8 text") from None
        if reply.status == 404:
            return None
        raise self._rejection("sandbox.read", reply)

    def write_file(self, rel_path: str, content: str) -> None:
        clean = validate_rel_path(rel_path)
        if not isinstance(content, str):
            raise ToolSchemaError("file content must be text")
        data = content.encode("utf-8")
        if len(data) > self._max_file_bytes:
            raise SandboxFileTooLarge("sandbox.write", len(data), self._max_file_bytes)
        reply = self._request("PUT", self._file_path(clean), body=data,
                             content_type="application/octet-stream", max_reply=4096)
        if reply.status != 200:
            raise self._rejection("sandbox.write", reply)

    def list_files(self, rel_path: str = ".") -> list[str]:
        target = "." if rel_path == "." else validate_rel_path(rel_path)
        result = self.exec_command(("find", target, "-type", "f"), 60, _MAX_JSON_REPLY)
        if result.exit_code != 0:
            raise SandboxError(f"find exited {result.exit_code}: cannot list {target}")
        if result.truncated:
            raise SandboxError(f"listing of {target} was truncated: workspace has too many files")
        return sorted(line[2:] if line.startswith("./") else line
                      for line in result.stdout.splitlines() if line)

    def export_snapshot(self) -> str:
        reply = self._request("POST", self._path("snapshot"), body=b"{}", max_reply=4096)
        if reply.status != 201:
            raise self._rejection("sandbox.snapshot", reply)
        payload = self._decode(reply, "sandbox.snapshot")
        snapshot_id = payload.get("snapshot_id")
        if not isinstance(snapshot_id, str) or not _SNAPSHOT_ID_RE.fullmatch(snapshot_id):
            raise SandboxError("buildexecd returned a malformed snapshot_id")
        return snapshot_id

    def destroy(self) -> None:
        """销毁实例并核对运行态清零；未创建或已销毁时为空操作，可重复调用。"""
        sandbox_id = self.sandbox_id
        if sandbox_id is None:
            return
        reply = self._request("DELETE", f"/v1/sandboxes/{sandbox_id}", max_reply=4096)
        if reply.status == 404:   # 实例已被平台回收：同样视为已销毁
            self.sandbox_id = None
            return
        if reply.status != 200:
            raise self._rejection("sandbox.destroy", reply)
        if self._decode(reply, "sandbox.destroy").get("verified_zero_state") is not True:
            raise SandboxError(f"buildexecd did not verify a clean destroy of sandbox {sandbox_id}")
        self.sandbox_id = None

    # ---------------------------------------------------------------- 生命周期
    def create(self) -> str:
        """创建本会话的工作区实例并登记；返回 ``sandbox_id``。"""
        if self.sandbox_id is not None:
            raise SandboxError("a sandbox is already bound to this session")
        reply = self._request("POST", "/v1/sandboxes?" + urlencode({"template": self._template}),
                              body=_EMPTY_TAR, content_type="application/x-tar", max_reply=4096)
        if reply.status != 201:
            raise self._rejection("sandbox.create", reply)
        payload = self._decode(reply, "sandbox.create")
        sandbox_id = payload.get("sandbox_id")
        if not isinstance(sandbox_id, str) or not _SANDBOX_ID_RE.fullmatch(sandbox_id):
            raise SandboxError("buildexecd returned a malformed sandbox.create response")
        if payload.get("session_id") != self._session_id:
            # 令牌在守护端指向的会话与本绑定不一致：立即销毁误建实例。
            self._request("DELETE", f"/v1/sandboxes/{sandbox_id}", max_reply=4096)
            raise SandboxError("sandbox.create: buildexecd bound the instance to a different session")
        self.sandbox_id = sandbox_id
        return sandbox_id

    # ---------------------------------------------------------------- 传输
    def _ensure(self) -> str:
        return self.sandbox_id if self.sandbox_id is not None else self.create()

    def _path(self, suffix: str) -> str:
        return f"/v1/sandboxes/{self._ensure()}/{suffix}"

    def _file_path(self, clean: str) -> str:
        return self._path("file?" + urlencode({"path": clean}))

    def _request(self, method: str, path: str, *, body: bytes = b"",
                 content_type: str = "application/json", max_reply: int = _MAX_JSON_REPLY,
                 timeout_s: float | None = None) -> "_Reply":
        conn = _UnixHTTPConnection(self._socket_path, self._timeout_s if timeout_s is None else timeout_s)
        try:
            conn.request(method, path, body=body, headers={
                "Authorization": "Bearer " + self._token,
                "Content-Type": content_type,
                "Accept": "application/json",
                "Content-Length": str(len(body)),
                "Cache-Control": "no-store",
            })
            response = conn.getresponse()
            raw = response.read(max_reply + 1)
        except (OSError, http.client.HTTPException) as exc:
            raise SandboxUnavailable(
                f"buildexecd unreachable during {method} {path.split('?', 1)[0]}: {self._safe(exc)}"
            ) from None
        finally:
            conn.close()
        return _Reply(response.status, raw[:max_reply], len(raw) > max_reply)

    def _decode(self, reply: "_Reply", action: str) -> dict[str, Any]:
        try:
            payload = json.loads(reply.body)
        except ValueError:
            payload = None
        if not isinstance(payload, dict):
            raise SandboxError(
                f"buildexecd returned a malformed {action} response (HTTP {reply.status})")
        return payload

    def _rejection(self, action: str, reply: "_Reply") -> SandboxRejected:
        try:
            payload = json.loads(reply.body)
        except ValueError:
            payload = None
        code = payload.get("code") if isinstance(payload, dict) else None
        return SandboxRejected(action, reply.status, code if isinstance(code, str) else "")

    def _safe(self, exc: BaseException) -> str:
        return f"{type(exc).__name__}: {exc}".replace(self._token, "<redacted>")


@dataclass(frozen=True)
class _Reply:
    status: int
    body: bytes
    truncated: bool


class _UnixHTTPConnection(http.client.HTTPConnection):
    """只拨号 unix 域套接字的 HTTP 连接（buildexecd 不监听任何 TCP 端口）。"""

    def __init__(self, socket_path: str, timeout_s: float):
        super().__init__("buildexecd", timeout=timeout_s)
        self._socket_path = socket_path

    def connect(self) -> None:
        sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        try:
            sock.settimeout(self.timeout)
            sock.connect(self._socket_path)
        except OSError:
            sock.close()
            raise
        self.sock = sock


__all__ = [
    "DEFAULT_MAX_FILE_BYTES", "MaxPathBytes", "SandboxError", "SandboxRejected",
    "SandboxUnavailable", "SandboxFileTooLarge", "ShellAdapter", "validate_rel_path",
]
