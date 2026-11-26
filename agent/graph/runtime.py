"""有界预算的确定性编排运行时（LangGraph 拓扑 B 骨架）。

状态机以确定性循环驱动 ``NODES``：每节点执行前/后校验硬性预算账本
（3 轮自修 / 6 次构建 / 20 分钟 / Token 上限），任一超限立即 Fail-Closed
终止并输出结构化 ``human-todo.md``；受保护路径拦截（Broker 前置）错误透传。
"""

from __future__ import annotations

import time
from typing import Callable, Sequence

from agent.graph.human_todo import escalate, render_human_todo
from agent.graph.nodes import (
    NODES,
    PHASE_PROPOSE,
    PHASE_SANDBOX_BUILD,
)
from agent.graph.ports import Ports
from agent.graph.state import (
    BUDGET_EXHAUSTED,
    SUCCESS,
    BudgetConfig,
    State,
)


class GraphRuntime:
    """确定性编排运行时：同一输入 + 确定性端口假件 → 同一输出（含 Trace 与 human-todo）。"""

    def __init__(
        self,
        ports: Ports,
        config: BudgetConfig | None = None,
        clock: Callable[[], float] = time.monotonic,
        skills: Sequence[str] = (),
    ) -> None:
        self.ports = ports
        self.config = config or BudgetConfig()
        self.clock = clock
        self._skills = tuple(skills)
        self._sandbox_destroyed = False

    def run(self, state: State | None = None) -> State:
        """执行状态机直至终止；返回最终 Checkpoint 状态（含 human-todo 与 Trace）。"""
        state = state or State()
        state.started_mono = self.clock()
        state.context["skills"] = list(self._skills)
        emitted = 0
        while not state.done:
            reason = self._budget_reason(state)
            if reason is not None:
                escalate(state, BUDGET_EXHAUSTED, detail=f"预算上限触发：{reason}")
                break
            state.visited_phases.append(state.phase)
            state = NODES[state.phase](state, self.ports, self.config)
            emitted = self._emit_pending(state, emitted)
            state.elapsed_s = self.clock() - state.started_mono
            if state.done:
                break
            reason = self._budget_reason(state)
            if reason is not None:
                escalate(state, BUDGET_EXHAUSTED, detail=f"预算上限触发：{reason}")
                break
        self._finalize(state)
        self._emit_pending(state, emitted)
        return state

    def _emit_pending(self, state: State, emitted: int) -> int:
        """把新产生的脱敏事件推给 TraceSink；返回已推送条数（幂等，不重复发送）。"""
        while emitted < len(state.trace):
            self.ports.trace(state.trace[emitted])
            emitted += 1
        return emitted

    def _budget_reason(self, state: State) -> str | None:
        """返回触发终止的预算项描述；None 表示账本允许继续。"""
        elapsed = self.clock() - state.started_mono
        if elapsed > self.config.max_wallclock_s:
            return (f"墙钟耗时 {elapsed:.1f}s 超过上限 {self.config.max_wallclock_s}s")
        if state.tokens_used > self.config.max_tokens:
            return f"模型 Token {state.tokens_used} 超过上限 {self.config.max_tokens}"
        if state.phase == PHASE_PROPOSE and state.rounds_used >= self.config.max_rounds:
            return f"CI 自修轮数 {state.rounds_used} 达到上限 {self.config.max_rounds}"
        if state.phase == PHASE_SANDBOX_BUILD and state.builds_used >= self.config.max_builds:
            return f"sandbox.build 次数 {state.builds_used} 达到上限 {self.config.max_builds}"
        return None

    def _finalize(self, state: State) -> None:
        state.elapsed_s = self.clock() - state.started_mono
        if state.termination == SUCCESS:
            state.append_trace({
                "node": "finalize",
                "termination": SUCCESS,
                "sandbox_destroyed": False,
            })
            return
        if state.termination is not None:
            if not self._sandbox_destroyed:
                self.ports.sandbox.destroy()
                self._sandbox_destroyed = True
            state.append_trace({
                "node": "finalize",
                "termination": state.termination,
                "sandbox_destroyed": True,
            })
            state.human_todo_md = render_human_todo(state, self.config)


__all__ = ["GraphRuntime"]
