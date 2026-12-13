"""``shell`` 工具面绑定：``SandboxProvider`` → buildexecd ``/v1/sandboxes*``。

受信编排进程持有本会话的 buildexecd ``session_token``（与守护端 ``-sessions`` 文件里
同一把），只经 unix 域套接字调用 ``cmd/buildexecd``（契约见 cmd/buildexecd/AGENTS.md §五）：

    POST   /v1/sandboxes?template=<name>        候选树 tar → 201 {"sandbox_id","session_id"}
    POST   /v1/sandboxes/{id}/exec              {"cmd":[...],"timeout_seconds":N} → 执行观测
    GET    /v1/sandboxes/{id}/file?path=<rel>   工作区普通文件原始字节
    PUT    /v1/sandboxes/{id}/file?path=<rel>   写入工作区普通文件 → 200 {"sandbox_id"}
    POST   /v1/sandboxes/{id}/snapshot         冻结工作区 → 201 {"sandbox_id","snapshot_id"}
    DELETE /v1/sandboxes/{id}                  销毁并核验运行态清零

命令只以固定 argv 下发，路径只接受工作区相对路径；``list_files`` 由沙箱内的固定
``find`` argv 实现。令牌只存在于本适配器：不进入 URL、请求体、异常文本或 Trace。

实例按需物化：首次操作时创建；``destroy`` 之后再次操作会创建全新实例，供被唤醒的
会话在挂起期已销毁的沙箱上续跑。

通道由 ``from_url`` 选择：``unix://<socket>`` 走 buildexecd 的 unix 域套接字（自托管），
``https://<host>`` 以 mTLS 连接宿主 Agent 服务入口（云托管）。令牌在两种通道下都只放在
``Authorization`` 头。
"""

from __future__ import annotations

import http.client
import io
import json
import os
import posixpath
import tarfile
import re
import socket
import ssl
from dataclasses import dataclass
from pathlib import Path
from typing import Any, Mapping, Sequence
from urllib.parse import urlencode, urlsplit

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
        self._socket_path = os.fspath(socket_path)
        self._bind(token, session_id, template, max_file_bytes, timeout_s)

    def _bind(self, token: str, session_id: str, template: str, max_file_bytes: int,
              timeout_s: float) -> None:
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
        self._token = token
        self._session_id = session_id
        self._template = template
        self._max_file_bytes = max_file_bytes
        self._timeout_s = float(timeout_s)
        self.sandbox_id: str | None = None

    @classmethod
    def from_url(cls, url: str, token: str, session_id: str, *, ca_file: str | Path | None = None,
                 cert_file: str | Path | None = None, key_file: str | Path | None = None,
                 **options: Any) -> "ShellAdapter":
        """按通道地址装配：``unix://`` 走本机套接字，``https://`` 走 mTLS。"""
        if not isinstance(url, str) or "://" not in url:
            raise ValueError("agent services URL is required")
        scheme, _, rest = url.partition("://")
        if scheme == "unix":
            if not rest.startswith("/"):
                raise ValueError("unix:// agent services URL must hold an absolute socket path")
            if ca_file is not None or cert_file is not None or key_file is not None:
                raise ValueError("unix:// agent services URL takes no TLS files")
            return cls(rest, token, session_id, **options)
        if scheme == "https":
            if ca_file is None or cert_file is None or key_file is None:
                raise ValueError("https:// agent services URL requires ca_file, cert_file and key_file")
            origin = _https_origin(url)
            return _HttpsShellAdapter(origin, agent_tls_context(ca_file, cert_file, key_file),
                                      token, session_id, **options)
        raise ValueError("agent services URL must be unix:// or https://")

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
    def replace_workspace(self, files: dict[str, bytes]) -> None:
        """每轮从同一候选树建立新沙箱，删除和改名不会残留旧文件。"""
        buffer = io.BytesIO()
        with tarfile.open(fileobj=buffer, mode="w", format=tarfile.PAX_FORMAT) as archive:
            for name, data in sorted(files.items()):
                info = tarfile.TarInfo(validate_rel_path(name))
                info.size = len(data)
                archive.addfile(info, io.BytesIO(data))
        self.destroy()
        self.create(buffer.getvalue())

    def create(self, archive: bytes = _EMPTY_TAR) -> str:
        """创建本会话的工作区实例并登记；返回 ``sandbox_id``。"""
        if self.sandbox_id is not None:
            raise SandboxError("a sandbox is already bound to this session")
        reply = self._request("POST", "/v1/sandboxes?" + urlencode({"template": self._template}),
                              body=archive, content_type="application/x-tar", max_reply=4096)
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

    def _connection(self, timeout_s: float) -> http.client.HTTPConnection:
        return UnixHTTPConnection(self._socket_path, timeout_s)

    def _request(self, method: str, path: str, *, body: bytes = b"",
                 content_type: str = "application/json", max_reply: int = _MAX_JSON_REPLY,
                 timeout_s: float | None = None) -> "_Reply":
        conn = self._connection(self._timeout_s if timeout_s is None else timeout_s)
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


class UnixHTTPConnection(http.client.HTTPConnection):
    """只拨号 unix 域套接字的 HTTP 连接（buildexecd 与 notifier 控制面不监听 TCP 公网）。"""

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


def _https_origin(url: str) -> tuple[str, int]:
    parsed = urlsplit(url)
    if (parsed.scheme != "https" or not parsed.hostname or parsed.username is not None
            or parsed.password is not None or parsed.query or parsed.fragment
            or parsed.path not in ("", "/")):
        raise ValueError("https:// agent services URL must be an origin without path, "
                         "userinfo, query or fragment")
    return parsed.hostname, parsed.port if parsed.port is not None else 443


def agent_tls_context(ca_file: str | Path, cert_file: str | Path,
                     key_file: str | Path) -> ssl.SSLContext:
    """宿主 Agent 服务入口的 mTLS 上下文：TLS 1.3、校验服务端证书、出示客户端证书。"""
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
    context.load_verify_locations(cafile=str(ca_file))
    context.minimum_version = ssl.TLSVersion.TLSv1_3
    context.load_cert_chain(str(cert_file), str(key_file))
    return context


class _HttpsShellAdapter(ShellAdapter):
    """经宿主 Agent 服务入口（mTLS）访问同一组 ``/v1/sandboxes*`` 路由。"""

    def __init__(self, origin: tuple[str, int], tls: ssl.SSLContext, token: str,
                 session_id: str, **options: Any):
        self._host, self._port = origin
        self._tls = tls
        defaults = {"template": "default", "max_file_bytes": DEFAULT_MAX_FILE_BYTES,
                    "timeout_s": 30.0}
        unknown = sorted(set(options) - set(defaults))
        if unknown:
            raise TypeError(f"unexpected options: {', '.join(unknown)}")
        self._bind(token, session_id, **{**defaults, **options})

    def _connection(self, timeout_s: float) -> http.client.HTTPConnection:
        return http.client.HTTPSConnection(self._host, self._port, context=self._tls,
                                           timeout=timeout_s)


__all__ = [
    "DEFAULT_MAX_FILE_BYTES", "MaxPathBytes", "SandboxError", "SandboxRejected",
    "SandboxUnavailable", "SandboxFileTooLarge", "ShellAdapter", "UnixHTTPConnection",
    "agent_tls_context", "validate_rel_path",
]
