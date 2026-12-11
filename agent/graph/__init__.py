"""同舟 Agent 编排图（拓扑 B）：确定性有界预算状态机骨架。

纯标准库实现，不依赖 langgraph/ksadk；平台绑定层由 ``agent/adapters/`` 的
``ShellAdapter`` / ``KsadkModelAdapter`` / ``TraceAdapter`` 注入端口实现，节点函数与
预算账本语义不变。
"""

from .human_todo import escalate, render_human_todo, write_human_todo
from .nodes import FIXED_TOOLS, NODES
from .ports import Ports
from .runtime import WAKE_BRANCH_CI_SELF_HEAL, GraphRuntime, WakeRejected
from .sanitize import register_canaries, sanitize, scan_hits
from .state import (
    BUDGET_EXHAUSTED,
    CI_INVALID,
    CI_PENDING,
    PLATFORM_UNAVAILABLE,
    PROPOSAL_ABORTED,
    PROTECTED_PATH,
    SUCCESS,
    TOOL_VIOLATION,
    WORKFLOW_PERMISSION,
    BudgetConfig,
    State,
    StateRecordError,
)

__all__ = [
    "GraphRuntime", "Ports", "BudgetConfig", "State", "StateRecordError", "NODES",
    "FIXED_TOOLS",
    "WAKE_BRANCH_CI_SELF_HEAL", "WakeRejected",
    "escalate", "render_human_todo", "write_human_todo",
    "register_canaries", "sanitize", "scan_hits",
    "SUCCESS", "BUDGET_EXHAUSTED", "PROTECTED_PATH", "PLATFORM_UNAVAILABLE",
    "WORKFLOW_PERMISSION", "PROPOSAL_ABORTED", "TOOL_VIOLATION", "CI_PENDING",
    "CI_INVALID",
]
