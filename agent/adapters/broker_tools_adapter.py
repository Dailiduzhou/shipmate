"""``BrokerClient`` 与 ``BuildExecutor`` 绑定：devops-broker 四动作（mTLS MCP）。

适配器在服务端附加双向 mTLS 证书与本会话的 Broker ``session_token``；模型上下文只看到
动作名与业务参数。``sandbox.build`` 由 Broker 转交 buildexecd 并结算构建预算，所以
``BuildExecutor`` 端口同样经这一条通道实现。Broker 的拒绝以 ``BrokerActionError``
（带 ``status`` / ``code``）上抛，文本不含上游响应正文。
"""

from __future__ import annotations

import hashlib
import http.client
import json
import re
from typing import Any, Callable, Mapping, Sequence
from urllib.parse import urlsplit

from agent.adapters.broker_mcp_adapter import BrokerMCPAdapter, BrokerReadError
from agent.adapters.ports import (
    BuildOutcome,
    CiStatus,
    PatchRejected,
    PolicyProtectedPath,
    ProposalSubmitResult,
)

_PROTECTED_PATH = "ERR_POLICY_PROTECTED_PATH"
_CANCELED = "ERR_BUILD_CANCELED"
_PLATFORM_CODES = frozenset({
    "ERR_AUDIT_UNAVAILABLE", "ERR_BUILDEXECD_UNAVAILABLE", "ERR_UPSTREAM_UNAVAILABLE",
    "ERR_QUOTA_EXCEEDED", "ERR_AUTH_INVALID",
})
_SHA40 = re.compile(r"[0-9a-f]{40}\Z")
_SNAPSHOT_ID = re.compile(r"[0-9a-f]{64}\Z")
SESSION_TTL_SECONDS = 24 * 3600
_SESSION_ID = re.compile(r"[a-z0-9][a-z0-9._-]{0,63}\Z")
_ADMIN_LOOPBACK = frozenset({"127.0.0.1", "localhost", "::1"})
_SUMMARY_CHARS = 2000


class BrokerActionError(RuntimeError):
    """Broker 拒绝或返回了不合契约的结果；``status`` 为 0 表示传输失败。"""

    def __init__(self, action: str, status: int, code: str, data: dict | None = None):
        super().__init__(f"broker {action} rejected: HTTP {status} {code}".rstrip())
        self.action = action
        self.status = status
        self.code = code
        self.data = data


def _nested(data: dict | None, *keys: str) -> Any:
    for key in keys:
        data = data.get(key) if isinstance(data, dict) else None
    return data


class BrokerAdminError(RuntimeError):
    """Broker 管理面拒绝了登记、续签或快照归属请求；文本不含管理令牌。"""


class BrokerAdmin:
    """Broker 受限管理面客户端（回环 HTTP + Bearer 管理令牌）。

    Broker 的 ``session_token`` 有效期 10 分钟、会话默认 20 分钟，且 ``sandbox.build`` 只接受
    登记在当前会话名下的快照。编排运行时据此在任务开始时登记会话（有效期取上限，
    覆盖 CI 等待），令牌失效时续签，构建前登记快照归属。
    """

    def __init__(self, admin_url: str, token: str, *, snapshot_dir: str,
                 timeout_s: float = 10.0):
        parsed = urlsplit(admin_url)
        if (parsed.scheme != "http" or parsed.hostname not in _ADMIN_LOOPBACK or not parsed.port
                or parsed.username is not None or parsed.password is not None
                or parsed.query or parsed.fragment or parsed.path in ("", "/")):
            raise ValueError("Broker admin URL must be an http loopback URL with a path")
        if not isinstance(token, str) or len(token) < 16:
            raise ValueError("a Broker admin token of at least 16 characters is required")
        if not isinstance(snapshot_dir, str) or not snapshot_dir.startswith("/"):
            raise ValueError("snapshot_dir must be an absolute host path")
        self._host, self._port, self._base = parsed.hostname, parsed.port, parsed.path.rstrip("/")
        self._token = token
        self._snapshot_dir = snapshot_dir.rstrip("/")
        self._timeout_s = timeout_s

    def _request(self, path: str, payload: Mapping[str, Any]) -> tuple[int, Any]:
        body = json.dumps(payload).encode("utf-8")
        conn = http.client.HTTPConnection(self._host, self._port, timeout=self._timeout_s)
        try:
            conn.request("POST", self._base + path, body=body, headers={
                "Authorization": "Bearer " + self._token, "Content-Type": "application/json",
                "Accept": "application/json", "Cache-Control": "no-store"})
            reply = conn.getresponse()
            raw = reply.read(1 << 20)
        except (OSError, http.client.HTTPException) as exc:
            raise BrokerAdminError(
                f"broker admin plane unreachable: {type(exc).__name__}") from None
        finally:
            conn.close()
        try:
            parsed = json.loads(raw)
        except ValueError:
            parsed = None
        return reply.status, parsed

    def _token_of(self, status: int, body: Any, action: str, expected: int) -> str:
        token = body.get("session_token") if isinstance(body, dict) else None
        if status != expected or not isinstance(token, str) or not token:
            code = body.get("code", "") if isinstance(body, dict) else ""
            raise BrokerAdminError(f"broker admin {action} refused: HTTP {status} {code}".rstrip())
        return token

    def register(self, session_id: str, repo: str, base_sha: str) -> str:
        """登记会话并返回新的 ``session_token``；会话有效期取上限 24h。"""
        if not _SESSION_ID.fullmatch(session_id) or ".." in session_id or not _SHA40.fullmatch(base_sha):
            raise BrokerAdminError("session registration inputs are invalid")
        status, body = self._request("/sessions", {
            "session_id": session_id, "repo": repo, "base_sha": base_sha,
            "session_ttl_seconds": SESSION_TTL_SECONDS})
        return self._token_of(status, body, "session registration", 201)

    def renew_token(self, session_id: str) -> str:
        """为未过期的会话续签令牌；已登记的快照与受管提案保持不变。"""
        if not _SESSION_ID.fullmatch(session_id) or ".." in session_id:
            raise BrokerAdminError("session id is invalid")
        status, body = self._request(f"/sessions/{session_id}/token", {})
        return self._token_of(status, body, "token renewal", 200)

    def register_snapshot(self, session_id: str, snapshot_id: str) -> None:
        """把 buildexecd 冻结的工作区快照登记到会话名下（归档按内容寻址存放）。"""
        if not _SESSION_ID.fullmatch(session_id) or not _SNAPSHOT_ID.fullmatch(snapshot_id):
            raise BrokerAdminError("snapshot registration inputs are invalid")
        status, body = self._request(f"/sessions/{session_id}/snapshots", {
            "workspace_archive_path": f"{self._snapshot_dir}/{snapshot_id}.tar"})
        if status not in (200, 201):
            code = body.get("code", "") if isinstance(body, dict) else ""
            raise BrokerAdminError(f"broker admin snapshot registration refused: HTTP {status} {code}".rstrip())


def _tail(text: Any) -> str:
    return text[-_SUMMARY_CHARS:] if isinstance(text, str) and text else ""


class BrokerToolsAdapter:
    """``BrokerClient`` 四动作绑定；一个实例绑定一个会话。"""

    def __init__(self, mcp: BrokerMCPAdapter, *, session_id: str,
                 refresh: Callable[[], BrokerMCPAdapter] | None = None):
        if not isinstance(session_id, str) or not session_id:
            raise ValueError("session_id is required")
        self._mcp = mcp
        self._session_id = session_id
        # 令牌失效（401/403）时换一个持新令牌的客户端重试一次。
        self._refresh = refresh
        self._attempts: dict[tuple[str, str], int] = {}

    def _call(self, action: str, arguments: Mapping[str, Any], *, timeout_s: float = 12) -> dict[str, Any]:
        try:
            return self._mcp.call(action, dict(arguments), timeout_s=timeout_s)
        except BrokerReadError as exc:
            if exc.status in (401, 403) and self._refresh is not None:
                try:
                    self._mcp = self._refresh()
                    return self._mcp.call(action, dict(arguments), timeout_s=timeout_s)
                except BrokerReadError as retry:
                    exc = retry
                except (OSError, ValueError) as retry:
                    raise BrokerActionError(action, 0, "ERR_UPSTREAM_UNAVAILABLE") from None
            raise BrokerActionError(action, exc.status, exc.code, exc.data) from None
        except (OSError, ValueError) as exc:
            raise BrokerActionError(action, 0, "ERR_UPSTREAM_UNAVAILABLE") from None

    def repo_read(self, paths: Sequence[str]) -> dict[str, bytes]:
        return self._files(self._call("repo.read", {"paths": list(paths)}))

    def workspace(self, diff: str) -> dict[str, bytes]:
        try:
            result = self._call("repo.read", {"workspace_diff": diff}, timeout_s=95)
        except BrokerActionError as exc:
            if exc.code == _PROTECTED_PATH:
                raise PolicyProtectedPath([]) from None
            if diff and exc.status == 400:
                raise PatchRejected(exc.code, f"Broker 拒绝工作区补丁（HTTP 400 {exc.code}）") from None
            raise
        return self._files(result)

    @staticmethod
    def _files(result: dict) -> dict[str, bytes]:
        files = result.get("files")
        if not isinstance(files, list):
            raise BrokerActionError("repo.read", 0, "ERR_REPO_READ_FAILED")
        try:
            return {item["path"]: item["content"].encode("utf-8") for item in files}
        except (KeyError, TypeError, AttributeError, UnicodeEncodeError):
            raise BrokerActionError("repo.read", 0, "ERR_REPO_READ_FAILED") from None

    def proposal_submit(self, base_sha: str, expected_head_sha: str, title: str,
                        diff: str) -> ProposalSubmitResult:
        try:
            result = self._call("proposal.submit", {
                "base_sha": base_sha, "expected_head_sha": expected_head_sha, "title": title,
                "body": "", "unified_diff": diff}, timeout_s=65)
        except BrokerActionError as exc:
            if exc.code == _PROTECTED_PATH:
                raise PolicyProtectedPath([]) from None
            raise
        number, head = result.get("pr_number"), result.get("head_sha")
        if (not isinstance(number, int) or isinstance(number, bool) or number <= 0
                or not isinstance(head, str) or not _SHA40.fullmatch(head)):
            raise BrokerActionError("proposal.submit", 0, "ERR_REPO_SUBMIT_FAILED")
        return ProposalSubmitResult(pr_number=number, head_sha=head,
                                    summary=f"managed PR #{number} created")

    def ci_read(self) -> CiStatus:
        result = self._call("ci.read", {}, timeout_s=35)      # 不带 run_id：读取最新一次运行
        status, conclusion = result.get("status"), result.get("conclusion")
        head = result.get("head_sha")
        if (not isinstance(status, str) or not isinstance(conclusion, str)
                or not isinstance(head, str)):
            raise BrokerActionError("ci.read", 0, "ERR_UPSTREAM_UNAVAILABLE")
        state = ("pending" if status != "completed"
                 else "success" if conclusion == "success" else "failure")
        steps = result.get("failed_steps")
        lines = [f"{step['job_name']} / {step['step_name']}: {step['conclusion']}"
                 for step in steps if isinstance(step, dict)] if isinstance(steps, list) else []
        diagnostics = "\n".join([*lines, _tail(result.get("logs"))]).strip()
        return CiStatus(state=state, head_sha=head, diagnostics=diagnostics)

    def sandbox_build(self, snapshot_id: str, preset: str, timeout_s: int = 900) -> BuildOutcome:
        attempt = self._attempts.get((snapshot_id, preset), 0) + 1
        self._attempts[(snapshot_id, preset)] = attempt
        key = hashlib.sha256(
            f"{self._session_id}\0{snapshot_id}\0{preset}\0{attempt}".encode("utf-8")).hexdigest()
        try:
            result = self._call("sandbox.build", {
                "snapshot_id": snapshot_id, "preset": preset, "idempotency_key": key}, timeout_s=timeout_s)
        except BrokerActionError as exc:
            if exc.status == 502 and exc.code not in _PLATFORM_CODES and exc.code != _CANCELED:
                return BuildOutcome(ok=False, error_kind=None,
                                    summary=_tail(_nested(exc.data, "build", "log_tail")))
            return BuildOutcome(ok=False, error_kind="platform_unavailable",
                                summary=f"broker sandbox.build: HTTP {exc.status} {exc.code}")
        checks = result.get("checks")
        if (result.get("status") != "succeeded" or type(result.get("exit_code")) is not int
                or result["exit_code"] != 0 or result.get("err_code") != ""
                or not isinstance(checks, list) or not checks
                or any(not isinstance(check, dict) or not isinstance(check.get("passed"), bool)
                       for check in checks)):
            return BuildOutcome(ok=False, error_kind="platform_unavailable",
                                summary="sandbox.build 未返回有效的成功终态与检查结果")
        failed = [check for check in checks if not check["passed"]]
        summary = "\n".join([*(f"{item.get('check')}: expected {item.get('expected')}, "
                                f"got {item.get('actual')}" for item in failed),
                             _tail(result.get("log_tail"))]).strip()
        return BuildOutcome(ok=not failed, summary=summary)


class BrokerBuildExecutor:
    """``BuildExecutor`` 端口：把 ``build(snapshot_id, preset, timeout_s)`` 交给 Broker 的
    ``sandbox.build``；等待与预算结算在 Broker 侧完成。"""

    def __init__(self, broker: BrokerToolsAdapter, *,
                 register_snapshot: Callable[[str], None] | None = None):
        self._broker = broker
        self._register_snapshot = register_snapshot

    def build(self, snapshot_id: str, preset: str, timeout_s: int) -> BuildOutcome:
        if self._register_snapshot is not None:
            self._register_snapshot(snapshot_id)   # Broker 只构建登记在当前会话名下的快照
        return self._broker.sandbox_build(snapshot_id, preset, timeout_s)


__all__ = ["BrokerActionError", "BrokerAdmin", "BrokerAdminError", "BrokerToolsAdapter",
           "BrokerBuildExecutor"]
