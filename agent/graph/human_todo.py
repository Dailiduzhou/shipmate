"""止损升级：结构化人工待办 ``human-todo.md`` 渲染与状态终止原语。"""

from __future__ import annotations

from agent.graph.state import BudgetConfig, State


def escalate(state: State, reason: str, detail: str | None = None,
             protected_paths: list[str] | None = None) -> State:
    """Fail-Closed 终止：置 done 与终止原因；预算/Trace/销毁由运行时统一收尾。"""
    state.done = True
    state.termination = reason
    if detail is not None:
        state.escalation_detail = detail
    if protected_paths is not None:
        state.protected_paths = list(protected_paths)
    return state


def render_human_todo(state: State, config: BudgetConfig) -> str:
    """确定性渲染结构化人工待办（同一状态 → 同一字节输出）。"""
    reason = state.termination or "unknown"
    detail = state.escalation_detail or "无附加详情"
    protected = list(state.protected_paths)
    lines = [
        "# human-todo — 任务终止与人工待办",
        "",
        f"## 会话",
        f"- session_id：`{state.session_id}`",
        f"- 终止原因：`{reason}`",
        "",
        "## 预算账本（只读，模型不可修改）",
        f"- CI 自修轮数：`{state.rounds_used} / {config.max_rounds}`",
        f"- sandbox.build 次数：`{state.builds_used} / {config.max_builds}`",
        f"- 墙钟耗时：`{state.elapsed_s:.1f}s / {config.max_wallclock_s}s`",
        f"- 模型 Token：`{state.tokens_used} / {config.max_tokens}`",
        "",
        "## 终止详情",
        detail,
        "",
        "## 建议处置",
        "- 立即吊销本会话 `session_token`；沙箱与临时令牌/日志残留已销毁清理。",
    ]
    if protected:
        joined = "`, `".join(protected)
        lines.append(
            f"- 受保护控制路径的修改建议仅写入 `docs/proposals/*.md`：`{joined}`。"
        )
    if reason == "workflow_permission":
        lines.append("- Workflow 权限报错：由人工在受保护路径调整后重新发起新会话。")
    lines.append("- 核对上述账本与详情后，人工决策是否重新派发会话。")
    return "\n".join(lines) + "\n"


def write_human_todo(path: str, text: str) -> None:
    """落盘 human-todo（UTF-8）。"""
    with open(path, "w", encoding="utf-8") as fh:
        fh.write(text)


__all__ = ["escalate", "render_human_todo", "write_human_todo"]
