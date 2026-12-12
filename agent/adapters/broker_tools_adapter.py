"""``BrokerClient`` 与 ``BuildExecutor`` 绑定：devops-broker 四动作（mTLS MCP）。

适配器在服务端附加双向 mTLS 证书与本会话的 Broker ``session_token``；模型上下文只看到
动作名与业务参数。``sandbox.build`` 由 Broker 转交 buildexecd 并结算构建预算，所以
``BuildExecutor`` 端口同样经这一条通道实现。Broker 的拒绝以 ``BrokerActionError``
（带 ``status`` / ``code``）上抛，文本不含上游响应正文。
"""

from __future__ import annotations

import hashlib
import re
from typing import Any, Mapping, Sequence

from agent.adapters.broker_mcp_adapter import BrokerMCPAdapter, BrokerReadError
from agent.adapters.ports import (
    BuildOutcome,
    CiStatus,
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


def _tail(text: Any) -> str:
    return text[-_SUMMARY_CHARS:] if isinstance(text, str) and text else ""


class BrokerToolsAdapter:
    """``BrokerClient`` 四动作绑定；一个实例绑定一个会话。"""

    def __init__(self, mcp: BrokerMCPAdapter, *, session_id: str):
        if not isinstance(session_id, str) or not session_id:
            raise ValueError("session_id is required")
        self._mcp = mcp
        self._session_id = session_id
        self._attempts: dict[tuple[str, str], int] = {}

    def _call(self, action: str, arguments: Mapping[str, Any]) -> dict[str, Any]:
        try:
            return self._mcp.call(action, dict(arguments))
        except BrokerReadError as exc:
            raise BrokerActionError(action, exc.status, exc.code, exc.data) from None
        except (OSError, ValueError) as exc:
            raise BrokerActionError(action, 0, "ERR_UPSTREAM_UNAVAILABLE") from None

    def repo_read(self, paths: Sequence[str]) -> dict[str, bytes]:
        files = self._call("repo.read", {"paths": list(paths)}).get("files")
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
                "body": "", "unified_diff": diff})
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
        result = self._call("ci.read", {})      # 不带 run_id：读取最新一次运行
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

    def sandbox_build(self, snapshot_id: str, preset: str) -> BuildOutcome:
        attempt = self._attempts.get((snapshot_id, preset), 0) + 1
        self._attempts[(snapshot_id, preset)] = attempt
        key = hashlib.sha256(
            f"{self._session_id}\0{snapshot_id}\0{preset}\0{attempt}".encode("utf-8")).hexdigest()
        try:
            result = self._call("sandbox.build", {
                "snapshot_id": snapshot_id, "preset": preset, "idempotency_key": key})
        except BrokerActionError as exc:
            if exc.status == 502 and exc.code not in _PLATFORM_CODES and exc.code != _CANCELED:
                return BuildOutcome(ok=False, error_kind=None,
                                    summary=_tail(_nested(exc.data, "build", "log_tail")))
            return BuildOutcome(ok=False, error_kind="platform_unavailable",
                                summary=f"broker sandbox.build: HTTP {exc.status} {exc.code}")
        checks = result.get("checks")
        failed = [item for item in checks if isinstance(item, dict) and not item.get("passed")] \
            if isinstance(checks, list) else []
        summary = "\n".join([*(f"{item.get('check')}: expected {item.get('expected')}, "
                                f"got {item.get('actual')}" for item in failed),
                             _tail(result.get("log_tail"))]).strip()
        return BuildOutcome(ok=not failed, summary=summary)


class BrokerBuildExecutor:
    """``BuildExecutor`` 端口：把 ``build(snapshot_id, preset, timeout_s)`` 交给 Broker 的
    ``sandbox.build``；等待与预算结算在 Broker 侧完成。"""

    def __init__(self, broker: BrokerToolsAdapter):
        self._broker = broker

    def build(self, snapshot_id: str, preset: str, timeout_s: int) -> BuildOutcome:
        return self._broker.sandbox_build(snapshot_id, preset)


__all__ = ["BrokerActionError", "BrokerToolsAdapter", "BrokerBuildExecutor"]
