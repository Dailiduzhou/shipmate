"""编排状态与硬性预算账本（拓扑 B，agent/AGENTS.md §三.2）。

状态即持久化 Checkpoint 载荷：预算账本字段（``rounds_used`` / ``builds_used`` /
``tokens_used`` / ``started_mono``）与唤醒账本（``wakes``）随 State 落盘，模型不可修改；
同一输入 + 确定性端口假件 → 字节级一致输出（``to_record`` 键序固定）。
"""

from __future__ import annotations

from dataclasses import dataclass, field

from agent.adapters.ports import CiStatus, ProposalSubmitResult


# ---- 终止原因（固定枚举，写入 human-todo 与 Trace）----
SUCCESS = "success"
BUDGET_EXHAUSTED = "budget_exhausted"
PROTECTED_PATH = "protected_path"
PLATFORM_UNAVAILABLE = "platform_unavailable"
WORKFLOW_PERMISSION = "workflow_permission"
ANALYSIS_FAILED = "analysis_failed"
PROPOSAL_ABORTED = "proposal_aborted"
TOOL_VIOLATION = "tool_violation"
CI_PENDING = "ci_pending"
CI_INVALID = "ci_invalid"

TERMINATION_REASONS = frozenset({
    SUCCESS, BUDGET_EXHAUSTED, PROTECTED_PATH, PLATFORM_UNAVAILABLE,
    WORKFLOW_PERMISSION, ANALYSIS_FAILED, PROPOSAL_ABORTED, TOOL_VIOLATION,
    CI_PENDING, CI_INVALID,
})

# 受保护控制路径前缀（与 cmd/broker/AGENTS.md 对齐；本地兜底说明，最终以 Broker 拦截为准）
PROTECTED_PREFIXES = (
    ".github/", "CODEOWNERS", "policies/", "tests/smoke/", ".gitleaks", ".trivyignore",
)


@dataclass(frozen=True)
class BudgetConfig:
    """任务级硬性预算上限（PRD FR-02：3 轮 / 6 次构建 / 20 分钟 + Token 限额）。"""

    max_rounds: int = 3
    max_builds: int = 6
    max_wallclock_s: int = 20 * 60
    max_tokens: int = 200_000

    def __post_init__(self) -> None:
        for name, value in (
            ("max_rounds", self.max_rounds),
            ("max_builds", self.max_builds),
            ("max_wallclock_s", self.max_wallclock_s),
            ("max_tokens", self.max_tokens),
        ):
            if not isinstance(value, int) or value <= 0:
                raise ValueError(f"{name} must be a positive integer, got {value!r}")


# to_record 的固定键集：from_record 缺键或出现未知键即拒绝。
RECORD_SCALARS = (
    "phase", "termination", "done", "session_id", "repo", "base_sha", "expected_head_sha", "title",
    "snapshot_id", "rounds_used", "builds_used", "tokens_used", "elapsed_s",
    "trace_emitted", "escalation_detail", "human_todo_md",
)
RECORD_LISTS = ("visited_phases", "build_results", "ci_results", "protected_paths", "wakes")
RECORD_KEYS = frozenset(RECORD_SCALARS + RECORD_LISTS + ("proposal", "context", "trace"))


class StateRecordError(ValueError):
    """会话记录不符合 to_record 的固定形状；状态不被部分重建。"""


@dataclass
class State:
    """编排 Checkpoint 状态：节点相位 + 只读预算账本 + 脱敏上下文/Trace。"""

    phase: str = "analyze"
    session_id: str = ""
    repo: str = ""
    base_sha: str = ""
    expected_head_sha: str = ""
    title: str = ""
    snapshot_id: str = ""

    # 节点产物（payload 不进入 Trace/审计，diff 归 Broker 纯内存 Tree 校验）
    workspace: dict[str, bytes] | None = None  # 仅本轮内存，不进 checkpoint
    analysis: dict | None = None
    proposed_diff: str | None = None
    proposal: ProposalSubmitResult | None = None
    # 固定枚举/摘要记录（不承载正文与认证材料，对齐 Broker 审计元数据规则）
    build_results: list = field(default_factory=list)
    ci_results: list = field(default_factory=list)

    # 唤醒账本：已处理的 ksadk_resume ``delivery_id``（重复投递不再推进状态机）
    wakes: list = field(default_factory=list)

    # 只读预算账本
    rounds_used: int = 0      # 已消耗 CI 自修轮数（ci_read 失败后进入 propose 时 +1）
    builds_used: int = 0      # 已消耗 sandbox.build 次数
    tokens_used: int = 0      # 模型 Token 累计
    started_mono: float = 0.0
    elapsed_s: float = 0.0

    # 模型可见上下文与 Trace（均经 Redactor 脱敏，0 认证材料）
    context: dict = field(default_factory=dict)
    trace: list = field(default_factory=list)
    # 已推送 TraceSink 的事件数（恢复 Checkpoint 时不重复推送既有事件）
    trace_emitted: int = 0
    visited_phases: list = field(default_factory=list)

    # 终止记录
    done: bool = False
    termination: str | None = None
    escalation_detail: str | None = None
    protected_paths: list = field(default_factory=list)
    human_todo_md: str | None = None

    def append_trace(self, event: dict) -> None:
        from agent.graph.sanitize import sanitize

        clean = sanitize(event)
        self.trace.append(clean)

    def to_record(self) -> dict:
        """固定键序的确定性记录（不含 diff 正文与认证材料）。"""
        proposal = None
        if self.proposal is not None:
            proposal = {
                "pr_number": self.proposal.pr_number,
                "head_sha": self.proposal.head_sha,
            }
        return {
            "phase": self.phase,
            "session_id": self.session_id,
            "repo": self.repo,
            "base_sha": self.base_sha,
            "expected_head_sha": self.expected_head_sha,
            "title": self.title,
            "snapshot_id": self.snapshot_id,
            "trace_emitted": self.trace_emitted,
            "termination": self.termination,
            "done": self.done,
            "rounds_used": self.rounds_used,
            "builds_used": self.builds_used,
            "tokens_used": self.tokens_used,
            "elapsed_s": round(self.elapsed_s, 3),
            "visited_phases": list(self.visited_phases),
            "proposal": proposal,
            "build_results": list(self.build_results),
            "ci_results": list(self.ci_results),
            "protected_paths": list(self.protected_paths),
            "wakes": list(self.wakes),
            "escalation_detail": self.escalation_detail,
            "context": self.context,
            "trace": self.trace,
            "human_todo_md": self.human_todo_md,
        }

    @classmethod
    def from_record(cls, record: object) -> "State":
        """由 ``to_record`` 的记录重建 State；缺键、未知键或类型不符即抛错。"""
        if not isinstance(record, dict):
            raise StateRecordError("session record is not a JSON object")
        keys = frozenset(record)
        missing, unknown = sorted(RECORD_KEYS - keys), sorted(keys - RECORD_KEYS)
        if missing or unknown:
            raise StateRecordError(
                f"session record keys mismatch (missing={missing}, unknown={unknown})")
        values = {name: record[name] for name in RECORD_SCALARS}
        types = {
            "phase": str, "session_id": str, "repo": str, "base_sha": str,
            "expected_head_sha": str, "title": str, "snapshot_id": str, "trace_emitted": int,
            "rounds_used": int, "builds_used": int, "tokens_used": int, "elapsed_s": float,
            "done": bool,
        }
        nullable = {"termination": str, "escalation_detail": str, "human_todo_md": str}
        for name, kind in types.items():
            value = values[name]
            if not isinstance(value, kind) or (kind is int and isinstance(value, bool)):
                raise StateRecordError(f"session record field {name} has the wrong type")
        for name, kind in nullable.items():
            if values[name] is not None and not isinstance(values[name], kind):
                raise StateRecordError(f"session record field {name} has the wrong type")
        for name in RECORD_LISTS:
            if not isinstance(record[name], list):
                raise StateRecordError(f"session record field {name} has the wrong type")
        if not isinstance(record["context"], dict) or not isinstance(record["trace"], list):
            raise StateRecordError("session record field context/trace has the wrong type")
        proposal = record["proposal"]
        if proposal is not None:
            if (not isinstance(proposal, dict)
                    or frozenset(proposal) != {"pr_number", "head_sha"}
                    or not isinstance(proposal["pr_number"], int)
                    or isinstance(proposal["pr_number"], bool)
                    or not isinstance(proposal["head_sha"], str)):
                raise StateRecordError("session record field proposal has the wrong shape")
            proposal = ProposalSubmitResult(pr_number=proposal["pr_number"],
                                            head_sha=proposal["head_sha"], summary="")
        return cls(proposal=proposal, context=dict(record["context"]),
                   trace=list(record["trace"]), **values,
                   **{name: list(record[name]) for name in RECORD_LISTS})


__all__ = [
    "SUCCESS", "BUDGET_EXHAUSTED", "PROTECTED_PATH", "PLATFORM_UNAVAILABLE",
    "WORKFLOW_PERMISSION", "ANALYSIS_FAILED", "PROPOSAL_ABORTED", "TOOL_VIOLATION",
    "CI_PENDING", "CI_INVALID", "TERMINATION_REASONS", "PROTECTED_PREFIXES",
    "RECORD_KEYS", "BudgetConfig", "State", "StateRecordError",
]
