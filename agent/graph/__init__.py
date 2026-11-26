"""同舟 Agent 编排图（拓扑 B）：确定性有界预算状态机骨架。

纯标准库实现，不依赖 langgraph/ksadk；生产接入星源 AgentEngine 时由平台绑定层
注入 ``agent/adapters/ports.py`` 的端口实现（见节点与运行时 docstring 映射说明）。
"""

from .human_todo import escalate, render_human_todo, write_human_todo
from .nodes import FIXED_TOOLS, NODES
from .ports import Ports
from .runtime import GraphRuntime
from .sanitize import sanitize, scan_hits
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
)

__all__ = [
    "GraphRuntime", "Ports", "BudgetConfig", "State", "NODES", "FIXED_TOOLS",
    "escalate", "render_human_todo", "write_human_todo", "sanitize", "scan_hits",
    "SUCCESS", "BUDGET_EXHAUSTED", "PROTECTED_PATH", "PLATFORM_UNAVAILABLE",
    "WORKFLOW_PERMISSION", "PROPOSAL_ABORTED", "TOOL_VIOLATION", "CI_PENDING",
    "CI_INVALID",
]
