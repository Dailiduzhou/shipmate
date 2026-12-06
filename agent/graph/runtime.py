"""有界预算的确定性编排运行时（LangGraph 拓扑 B 骨架）。

状态机以确定性循环驱动 ``NODES``：每节点执行前/后校验硬性预算账本
（3 轮自修 / 6 次构建 / 20 分钟 / Token 上限），任一超限立即 Fail-Closed
终止并输出结构化 ``human-todo.md``；受保护路径拦截（Broker 前置）错误透传。

唤醒：CI pending 挂起的会话由 ``cmd/notifier`` 验签匹配最新 ``head_sha`` 后经同
``session_id`` / ``ksadk_resume`` 唤醒；``resume`` 校验 WakeRequest 后从 ci_self_heal
分支续跑，不符合契约的唤醒被拒且不推进状态机。
"""

from __future__ import annotations

import time
from typing import Any, Callable, Mapping, Sequence

from agent.graph.human_todo import escalate, render_human_todo
from agent.graph.nodes import (
    NODES,
    PHASE_CI_READ,
    PHASE_PROPOSE,
    PHASE_SANDBOX_BUILD,
)
from agent.graph.ports import Ports
from agent.graph.state import (
    BUDGET_EXHAUSTED,
    CI_PENDING,
    SUCCESS,
    BudgetConfig,
    State,
)

# 与 cmd/notifier/wakeclient.go 的 WakeRequest 常量一致。
WAKE_RESUME = "ksadk_resume"
WAKE_BRANCH_CI_SELF_HEAL = "ci_self_heal"   # notifier 唯一可写发的恢复分支
WAKE_REASON_CI_FAILURE = "ci_failure"


class WakeRejected(ValueError):
    """唤醒请求不符合恢复契约（Fail-Closed：状态机不推进）。

    ``reason``：``session_not_suspended`` | ``session_mismatch`` | ``unknown_resume`` |
    ``branch_not_ci_self_heal`` | ``reason_not_ci_failure`` | ``malformed_event`` |
    ``duplicate_delivery`` | ``stale_head_sha`` | ``pr_mismatch``
    """

    def __init__(self, reason: str):
        super().__init__(f"wake rejected: {reason}")
        self.reason = reason


def _admit_wake(state: State, wake: Mapping[str, Any]) -> dict[str, Any]:
    """返回可准入的事件元数据；任一不符即抛 WakeRejected，不改动状态。"""
    proposal = state.proposal
    if state.termination != CI_PENDING or proposal is None:
        raise WakeRejected("session_not_suspended")
    if not isinstance(wake, Mapping) or wake.get("session_id") != state.session_id:
        raise WakeRejected("session_mismatch")
    if wake.get("resume") != WAKE_RESUME:
        raise WakeRejected("unknown_resume")
    if wake.get("branch") != WAKE_BRANCH_CI_SELF_HEAL:
        # 语义隔离（cmd/notifier/AGENTS.md §二.3）：CI 事件只能触发 ci_self_heal，
        # 协议上严禁映射为人工审批通过信号。
        raise WakeRejected("branch_not_ci_self_heal")
    if wake.get("reason") != WAKE_REASON_CI_FAILURE:
        raise WakeRejected("reason_not_ci_failure")
    event = wake.get("event")
    delivery_id = event.get("delivery_id") if isinstance(event, Mapping) else None
    if not isinstance(delivery_id, str) or not delivery_id:
        raise WakeRejected("malformed_event")
    if delivery_id in state.wakes:
        raise WakeRejected("duplicate_delivery")
    # 必须匹配会话最新一次提交（最新 PR）的 head_sha 与 PR 号。
    if event.get("head_sha") != proposal.head_sha:
        raise WakeRejected("stale_head_sha")
    if event.get("pr_number") != proposal.pr_number:
        raise WakeRejected("pr_mismatch")
    return {"delivery_id": delivery_id, "run_id": event.get("run_id"),
            "head_sha": proposal.head_sha}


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
        self._sandbox_destroyed = False
        return self._finish(state)

    def resume(self, state: State, wake: Mapping[str, Any]) -> State:
        """由 ``cmd/notifier`` 的 ksadk_resume 唤醒：校验 WakeRequest 后从 ci_self_heal 续跑。

        仅 ``ci_pending`` 挂起的会话可被唤醒；``WakeRejected`` 时状态不变。
        """
        event = _admit_wake(state, wake)
        state.wakes.append(event["delivery_id"])
        state.done = False
        state.termination = None
        state.escalation_detail = None
        state.human_todo_md = None
        state.phase = PHASE_CI_READ
        # 挂起等待 CI 的墙钟不计入预算：累计耗时沿用挂起前的活跃值。
        state.started_mono = self.clock() - state.elapsed_s
        self._sandbox_destroyed = False
        state.append_trace({"node": "resume", "branch": WAKE_BRANCH_CI_SELF_HEAL, **event})
        self._emit_pending(state)
        return self._finish(state)

    def _finish(self, state: State) -> State:
        """驱动状态机直至终止并统一收尾（``run`` 与 ``resume`` 共用）。"""
        while not state.done:
            reason = self._budget_reason(state)
            if reason is not None:
                escalate(state, BUDGET_EXHAUSTED, detail=f"预算上限触发：{reason}")
                break
            state.visited_phases.append(state.phase)
            state = NODES[state.phase](state, self.ports, self.config)
            self._emit_pending(state)
            state.elapsed_s = self.clock() - state.started_mono
            if state.done:
                break
            reason = self._budget_reason(state)
            if reason is not None:
                escalate(state, BUDGET_EXHAUSTED, detail=f"预算上限触发：{reason}")
                break
        self._finalize(state)
        self._emit_pending(state)
        return state

    def _emit_pending(self, state: State) -> None:
        """把尚未推送的脱敏事件按序推给 TraceSink（幂等，不重复发送）。"""
        while state.trace_emitted < len(state.trace):
            self.ports.trace(state.trace[state.trace_emitted])
            state.trace_emitted += 1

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


__all__ = ["WAKE_BRANCH_CI_SELF_HEAL", "WAKE_REASON_CI_FAILURE", "WAKE_RESUME",
           "GraphRuntime", "WakeRejected"]
