"""固定工具面端口（Ports）。

拓扑 B（agent/AGENTS.md §二）：
    * 编排进程持密（模型 API Key、Broker mTLS/``session_token``）且**零不可信执行**——
      受信运行时永不创建外部进程、永不动态求值/加载目标仓代码；
    * 模型仅可见两个固定工具：``shell``（远程无凭据沙箱）与 ``broker_call``（四动作）；
    * 认证材料只存在于受信进程内的适配器及其传输层，模型上下文 0 命中。


端口刻意保持窄接口：生产由同目录绑定层注入实现——``shell_adapter.py`` 的 ``ShellAdapter``
（buildexecd 工作区沙箱）、``model_adapter.py`` 的 ``KsadkModelAdapter``（KSADK 模型网关）与
``trace_adapter.py`` 的 ``TraceAdapter``（脱敏落盘）；测试注入确定性假件（``tests/``）。
"""

from __future__ import annotations

from dataclasses import dataclass, field
from typing import Any, Callable, Protocol, Sequence


@dataclass(frozen=True)
class ExecResult:
    exit_code: int
    stdout: str
    truncated: bool


class SandboxProvider(Protocol):
    """远程 KCI 工作区沙箱（禁网、零凭据、非特权 UID 10001）。命令永远在远端执行。"""

    def exec_command(self, argv: Sequence[str], timeout_s: int,
                     max_output_bytes: int) -> ExecResult: ...

    def read_file(self, rel_path: str) -> str | None: ...

    def write_file(self, rel_path: str, content: str) -> None: ...

    def list_files(self, rel_path: str) -> list[str]: ...

    def replace_workspace(self, files: dict[str, bytes]) -> None: ...

    def export_snapshot(self) -> str:
        """冻结不可变快照，返回 SHA256 ``snapshot_id``。"""

    def destroy(self) -> None:
        """会话结束/升级时销毁沙箱（含工作区与临时令牌/日志残留清理）。"""


@dataclass(frozen=True)
class ToolCall:
    name: str
    arguments: dict[str, Any]


@dataclass(frozen=True)
class BuildOutcome:
    """``sandbox.build`` 结果：构建/契约 Smoke 退出状态与脱敏限长日志摘要。"""

    ok: bool
    summary: str
    # 固定枚举："workflow_permission" | "platform_unavailable" | None（普通代码构建失败）
    error_kind: str | None = None


@dataclass(frozen=True)
class ProposalSubmitResult:
    """``proposal.submit`` 成功结果：受管 PR 编号与新 ``head_sha``。"""

    pr_number: int
    head_sha: str
    summary: str


@dataclass(frozen=True)
class CiStatus:
    """``ci.read`` 结果：分级 CI 状态与脱敏诊断（失败步骤/日志切片）。"""

    state: str  # "success" | "failure" | "pending"
    head_sha: str
    diagnostics: str = ""
    workflow_permission_error: bool = False


@dataclass(frozen=True)
class ModelTurn:
    """单轮模型输出：若干个工具调用，或一段最终文本；两者同时出现时以工具调用为准。"""

    text: str | None = None
    tool_calls: tuple[ToolCall, ...] = ()
    usage_tokens: int = 0


@dataclass
class ModelMessage:
    role: str  # "system" | "user" | "assistant" | "tool"
    content: str
    tool_name: str | None = None

    def to_context_view(self) -> dict[str, Any]:
        return {"role": self.role, "content": self.content}


class ModelClient(Protocol):
    """星源 AgentEngine 模型客户端端口（Token 计量由 usage_tokens 回传）。"""

    def complete(self, messages: Sequence[ModelMessage], tools: Sequence[dict[str, Any]]) -> ModelTurn: ...


class BuildExecutor(Protocol):
    """独立无特权构建执行器：消费不可变 ``snapshot_id``，离线构建 + 契约验证。"""

    def build(self, snapshot_id: str, preset: str, timeout_s: int) -> BuildOutcome: ...


class BrokerClient(Protocol):
    """devops-broker MCP 四动作白名单客户端（服务端维护仓库/配额/session 归属）。

    ``sandbox.build`` 动作由平台绑定层映射到注入的 ``BuildExecutor``；
    本端口承载四动作契约面（repo.read / sandbox.build / proposal.submit / ci.read）。
    """

    def workspace(self, diff: str) -> dict[str, bytes]: ...

    def repo_read(self, paths: Sequence[str]) -> dict[str, bytes]: ...

    def sandbox_build(self, snapshot_id: str, preset: str) -> BuildOutcome: ...

    def proposal_submit(self, base_sha: str, expected_head_sha: str, title: str,
                        diff: str) -> ProposalSubmitResult: ...

    def ci_read(self) -> CiStatus: ...


TraceSink = Callable[[dict[str, Any]], None]


class ToolSchemaError(ValueError):
    """模型工具入参不合固定 Schema（未知字段、类型不符、路径非法）。"""


class BudgetExhausted(RuntimeError):
    """硬性预算账本耗尽（CI 自修轮数 / sandbox.build 次数 / 墙钟 / Token）。"""


class PatchRejected(ValueError):
    """Broker 拒绝工作区补丁，模型可在剩余步数内修正。"""

    def __init__(self, code: str, detail: str):
        super().__init__(detail)
        self.code = code
        self.detail = detail


class PolicyProtectedPath(RuntimeError):
    """Broker ``ERR_POLICY_PROTECTED_PATH``：触碰受保护控制路径。

    处置：仅允许把修改建议写入 ``docs/proposals/*.md`` 后终止本会话任务。
    """

    def __init__(self, protected_paths: list[str]):
        super().__init__("ERR_POLICY_PROTECTED_PATH: " + ", ".join(protected_paths))
        self.protected_paths = protected_paths


__all__ = [
    "ExecResult", "SandboxProvider", "ToolCall", "BuildOutcome", "ProposalSubmitResult",
    "CiStatus", "ModelTurn", "ModelMessage", "ModelClient", "BuildExecutor",
    "BrokerClient", "TraceSink", "ToolSchemaError", "BudgetExhausted", "PatchRejected",
    "PolicyProtectedPath",
]
