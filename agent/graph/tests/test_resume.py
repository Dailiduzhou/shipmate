"""agent.graph.runtime.resume 单元测试：ksadk_resume 准入、ci_self_heal 续跑与预算账本。

WakeRequest 的线形状与 cmd/notifier/wakeclient.go 一致；端口全部注入确定性假件。
"""

from __future__ import annotations

import json
import sys
import unittest

# 包 __init__ 从 sanitize 模块导出了同名函数，子模块对象经 sys.modules 取。
sanitize_module = sys.modules["agent.graph.sanitize"]
from agent.adapters.ports import (
    BuildOutcome,
    CiStatus,
    PolicyProtectedPath,
    ProposalSubmitResult,
)
from agent.graph import (
    BUDGET_EXHAUSTED,
    CI_PENDING,
    SUCCESS,
    BudgetConfig,
    GraphRuntime,
    Ports,
    State,
    StateRecordError,
    WakeRejected,
    register_canaries,
)
from agent.graph.tests.test_graph import (
    BASE_SHA,
    DIFF,
    HEAD_SHA,
    NEW_HEAD_SHA,
    FakeBroker,
    FakeBuilder,
    FakeClock,
    FakeModel,
    FakeSandbox,
    shell_turn,
)

SECOND_HEAD_SHA = "d" * 40
FAILURE = CiStatus(state="failure", head_sha=NEW_HEAD_SHA,
                   diagnostics="pr-checks failed: go test ./...")
PENDING = CiStatus(state="pending", head_sha=NEW_HEAD_SHA)
SUCCESS_CI = CiStatus(state="success", head_sha=NEW_HEAD_SHA)


def wake_for(event=None, **top_level):
    """cmd/notifier 的 WakeRequest：固定 ksadk_resume / ci_self_heal / ci_failure。"""
    request = {
        "session_id": "sess-1",
        "resume": "ksadk_resume",
        "branch": "ci_self_heal",
        "reason": "ci_failure",
        "event": {
            "delivery_id": "d-1",
            "run_id": 511,
            "workflow_id": 7,
            "workflow_path": ".github/workflows/ci.yaml",
            "head_sha": NEW_HEAD_SHA,
            "pr_number": 7,
            "repo_id": 42,
            "repo_full_name": "org/app",
            "conclusion": "failure",
        },
    }
    request["event"].update(event or {})
    request.update(top_level)
    return request


def record_of(state: State) -> str:
    return json.dumps(state.to_record(), sort_keys=True, ensure_ascii=False)


class ScriptedBroker(FakeBroker):
    """ci.read 与 proposal.submit 按脚本依序应答的确定性 Broker 假件。"""

    def __init__(self, heads=None):
        super().__init__()
        self.ci_script: list[CiStatus] = []
        self.heads = list(heads or [NEW_HEAD_SHA])
        self.seen_diagnostics: list[str] = []

    def script(self, *statuses: CiStatus) -> None:
        self.ci_script.extend(statuses)

    def ci_read(self):
        self.ci_calls += 1
        status = self.ci_script.pop(0)
        self.seen_diagnostics.append(status.diagnostics)
        return status

    def proposal_submit(self, base_sha, expected_head_sha, title, diff):
        self.submit_calls.append({
            "base_sha": base_sha, "expected_head_sha": expected_head_sha,
            "title": title, "diff": diff,
        })
        head = self.heads.pop(0) if len(self.heads) > 1 else self.heads[0]
        if self.submit_error is not None:
            raise self.submit_error
        return ProposalSubmitResult(pr_number=7, head_sha=head, summary="managed PR created")


class Rig:
    def __init__(self, *, config=None, heads=None, on_build=None):
        self.traces: list = []
        self.sandbox = FakeSandbox()
        self.model = FakeModel([shell_turn(usage=100) for _ in range(8)])
        self.builder = FakeBuilder([BuildOutcome(ok=True, summary="build ok") for _ in range(8)],
                                  on_build=on_build)
        self.broker = ScriptedBroker(heads)
        self.clock = FakeClock(1000.0)
        self.ports = Ports(model=self.model, sandbox=self.sandbox, builder=self.builder,
                           broker=self.broker, trace=self.traces.append)
        self.runtime = GraphRuntime(self.ports, config=config or BudgetConfig(),
                                   clock=self.clock, skills=("containerize-go-http",))
        self.state = State(session_id="sess-1", repo="student-app", base_sha=BASE_SHA,
                           expected_head_sha=HEAD_SHA, title="containerize demo")

    def suspend(self) -> State:
        """跑到提案已提交、CI pending 挂起。"""
        self.broker.script(PENDING)
        state = self.runtime.run(self.state)
        assert state.termination == CI_PENDING
        return state


class ResumeTest(unittest.TestCase):
    def test_resume_advances_the_ci_self_heal_branch(self):
        rig = Rig()
        state = rig.suspend()
        self.assertTrue(rig.sandbox.destroyed, "a suspended session releases its sandbox")
        rig.broker.script(FAILURE, SUCCESS_CI)

        state = rig.runtime.resume(state, wake_for())

        self.assertEqual(state.termination, SUCCESS)
        self.assertEqual(state.visited_phases, [
            "analyze", "propose", "sandbox_build", "proposal_submit", "ci_read",
            "ci_read", "propose", "sandbox_build", "proposal_submit", "ci_read",
        ])
        self.assertEqual((state.rounds_used, state.builds_used, state.tokens_used), (1, 2, 200))
        self.assertEqual(state.wakes, ["d-1"])
        self.assertIsNone(state.human_todo_md)
        self.assertEqual([e for e in state.trace if e["node"] == "resume"], [{
            "node": "resume", "branch": "ci_self_heal", "delivery_id": "d-1",
            "run_id": 511, "head_sha": NEW_HEAD_SHA,
        }])
        self.assertIn("pr-checks failed", state.context["ci_diagnostics"][0])
        # TraceSink 逐条收到脱敏事件且不重复；两次终止各有一条 finalize
        self.assertEqual(rig.traces, state.trace)
        self.assertEqual([e["node"] for e in state.trace].count("finalize"), 2)
        self.assertEqual(len(rig.broker.submit_calls), 2)
        self.assertEqual(rig.broker.preview, DIFF)
        self.assertIn("Dockerfile", rig.sandbox.files)
        self.assertEqual(rig.broker.submit_calls[1]["expected_head_sha"], NEW_HEAD_SHA)

    def test_rejected_wakes_never_advance_the_state_machine(self):
        rig = Rig()
        state = rig.suspend()
        before, phases, model_calls = record_of(state), list(state.visited_phases), len(rig.model.calls)
        cases = [
            (wake_for(branch="human_approval"), "branch_not_ci_self_heal"),
            (wake_for(branch="approve_production"), "branch_not_ci_self_heal"),
            (wake_for(resume="mcp_approval_response"), "unknown_resume"),
            (wake_for(reason="ci_success"), "reason_not_ci_failure"),
            (wake_for(session_id="sess-other"), "session_mismatch"),
            ("not a mapping", "session_mismatch"),
            (wake_for(event={"delivery_id": "d-9", "head_sha": "0" * 40}), "stale_head_sha"),
            (wake_for(event={"delivery_id": "d-9", "pr_number": 8}), "pr_mismatch"),
            (wake_for(event={"delivery_id": ""}), "malformed_event"),
            (wake_for(event={"delivery_id": 5}), "malformed_event"),
            ({"session_id": "sess-1", "resume": "ksadk_resume", "branch": "ci_self_heal",
              "reason": "ci_failure", "event": {"run_id": 1}}, "malformed_event"),
            (None, "session_mismatch"),
        ]
        for wake, reason in cases:
            with self.subTest(reason=reason):
                with self.assertRaises(WakeRejected) as caught:
                    rig.runtime.resume(state, wake)
                self.assertEqual(caught.exception.reason, reason)
                self.assertEqual(caught.exception.__cause__, None)

        self.assertEqual(record_of(state), before)
        self.assertEqual(state.visited_phases, phases)
        self.assertEqual(len(rig.model.calls), model_calls)
        self.assertEqual(state.termination, CI_PENDING)

    def test_only_a_suspended_session_can_be_woken(self):
        rig = Rig()

        with self.assertRaises(WakeRejected) as caught:
            rig.runtime.resume(State(), wake_for())
        self.assertEqual(caught.exception.reason, "session_not_suspended")

        state = rig.suspend()
        rig.broker.script(SUCCESS_CI)
        state = rig.runtime.resume(state, wake_for())
        self.assertEqual(state.termination, SUCCESS)
        with self.assertRaises(WakeRejected) as caught:
            rig.runtime.resume(state, wake_for(event={"delivery_id": "d-2"}))
        self.assertEqual(caught.exception.reason, "session_not_suspended")

    def test_a_replayed_delivery_never_advances_twice(self):
        rig = Rig(heads=[NEW_HEAD_SHA, SECOND_HEAD_SHA, SECOND_HEAD_SHA])
        state = rig.suspend()
        wake = wake_for()
        rig.broker.script(FAILURE, CiStatus(state="pending", head_sha=SECOND_HEAD_SHA))

        state = rig.runtime.resume(state, wake)   # 自修一轮后再次 pending 挂起

        self.assertEqual(state.termination, CI_PENDING)
        self.assertEqual(state.wakes, ["d-1"])
        self.assertEqual((state.rounds_used, state.builds_used), (1, 2))
        before = record_of(state)

        # 同一 delivery 重放：按唤醒账本拒绝（不因其余字段仍然合法而再推进一次）
        with self.assertRaises(WakeRejected) as caught:
            rig.runtime.resume(state, wake)
        self.assertEqual(caught.exception.reason, "duplicate_delivery")
        self.assertEqual(record_of(state), before)
        self.assertEqual(len(rig.broker.submit_calls), 2)

        # 新 delivery 且匹配会话最新一次提交的 head_sha：再次续跑
        rig.broker.script(CiStatus(state="success", head_sha=SECOND_HEAD_SHA))
        state = rig.runtime.resume(state, wake_for(event={"delivery_id": "d-2",
                                                          "head_sha": SECOND_HEAD_SHA}))
        self.assertEqual(state.termination, SUCCESS)
        self.assertEqual(state.wakes, ["d-1", "d-2"])
        self.assertEqual((state.rounds_used, state.builds_used), (1, 2))
        self.assertEqual(len(rig.broker.submit_calls), 2)

    def test_suspended_waiting_time_is_not_billed_to_the_wall_clock_budget(self):
        rig = Rig(config=BudgetConfig(max_wallclock_s=1200))
        state = rig.suspend()
        rig.clock.value += 6 * 3600   # CI 跑了 6 小时
        rig.broker.script(FAILURE, SUCCESS_CI)

        state = rig.runtime.resume(state, wake_for())

        self.assertEqual(state.termination, SUCCESS)
        self.assertLess(state.elapsed_s, 1200)

    def test_active_time_after_resume_is_still_billed(self):
        armed = {"on": False}

        def slow_build():
            if armed["on"]:
                rig.clock.value += 1300

        rig = Rig(config=BudgetConfig(max_wallclock_s=1200), on_build=slow_build)
        state = rig.suspend()
        armed["on"] = True
        rig.clock.value += 6 * 3600
        rig.broker.script(FAILURE, SUCCESS_CI)

        state = rig.runtime.resume(state, wake_for())

        self.assertEqual(state.termination, BUDGET_EXHAUSTED)
        self.assertIn("墙钟耗时", state.human_todo_md)
        self.assertTrue(rig.sandbox.destroyed)

    def test_budget_ledger_is_carried_over_the_suspension(self):
        rig = Rig(config=BudgetConfig(max_builds=1))   # 首轮已用掉唯一一次构建
        state = rig.suspend()
        rig.broker.script(FAILURE, SUCCESS_CI)

        state = rig.runtime.resume(state, wake_for())

        self.assertEqual(state.termination, BUDGET_EXHAUSTED)
        self.assertEqual((state.builds_used, len(rig.builder.calls)), (1, 1))
        self.assertEqual(len(rig.broker.submit_calls), 1)
        self.assertIn("sandbox.build 次数：`1 / 1`", state.human_todo_md)

        rig = Rig(config=BudgetConfig(max_rounds=1), heads=[NEW_HEAD_SHA, SECOND_HEAD_SHA])
        state = rig.suspend()
        rig.broker.script(FAILURE, CiStatus(state="failure", head_sha=SECOND_HEAD_SHA), SUCCESS_CI)

        state = rig.runtime.resume(state, wake_for())

        self.assertEqual(state.termination, BUDGET_EXHAUSTED)
        self.assertEqual(state.rounds_used, 1)
        self.assertIn("CI 自修轮数：`1 / 1`", state.human_todo_md)

    def test_resume_surfaces_a_protected_path_stop_with_a_fresh_head(self):
        rig = Rig()
        state = rig.suspend()
        rig.broker.script(FAILURE, SUCCESS_CI)
        rig.broker.submit_error = PolicyProtectedPath([".github/workflows/ci.yaml"])

        state = rig.runtime.resume(state, wake_for())

        self.assertEqual(state.termination, "protected_path")
        self.assertEqual(state.protected_paths, [".github/workflows/ci.yaml"])
        self.assertIn("docs/proposals/*.md", state.human_todo_md)
        self.assertTrue(rig.sandbox.destroyed)

    def test_registered_canaries_never_reach_context_record_or_trace(self):
        canary = "canary-7f3a9b1c5d2e4a60"
        self.addCleanup(setattr, sanitize_module, "_REDACTOR", sanitize_module._REDACTOR)
        register_canaries(canary)
        register_canaries(canary)   # 幂等
        self.assertEqual(sanitize_module.scan_hits(f"leak {canary}"), [canary])
        rig = Rig()
        state = rig.suspend()
        rig.broker.script(
            CiStatus(state="failure", head_sha=NEW_HEAD_SHA,
                     diagnostics=f"pr-checks failed: test printed {canary}"),
            SUCCESS_CI)

        state = rig.runtime.resume(state, wake_for())

        self.assertEqual(state.termination, SUCCESS)
        self.assertEqual(rig.broker.seen_diagnostics,
                         ["", f"pr-checks failed: test printed {canary}", ""])
        self.assertNotIn(canary, record_of(state))
        self.assertNotIn(canary, json.dumps(rig.traces))
        self.assertEqual(sanitize_module.scan_hits(record_of(state)), [])
        for messages in rig.model.calls:
            for message in messages:
                self.assertNotIn(canary, message.content)
        self.assertEqual(len(rig.model.calls), 2)


class StateRecordTest(unittest.TestCase):
    """State.to_record → 落盘 → State.from_record：会话可由记录重建并保有上下文。"""

    def suspended(self, rig: Rig) -> State:
        return rig.runtime.run(rig.state)

    def test_a_record_rebuilds_the_state_and_the_session_resumes(self):
        rig = Rig(heads=[HEAD_SHA, NEW_HEAD_SHA, SECOND_HEAD_SHA])
        rig.broker.script(CiStatus(state="failure", head_sha=HEAD_SHA,
                                   diagnostics="pr-checks failed: first round"), PENDING)
        before = self.suspended(rig)
        record = json.loads(json.dumps(before.to_record(), ensure_ascii=False))
        self.assertEqual(record["session_id"], "sess-1")
        self.assertEqual((record["repo"], record["base_sha"], record["expected_head_sha"]),
                         ("student-app", BASE_SHA, before.proposal.head_sha))
        self.assertEqual(record["title"], "containerize demo")
        self.assertEqual(record["trace_emitted"], len(before.trace))

        restored = State.from_record(record)          # 进程重启后由存储里的记录重建

        self.assertEqual(restored.to_record(), before.to_record())
        self.assertIn("pr-checks failed: first round", restored.context["ci_diagnostics"][0])
        self.assertEqual((restored.rounds_used, restored.builds_used, restored.tokens_used),
                         (1, 2, 200))

        rig.broker.script(FAILURE, CiStatus(state="success", head_sha=SECOND_HEAD_SHA))
        final = rig.runtime.resume(restored, wake_for())
        self.assertEqual(rig.broker.submit_calls[-1]["expected_head_sha"], NEW_HEAD_SHA)
        self.assertEqual(final.expected_head_sha, SECOND_HEAD_SHA)

        self.assertEqual(final.termination, SUCCESS)
        self.assertEqual((final.rounds_used, final.builds_used), (2, 3))
        self.assertEqual(len(rig.traces), len(final.trace), "no trace event is emitted twice")
        self.assertEqual(rig.traces, final.trace)

    def test_records_with_missing_unknown_or_mistyped_keys_are_refused(self):
        record = json.loads(json.dumps(State(session_id="sess-1").to_record()))
        good = State.from_record(record)
        self.assertEqual(good.to_record(), record)

        for name in record:
            damaged = {key: value for key, value in record.items() if key != name}
            with self.subTest(missing=name), self.assertRaises(StateRecordError):
                State.from_record(damaged)
        damaged = {**record, "api_key": "sk-leak"}
        with self.assertRaises(StateRecordError):
            State.from_record(damaged)
        for name, value in (("done", "yes"), ("rounds_used", True), ("trace_emitted", 1.5),
                           ("wakes", "d-1"), ("context", []), ("proposal", {"pr_number": 1})):
            with self.subTest(field=name), self.assertRaises(StateRecordError):
                State.from_record({**record, name: value})
        for damaged in (None, [], "record"):
            with self.subTest(damaged=damaged), self.assertRaises(StateRecordError):
                State.from_record(damaged)

    def test_a_record_with_a_proposal_rebuilds_the_managed_pr(self):
        rig = Rig()
        state = rig.suspend()
        restored = State.from_record(json.loads(json.dumps(state.to_record())))
        self.assertEqual((restored.proposal.pr_number, restored.proposal.head_sha), (7, NEW_HEAD_SHA))


if __name__ == "__main__":
    unittest.main()
