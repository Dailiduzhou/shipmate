"""agent.graph 编排图离线单元测试（确定性、预算硬上限、受保护路径透传、零认证材料）。

全部使用注入的确定性假件（FakeModel/FakeSandbox/FakeBuilder/FakeBroker/FakeClock），
不访问网络、不启动容器、不引入第三方依赖。
"""

from __future__ import annotations

import inspect
import json
import unittest
from unittest import mock

from agent.adapters.ports import (
    BrokerClient,
    BuildExecutor,
    BuildOutcome,
    CiStatus,
    ExecResult,
    ModelClient,
    ModelTurn,
    PatchRejected,
    PolicyProtectedPath,
    ProposalSubmitResult,
    SandboxProvider,
    ToolCall,
)
from agent.analyzer import analyze_files
from agent.graph import (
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
    GraphRuntime,
    Ports,
    State,
    scan_hits,
    write_human_todo,
)
from agent.graph.human_todo import render_human_todo
from agent.graph.nodes import MAX_PROPOSE_STEPS, MAX_READ_FILE_CHARS, _diagnose_diff

DIFF = (
    "diff --git a/Dockerfile b/Dockerfile\n"
    "new file mode 100644\n"
    "--- /dev/null\n"
    "+++ b/Dockerfile\n"
    "@@ -0,0 +1,3 @@\n"
    "+FROM golang:1.23 AS build\n"
    "+FROM gcr.io/distroless/static\n"
    "+COPY --from=build /app /app\n"
)

BASE_SHA = "a" * 40
HEAD_SHA = "b" * 40
NEW_HEAD_SHA = "c" * 40


# ---- 确定性假件 ----

class FakeModel:
    def __init__(self, turns):
        self._turns = list(turns)
        self.calls = []

    def complete(self, messages, tools):
        self.calls.append(tuple(messages))
        if not self._turns:
            raise AssertionError("unexpected extra model call: budget ledger let the graph run too far")
        return self._turns.pop(0)


class FakeSandbox:
    def __init__(self, snapshot_id="snap-0001"):
        self.files: dict[str, str] = {}
        self.snapshot_id = snapshot_id
        self.replacements = []
        self.snapshots = 0
        self.destroyed = False
        self.executed: list[list[str]] = []

    def exec_command(self, argv, timeout_s, max_output_bytes):
        self.executed.append(list(argv))
        return ExecResult(exit_code=0, stdout="", truncated=False)

    def read_file(self, rel_path):
        return self.files.get(rel_path)

    def write_file(self, rel_path, content):
        self.files[rel_path] = content

    def list_files(self, rel_path="."):
        return sorted(self.files)

    def replace_workspace(self, files):
        self.replacements.append(files)
        self.files = {name: content.decode() for name, content in files.items()}
        self.destroyed = False

    def export_snapshot(self):
        self.snapshots += 1
        return self.snapshot_id

    def destroy(self):
        self.destroyed = True


class FakeBuilder:
    def __init__(self, outcomes, on_build=None):
        self._outcomes = list(outcomes)
        self.calls = []
        self._on_build = on_build

    def build(self, snapshot_id, preset, timeout_s):
        self.calls.append((snapshot_id, preset, timeout_s))
        if self._on_build is not None:
            self._on_build()
        if not self._outcomes:
            raise AssertionError("unexpected extra build: budget ledger let the graph run too far")
        return self._outcomes.pop(0)


class FakeBroker:
    def __init__(self, files=None, submit_result=None, submit_error=None,
                 ci=None, read_error=None, preview_errors=()):
        self.files = files if files is not None else REPO_FILES
        self.submit_result = submit_result or ProposalSubmitResult(
            pr_number=7, head_sha=NEW_HEAD_SHA, summary="managed PR created")
        self.submit_error = submit_error
        self._ci = ci if ci is not None else [CiStatus(state="success", head_sha=NEW_HEAD_SHA)]
        self.read_error = read_error
        self.preview_errors = list(preview_errors)
        self.preview_calls = []
        self.read_calls = 0
        self.submit_calls = []
        self.ci_calls = 0
        self.sandbox_build_calls = 0

    def workspace(self, diff):
        files = self.repo_read([])
        if diff:
            self.preview_calls.append(diff)
            if self.preview_errors:
                raise self.preview_errors.pop(0)
            self.preview = diff
            files["Dockerfile"] = b"FROM golang:1.23 AS build\n"
        return files

    def repo_read(self, paths):
        self.read_calls += 1
        if self.read_error is not None:
            raise self.read_error
        return dict(self.files)

    def sandbox_build(self, snapshot_id, preset):
        # 生产由平台绑定层映射到注入的 BuildExecutor；图内不直接调用该动作。
        self.sandbox_build_calls += 1
        raise NotImplementedError("sandbox.build is delegated to the BuildExecutor port")

    def proposal_submit(self, base_sha, expected_head_sha, title, diff):
        self.submit_calls.append({
            "base_sha": base_sha,
            "expected_head_sha": expected_head_sha,
            "title": title,
            "diff": diff,
        })
        if self.submit_error is not None:
            raise self.submit_error
        return self.submit_result

    def ci_read(self):
        self.ci_calls += 1
        if callable(self._ci):
            return self._ci()
        return self._ci.pop(0)


class FakeClock:
    def __init__(self, value=1000.0):
        self.value = float(value)

    def __call__(self):
        return self.value


REPO_FILES = {
    "go.mod": b"module example.com/demo\n\ngo 1.23\n",
    "main.go": b"package main\n\nfunc main() {}\n",
}


def shell_turn(usage=120, *, diff=DIFF):
    return ModelTurn(tool_calls=(ToolCall(name="shell", arguments={"unified_diff": diff}),),
                     usage_tokens=usage)


def read_turn(*paths, usage=30):
    """一步模型输出：只发起 broker_call 的 repo.read，等待文件内容回传。"""
    arguments = {"action": "repo.read"}
    if paths:
        arguments["paths"] = list(paths)
    return ModelTurn(tool_calls=(ToolCall(name="broker_call", arguments=arguments),),
                     usage_tokens=usage)


def scenario(model_turns, build_outcomes, *, files=None, submit_result=None,
             submit_error=None, ci=None, read_error=None, config=None, clock=None,
             skills=("containerize-go-http",), on_build=None, preview_errors=(), context=None):
    """装配固定场景并运行一次；返回 (state, ports, sandbox, traces)。"""
    traces: list = []
    sandbox = FakeSandbox()
    model = FakeModel(model_turns)
    builder = FakeBuilder(build_outcomes, on_build=on_build)
    broker = FakeBroker(files=files, submit_result=submit_result, submit_error=submit_error,
                        ci=ci, read_error=read_error, preview_errors=preview_errors)
    ports = Ports(model=model, sandbox=sandbox, builder=builder, broker=broker,
                  trace=lambda event: traces.append(event))
    state = State(session_id="sess-1", repo="student-app", base_sha=BASE_SHA,
                  expected_head_sha=HEAD_SHA, title="containerize demo", context=dict(context or {}))
    runtime = GraphRuntime(ports, config=config or BudgetConfig(),
                           clock=clock or FakeClock(), skills=skills)
    return runtime.run(state), ports, sandbox, traces


class NormalProgressionTest(unittest.TestCase):
    def test_task_preset_is_used_for_every_build_attempt(self):
        state, ports, _, _ = scenario(
            [shell_turn(), shell_turn()],
            [BuildOutcome(ok=False, summary="retry"), BuildOutcome(ok=True, summary="ok")],
            context={"build_preset": "web-generic"})
        self.assertEqual(state.termination, SUCCESS)
        self.assertEqual(ports.builder.calls, [(state.snapshot_id, "web-generic", 900)] * 2)

    def test_auto_skills_follow_analyzer_order_and_reach_the_prompt(self):
        python = {"app.py": b"from flask import Flask\n"}
        node = {"package.json": b'{"dependencies":{"express":"5"}}', "main.ts": b"import 'express'"}
        for files, expected in (
            (python, ["containerize-python-web"]),
            (node, ["containerize-node-web"]),
            ({**node, **python}, ["containerize-node-web", "containerize-python-web"]),
            ({"README.md": b"demo"}, ["containerize-go-http"]),
        ):
            with self.subTest(files=list(files)):
                state, ports, _, _ = scenario([shell_turn()], [BuildOutcome(ok=True, summary="ok")],
                                               files=files, context={"auto_skills": True})
                self.assertEqual(state.termination, SUCCESS)
                self.assertEqual(state.context["skills"], expected + ["fix-ci-failure"])
                for skill in state.context["skills"]:
                    self.assertIn(skill, ports.model.calls[0][0].content)

    def test_explicit_skills_are_preserved_without_auto_selection(self):
        state, ports, _, _ = scenario([shell_turn()], [BuildOutcome(ok=True, summary="ok")],
                                      files={"main.py": b"import http.server\n"},
                                      skills=("containerize-go-http",))
        self.assertEqual(state.context["skills"], ["containerize-go-http"])
        self.assertNotIn("containerize-python-web", ports.model.calls[0][0].content)

    def test_node_aliases_select_one_skill(self):
        for stack in (["node"], ["javascript"], ["typescript"], ["nodejs", "typescript", "javascript"]):
            analysis = {**analyze_files(REPO_FILES), "language_stack": stack}
            with self.subTest(stack=stack), mock.patch("agent.graph.nodes.analyze_files", return_value=analysis):
                state, _, _, _ = scenario([shell_turn()], [BuildOutcome(ok=True, summary="ok")],
                                          context={"auto_skills": True})
                self.assertEqual(state.context["skills"], ["containerize-node-web", "fix-ci-failure"])

    def test_success_walks_every_phase_once(self):
        state, ports, sandbox, traces = scenario([shell_turn()], [BuildOutcome(ok=True, summary="build ok")])

        self.assertEqual(state.termination, SUCCESS)
        self.assertEqual(state.visited_phases,
                         ["analyze", "propose", "sandbox_build", "proposal_submit", "ci_read"])
        self.assertEqual((state.rounds_used, state.builds_used, state.tokens_used), (0, 1, 120))
        self.assertIsNone(state.human_todo_md)
        self.assertFalse(sandbox.destroyed, "success must keep the sandbox")

        # 分析走真实确定性分析器（键名与结构，不含文件正文）
        self.assertEqual(state.analysis["language_stack"], ["go"])
        self.assertEqual(state.context["repo_files_count"], 2)
        self.assertEqual(state.context["skills"], ["containerize-go-http"])
        self.assertIn("language_stack", state.context["analysis"])

        # 提案 diff 预演后冻结源码快照，构建消费同一 snapshot_id
        self.assertEqual(ports.broker.preview, DIFF)
        self.assertIn("Dockerfile", sandbox.files)
        self.assertEqual(sandbox.snapshots, 1)
        self.assertEqual(ports.builder.calls[0][0], sandbox.snapshot_id)
        self.assertEqual(state.snapshot_id, sandbox.snapshot_id)

        # Broker 收到会话绑定的 base/head 与 diff（错误透传通道）
        self.assertEqual(ports.broker.submit_calls[0]["base_sha"], BASE_SHA)
        self.assertEqual(ports.broker.submit_calls[0]["expected_head_sha"], HEAD_SHA)
        self.assertEqual(ports.broker.submit_calls[0]["diff"], DIFF)
        self.assertEqual(state.proposal.pr_number, 7)

        # TraceSink 收到的正是脱敏后的同一事件流
        self.assertEqual(traces, state.trace)
        self.assertEqual([e["node"] for e in state.trace],
                         ["analyze", "propose", "sandbox_build", "proposal_submit",
                          "ci_read", "finalize"])


class BudgetLedgerTest(unittest.TestCase):
    def test_build_budget_exhaustion_escalates_with_human_todo(self):
        config = BudgetConfig(max_builds=6)
        state, ports, sandbox, _ = scenario(
            [shell_turn(usage=10) for _ in range(6)],
            [BuildOutcome(ok=False, summary="compile error: main.go:3") for _ in range(6)],
            config=config,
        )

        self.assertEqual(state.termination, BUDGET_EXHAUSTED)
        self.assertEqual(state.builds_used, 6)
        self.assertEqual(state.rounds_used, 0)
        self.assertEqual(ports.builder.calls.__len__(), 6)
        self.assertEqual(ports.broker.submit_calls, [])
        self.assertEqual(state.visited_phases, ["analyze"] + ["propose", "sandbox_build"] * 6)
        self.assertTrue(sandbox.destroyed)
        self.assertIn("sandbox.build 次数：`6 / 6`", state.human_todo_md)
        self.assertIn("`budget_exhausted`", state.human_todo_md)

    def test_build_retry_uses_the_task_and_compiler_diagnostic(self):
        state, ports, sandbox, _ = scenario(
            [shell_turn(), shell_turn()],
            [BuildOutcome(ok=False, summary="missing handler"), BuildOutcome(ok=True, summary="ok")])
        self.assertEqual(state.termination, SUCCESS)
        self.assertIn(state.title, ports.model.calls[0][1].content)
        self.assertIn("missing handler", ports.model.calls[1][1].content)
        self.assertEqual(ports.builder.calls[0][1], "student-app")
        self.assertNotIn("proposal.diff", sandbox.files)
        self.assertEqual(sandbox.files["main.go"], REPO_FILES["main.go"].decode())

    def test_ci_round_budget_exhaustion(self):
        config = BudgetConfig(max_rounds=3, max_builds=6)
        failures = [CiStatus(state="failure", head_sha=NEW_HEAD_SHA,
                             diagnostics="pr-checks failed: go test ./...") for _ in range(4)]
        state, ports, sandbox, _ = scenario(
            [shell_turn() for _ in range(4)],
            [BuildOutcome(ok=True, summary="ok") for _ in range(4)],
            ci=failures, config=config,
        )

        self.assertEqual(state.termination, BUDGET_EXHAUSTED)
        self.assertEqual(state.rounds_used, 3)
        self.assertEqual(state.builds_used, 4)
        self.assertEqual(len(ports.broker.submit_calls), 4)
        self.assertEqual(ports.broker.ci_calls, 4)
        self.assertEqual(len(state.ci_results), 4)
        self.assertTrue(sandbox.destroyed)
        self.assertIn("CI 自修轮数：`3 / 3`", state.human_todo_md)
        self.assertEqual(len(state.context["ci_diagnostics"]), 4)

    def test_wallclock_budget_exhaustion_blocks_next_dispatch(self):
        clock = FakeClock(1000.0)

        def slow_build():
            clock.value += 1300.0  # 超过 20 分钟上限

        config = BudgetConfig(max_wallclock_s=1200)
        state, ports, sandbox, _ = scenario(
            [shell_turn()],
            [BuildOutcome(ok=True, summary="ok")],
            config=config, clock=clock, on_build=slow_build,
        )

        self.assertEqual(state.termination, BUDGET_EXHAUSTED)
        self.assertGreater(state.elapsed_s, 1200)
        self.assertEqual(ports.broker.submit_calls, [])
        self.assertEqual(state.visited_phases, ["analyze", "propose", "sandbox_build"])
        self.assertTrue(sandbox.destroyed)
        self.assertIn("墙钟耗时", state.human_todo_md)

    def test_token_budget_exhaustion(self):
        config = BudgetConfig(max_tokens=1000)
        state, ports, _, _ = scenario([shell_turn(usage=5000)], [], config=config)

        self.assertEqual(state.termination, BUDGET_EXHAUSTED)
        self.assertEqual(state.tokens_used, 5000)
        self.assertEqual(state.builds_used, 0)
        self.assertEqual(ports.builder.calls, [])
        self.assertIn("模型 Token：`5000 / 1000`", state.human_todo_md)


class FailurePassthroughTest(unittest.TestCase):
    def test_protected_path_error_is_passed_through_and_escalated(self):
        exc = PolicyProtectedPath([
            ".github/workflows/ci.yaml",
            "CODEOWNERS",
        ])
        state, ports, sandbox, _ = scenario(
            [shell_turn()], [BuildOutcome(ok=True, summary="ok")], submit_error=exc,
        )

        self.assertEqual(state.termination, PROTECTED_PATH)
        self.assertEqual(state.protected_paths, [".github/workflows/ci.yaml", "CODEOWNERS"])
        self.assertIn("docs/proposals/*.md", state.escalation_detail)
        self.assertEqual(len(ports.broker.submit_calls), 1)
        self.assertEqual(ports.broker.submit_calls[0]["diff"], DIFF)
        self.assertTrue(sandbox.destroyed)
        self.assertIn("`CODEOWNERS`", state.human_todo_md)
        self.assertIn("ERR_POLICY_PROTECTED_PATH", state.escalation_detail)

    def test_platform_failure_from_broker_submit(self):
        state, _, sandbox, _ = scenario(
            [shell_turn()], [BuildOutcome(ok=True, summary="ok")],
            submit_error=RuntimeError("Broker request rejected (HTTP 503)"),
        )
        self.assertEqual(state.termination, PLATFORM_UNAVAILABLE)
        self.assertIn("HTTP 503", state.escalation_detail)
        self.assertTrue(sandbox.destroyed)

    def test_platform_failure_from_repo_read(self):
        state, ports, _, _ = scenario(
            [], [], read_error=RuntimeError("broker unreachable"),
        )
        self.assertEqual(state.termination, PLATFORM_UNAVAILABLE)
        self.assertEqual(ports.builder.calls, [])
        self.assertEqual(state.visited_phases, ["analyze"])

    def test_workflow_permission_error_stops_self_heal(self):
        state, ports, _, _ = scenario(
            [shell_turn()],
            [BuildOutcome(ok=False, summary="workflow scope", error_kind="workflow_permission")],
        )
        self.assertEqual(state.termination, WORKFLOW_PERMISSION)
        self.assertEqual(state.builds_used, 1)
        self.assertEqual(ports.broker.submit_calls, [])

    def test_unknown_tool_is_rejected(self):
        turn = ModelTurn(tool_calls=(ToolCall(name="write_file", arguments={}),), usage_tokens=10)
        state, ports, _, _ = scenario([turn], [])
        self.assertEqual(state.termination, TOOL_VIOLATION)
        self.assertEqual(ports.builder.calls, [])

    def test_stale_ci_result_never_completes_or_repairs(self):
        for outcome in ("success", "failure", "pending"):
            state, ports, _, _ = scenario(
                [shell_turn()], [BuildOutcome(ok=True, summary="ok")],
                ci=[CiStatus(state=outcome, head_sha=BASE_SHA)])
            self.assertEqual(state.termination, CI_INVALID)
            self.assertEqual(len(ports.model.calls), 1)
            self.assertEqual(state.rounds_used, 0)

    def test_ci_pending_hands_off_to_notifier_wake(self):
        state, _, _, _ = scenario(
            [shell_turn()], [BuildOutcome(ok=True, summary="ok")],
            ci=[CiStatus(state="pending", head_sha=NEW_HEAD_SHA)],
        )
        self.assertEqual(state.termination, CI_PENDING)
        self.assertIn("ksadk_resume", state.escalation_detail)


class DeterminismTest(unittest.TestCase):
    def _budget_run(self):
        config = BudgetConfig(max_builds=2)
        state, _, _, _ = scenario(
            [shell_turn(usage=10), shell_turn(usage=10)],
            [BuildOutcome(ok=False, summary="boom"), BuildOutcome(ok=False, summary="boom")],
            config=config,
        )
        return state

    def test_same_input_same_output(self):
        first, second = self._budget_run(), self._budget_run()
        record1 = json.dumps(first.to_record(), sort_keys=True, ensure_ascii=False)
        record2 = json.dumps(second.to_record(), sort_keys=True, ensure_ascii=False)
        self.assertEqual(record1, record2)
        self.assertEqual(first.human_todo_md, second.human_todo_md)
        self.assertEqual(first.trace, second.trace)

    def test_record_excludes_diff_payload(self):
        record = json.dumps(self._budget_run().to_record(), sort_keys=True, ensure_ascii=False)
        self.assertNotIn("FROM golang:1.23 AS build", record, "diff 正文不得进入 Checkpoint/Trace")
        self.assertNotIn("unified_diff", record)


class ZeroAuthMaterialTest(unittest.TestCase):
    def test_context_trace_and_human_todo_are_redacted(self):
        files = {
            "go.mod": b"module example.com/demo\n\ngo 1.23\n",
            "main.go": b"package main\n\nfunc main() {}\n",
            "README.md": b"demo token ghp_0123456789abcdefghijklmn\n",
        }
        failing_ci = [
            CiStatus(state="failure", head_sha=NEW_HEAD_SHA,
                     diagnostics="panic: AKIAABCDEFGHIJKLMNOP password hunter2secretvalue")
            for _ in range(4)
        ]
        state, ports, sandbox, traces = scenario(
            [shell_turn() for _ in range(5)],
            [BuildOutcome(ok=False, summary="build failed: Authorization: Bearer abcdefghijklmnopqrstuvwx"),
             BuildOutcome(ok=True, summary="ok"),
             BuildOutcome(ok=True, summary="ok"),
             BuildOutcome(ok=True, summary="ok"),
             BuildOutcome(ok=True, summary="ok")],
            files=files, ci=failing_ci,
            config=BudgetConfig(max_rounds=3, max_builds=6),
        )

        self.assertEqual(state.termination, BUDGET_EXHAUSTED)
        self.assertEqual(scan_hits(state.context), [])
        self.assertEqual(scan_hits(state.trace), [])
        self.assertEqual(scan_hits(state.human_todo_md or ""), [])
        self.assertEqual(scan_hits(state.to_record()), [])
        self.assertEqual(traces, state.trace, "sink must receive the sanitized events")

        # 模型上下文同样零认证材料
        for messages in ports.model.calls:
            for message in messages:
                self.assertEqual(scan_hits(message.content), [])

        # 构建摘要已在落账前打码，原始凭据形态不出现
        self.assertNotIn("abcdefghijklmnopqrstuvwx", json.dumps(state.build_results))
        self.assertNotIn("hunter2secretvalue", json.dumps(state.ci_results))

        # diff 正文只保留在内存，不进入 Trace/human-todo
        self.assertEqual(ports.broker.preview, DIFF)
        self.assertIn("Dockerfile", sandbox.files)
        self.assertNotIn("distroless", json.dumps(state.trace))


class HumanTodoFileTest(unittest.TestCase):
    def test_render_is_deterministic_and_writes_utf8(self):
        state = State(session_id="sess-1", base_sha=BASE_SHA, expected_head_sha=HEAD_SHA,
                      title="t")
        state.termination = BUDGET_EXHAUSTED
        state.escalation_detail = "预算上限触发：synthetic"
        text = render_human_todo(state, BudgetConfig())
        self.assertEqual(text, render_human_todo(state, BudgetConfig()))
        import tempfile
        with tempfile.TemporaryDirectory() as tmp:
            path = f"{tmp}/human-todo.md"
            write_human_todo(path, text)
            with open(path, encoding="utf-8") as fh:
                self.assertEqual(fh.read(), text)


class PortConformanceTest(unittest.TestCase):
    """端口假件必须满足 Protocol 的方法签名：漂移在这里失败，而不是等到图第一次调用。"""

    def test_fakes_bind_every_port_method_with_the_protocol_parameters(self):
        for protocol, fake in ((SandboxProvider, FakeSandbox()), (ModelClient, FakeModel([])),
                               (BuildExecutor, FakeBuilder([])), (BrokerClient, FakeBroker())):
            for name in (n for n in dir(protocol) if not n.startswith("_")):
                # Protocol 上取到的是未绑定函数（含 self）；按形参名对假件的已绑定方法做关键字绑定。
                keywords = {p for p in inspect.signature(getattr(protocol, name)).parameters
                            if p != "self"}
                with self.subTest(port=protocol.__name__, method=name):
                    inspect.signature(getattr(fake, name)).bind(**dict.fromkeys(keywords))

    def test_sandbox_fake_executes_and_lists_without_crashing(self):
        sandbox = FakeSandbox()
        sandbox.write_file("b.txt", "1")
        sandbox.write_file("a.txt", "2")

        self.assertEqual(sandbox.list_files(), ["a.txt", "b.txt"])
        self.assertEqual(sandbox.exec_command(["find", ".", "-type", "f"], 5, 64),
                         ExecResult(exit_code=0, stdout="", truncated=False))
        self.assertEqual(sandbox.executed, [["find", ".", "-type", "f"]])


class DiffDiagnosisTest(unittest.TestCase):
    headers = "diff --git a/main.go b/main.go\n--- a/main.go\n+++ b/main.go\n"

    def test_missing_section_or_path_headers_and_prefixes(self):
        for missing, expected in (("diff --git a/main.go b/main.go\n", "diff --git"),
                                  ("--- a/main.go\n", "--- a/"),
                                  ("+++ b/main.go\n", "+++ b/"),
                                  ("--- a/", "a/"), ("+++ b/", "b/")):
            with self.subTest(missing=missing):
                replacement = "" if missing.endswith("\n") else missing[:4]
                diff = self.headers.replace(missing, replacement) + "@@ -1 +1 @@\n-old\n+new\n"
                self.assertIn(expected, _diagnose_diff(diff, REPO_FILES))

    def test_hunk_counts_include_context_on_both_sides(self):
        diff = self.headers + "@@ -1,3 +1,1 @@\n package main\n-\n+first\n+second\n"
        diagnosis = _diagnose_diff(diff, REPO_FILES)
        self.assertIn("声明 old_count=3, new_count=1", diagnosis)
        self.assertIn("实际 old_count=2, new_count=3", diagnosis)

    def test_zero_context_insert_is_only_an_error_for_existing_files(self):
        diff = self.headers + "@@ -2,0 +3,1 @@\n+added\n"
        self.assertIn("无上下文", _diagnose_diff(diff, REPO_FILES))
        self.assertNotIn("无上下文", _diagnose_diff(DIFF, REPO_FILES))

    def test_first_context_or_removal_mismatch_uses_old_line_numbers_without_content(self):
        files = {"main.go": b"package main\nworkspace-private\nthird\n"}
        for op in (" ", "-"):
            with self.subTest(op=op):
                count = 4 if op == " " else 3
                diff = (self.headers + f"@@ -1,3 +1,{count} @@\n package main\n+inserted\n"
                        f"{op}patch-private\n wrong\n")
                diagnosis = _diagnose_diff(diff, files)
                self.assertIn("main.go 第 2 行", diagnosis)
                self.assertIn("不匹配", diagnosis)
                self.assertNotIn("private", diagnosis)
                self.assertNotIn("wrong", diagnosis)

    def test_later_hunks_use_the_original_file_without_a_phantom_trailing_line(self):
        diff = (DIFF + self.headers + "@@ -1 +1,2 @@\n package main\n+extra\n"
                "@@ -3,2 +4,2 @@\n func main() {}\n \n")
        self.assertIn("main.go 第 4 行", _diagnose_diff(diff, REPO_FILES))

    def test_missing_path_is_sanitized_and_new_files_use_the_git_mode_marker(self):
        diff = self.headers.replace("main.go", "src/ghp_0123456789abcdefghijklmn.go")
        diagnosis = _diagnose_diff(diff, REPO_FILES)
        self.assertIn("不存在 src/", diagnosis)
        self.assertNotIn("ghp_", diagnosis)
        self.assertIn("new file mode 100644", _diagnose_diff(
            DIFF.replace("new file mode 100644\n", ""), REPO_FILES))


class ProposeToolLoopTest(unittest.TestCase):
    """implement_changes 的工具循环：模型可先读文件，再提交补丁。"""

    def test_rejected_patch_is_diagnosed_then_only_the_correction_is_built(self):
        malformed = DIFF.partition("\n")[2]
        state, ports, sandbox, _ = scenario(
            [shell_turn(usage=40, diff=malformed), shell_turn(usage=60)],
            [BuildOutcome(ok=True, summary="ok")],
            preview_errors=[PatchRejected("ERR_REQUEST_INVALID", "private detail")])

        self.assertEqual(state.termination, SUCCESS)
        self.assertEqual(len(ports.model.calls), 2)
        feedback = ports.model.calls[1][-1].content
        self.assertIn("ERR_REQUEST_INVALID", feedback)
        self.assertIn("diff --git a/<path> b/<path>", feedback)
        self.assertNotIn("private detail", feedback)
        self.assertNotIn("distroless", feedback)
        self.assertEqual(ports.broker.preview_calls, [malformed, DIFF])
        self.assertEqual(state.proposed_diff, DIFF)
        self.assertEqual(ports.broker.submit_calls[0]["diff"], DIFF)
        self.assertEqual(sandbox.replacements, [{**REPO_FILES, "Dockerfile": b"FROM golang:1.23 AS build\n"}])
        self.assertEqual((state.tokens_used, sandbox.snapshots, state.builds_used), (100, 1, 1))
        self.assertIn("sandbox_build", state.visited_phases)

    def test_repeated_patch_rejections_abort_within_the_step_budget(self):
        state, ports, sandbox, _ = scenario(
            [shell_turn(diff="invalid") for _ in range(MAX_PROPOSE_STEPS)], [],
            preview_errors=[PatchRejected("ERR_REQUEST_INVALID", "invalid")
                            for _ in range(MAX_PROPOSE_STEPS)])
        self.assertEqual(state.termination, PROPOSAL_ABORTED)
        self.assertEqual(state.escalation_detail, "补丁多次未通过 Broker 校验：ERR_REQUEST_INVALID")
        self.assertEqual(len(ports.model.calls), MAX_PROPOSE_STEPS)
        self.assertEqual(len(ports.broker.preview_calls), MAX_PROPOSE_STEPS)
        self.assertIsNone(state.proposed_diff)
        self.assertEqual(sandbox.replacements, [])
        self.assertEqual(ports.builder.calls, [])

    def test_preview_protected_path_is_never_retried(self):
        state, ports, sandbox, _ = scenario(
            [shell_turn()], [], preview_errors=[PolicyProtectedPath(["CODEOWNERS"])])
        self.assertEqual(state.termination, PROTECTED_PATH)
        self.assertEqual(state.protected_paths, ["CODEOWNERS"])
        self.assertEqual(len(ports.model.calls), 1)
        self.assertEqual(sandbox.replacements, [])
        self.assertIsNone(state.proposed_diff)

    def test_preview_platform_failure_is_never_retried(self):
        state, ports, sandbox, _ = scenario(
            [shell_turn()], [], preview_errors=[OSError("private detail")])
        self.assertEqual(state.termination, PLATFORM_UNAVAILABLE)
        self.assertEqual(state.escalation_detail, "准备构建快照失败：OSError")
        self.assertEqual(len(ports.model.calls), 1)
        self.assertEqual(sandbox.replacements, [])

    def test_the_model_reads_files_before_writing_the_patch(self):
        files = {"go.mod": b"module example.com/demo\n", "main.go": b"package main\n"}
        state, ports, sandbox, _ = scenario(
            [read_turn("main.go", "absent.txt"), read_turn(), shell_turn(usage=100)],
            [BuildOutcome(ok=True, summary="ok")], files=files)

        self.assertEqual(state.termination, SUCCESS)
        self.assertEqual(state.tokens_used, 30 + 30 + 100)
        self.assertEqual(ports.broker.preview, DIFF)
        self.assertIn("Dockerfile", sandbox.files)
        self.assertEqual(state.context["repo_files"], ["go.mod", "main.go"])
        self.assertIn("仓库中已确认存在的文件", ports.model.calls[0][1].content)
        self.assertEqual([[message.role for message in call] for call in ports.model.calls],
                         [["system", "user"], ["system", "user", "assistant", "user"],
                          ["system", "user", "assistant", "user", "assistant", "user"]])
        first_result = ports.model.calls[1][3].content
        self.assertIn("# 仓库中已确认存在的文件", ports.model.calls[1][1].content)
        self.assertIn("--- main.go\npackage main", first_result)
        self.assertIn("--- absent.txt\n（基准树中不存在该文件）", first_result)
        self.assertNotIn("module example.com/demo", first_result,
                         "only the requested paths are returned in that step")
        self.assertIn("module example.com/demo", ports.model.calls[2][5].content,
                      "a read without paths returns the files found by the analysis")

    def test_several_shell_patches_in_one_turn_are_merged_into_one_diff(self):
        extra = "--- /dev/null\n+++ b/.dockerignore\n+*.log\n"
        turn = ModelTurn(tool_calls=(
            ToolCall(name="broker_call", arguments={"action": "repo.read"}),
            ToolCall(name="shell", arguments={"unified_diff": DIFF}),
            ToolCall(name="shell", arguments={"unified_diff": extra})), usage_tokens=20)
        state, _, sandbox, _ = scenario([turn], [BuildOutcome(ok=True, summary="ok")])

        self.assertEqual(state.termination, SUCCESS)
        self.assertEqual(state.proposed_diff, DIFF + "\n" + extra)
        self.assertEqual(state.tokens_used, 20)

    def test_actions_outside_repo_read_are_a_tool_violation(self):
        for arguments in ({"action": "proposal.submit"}, {"action": "sandbox.build"}, {}):
            turn = ModelTurn(tool_calls=(ToolCall(name="broker_call", arguments=arguments),))
            state, ports, _, _ = scenario([turn], [])
            with self.subTest(arguments=arguments):
                self.assertEqual(state.termination, TOOL_VIOLATION)
                self.assertIn("不可用的动作", state.escalation_detail)
                self.assertEqual(ports.broker.submit_calls, [])

    def test_unsafe_paths_are_rejected_before_any_read(self):
        for paths in (("/etc/passwd",), ("../secret",), ("a/../../b",)):
            state, ports, _, _ = scenario([read_turn(*paths)], [])
            with self.subTest(paths=paths):
                self.assertEqual(state.termination, TOOL_VIOLATION)
                self.assertEqual(ports.broker.read_calls, 1,
                                 "only the analyze node reached the broker")

    def test_the_loop_is_bounded_by_model_steps_and_tokens(self):
        state, ports, _, _ = scenario([read_turn() for _ in range(MAX_PROPOSE_STEPS)], [])
        self.assertEqual(state.termination, BUDGET_EXHAUSTED)
        self.assertIn(f"模型调用次数超过上限 {MAX_PROPOSE_STEPS}", state.escalation_detail)
        self.assertEqual(len(ports.model.calls), MAX_PROPOSE_STEPS)

        state, ports, _, _ = scenario([read_turn(usage=60), read_turn(usage=60)], [],
                                      config=BudgetConfig(max_tokens=100))
        self.assertEqual(state.termination, BUDGET_EXHAUSTED)
        self.assertEqual((state.tokens_used, len(ports.model.calls)), (120, 2))
        self.assertIn("模型 Token：`120 / 100`", state.human_todo_md)

    def test_a_malformed_shell_call_gets_the_correct_usage_and_the_loop_continues(self):
        state, ports, sandbox, _ = scenario(
            [ModelTurn(tool_calls=(ToolCall(name="shell", arguments={"command": "ls"}),)),
             shell_turn(usage=50)],
            [BuildOutcome(ok=True, summary="ok")])

        self.assertEqual(state.termination, SUCCESS)
        self.assertEqual(ports.broker.preview, DIFF)
        self.assertIn("Dockerfile", sandbox.files)
        self.assertEqual(len(ports.model.calls), 2)
        self.assertIn("unified_diff", ports.model.calls[1][3].content)

        state, ports, _, _ = scenario(
            [ModelTurn(tool_calls=(ToolCall(name="shell", arguments={"unified_diff": " "}),))
             for _ in range(MAX_PROPOSE_STEPS)], [])
        self.assertEqual(state.termination, PROPOSAL_ABORTED)
        self.assertEqual(len(ports.model.calls), MAX_PROPOSE_STEPS)

    def test_the_prompt_carries_registered_skill_text(self):
        state, ports, _, _ = scenario([shell_turn()], [BuildOutcome(ok=True, summary="ok")])
        system = ports.model.calls[0][0].content
        self.assertIn("多阶段构建", system)
        self.assertIn("unified_diff", system)
        self.assertIn("当前构建工作区", system)
        self.assertIn("diff --git a/<path> b/<path>", system)
        self.assertIn("@@ -old_start,old_count +new_start,new_count @@", system)
        self.assertIn("至少保留一行", system)

    def test_file_contents_returned_to_the_model_are_bounded(self):
        big = {"go.mod": ("module x\n" * 4000).encode()}
        state, ports, _, _ = scenario([read_turn("go.mod"), shell_turn()],
                                      [BuildOutcome(ok=True, summary="ok")], files=big)

        self.assertEqual(state.termination, SUCCESS)
        returned = ports.model.calls[1][3].content
        self.assertLessEqual(len(returned), MAX_READ_FILE_CHARS + 200)
        self.assertIn("内容已截断", returned)


class RepoReadCandidatesTest(unittest.TestCase):
    """analyze 节点对 repo.read 的用法：一次请求取得受管源码树。"""

    def run_analyze(self, broker):
        model = FakeModel([ModelTurn(text="unused")])
        ports = Ports(model=model, sandbox=FakeSandbox(), builder=FakeBuilder([]),
                      broker=broker, trace=lambda event: None)
        return GraphRuntime(ports, clock=lambda: 1000.0).run(State())

    def test_analyze_discovers_nested_files_in_one_workspace(self):
        broker = FakeBroker(files={"go.mod": b"module x\n", "cmd/nested/main.go": b"package main\n"})
        state = self.run_analyze(broker)
        self.assertEqual(broker.read_calls, 1)
        self.assertEqual(state.context["repo_files"], ["cmd/nested/main.go", "go.mod"])
        self.assertEqual(state.analysis["language_stack"], ["go"])
        self.assertEqual(state.context["repo_files_count"], 2)
        self.assertEqual([event for event in state.trace if event["node"] == "analyze"][0]["files"], 2)

    def test_empty_workspace_stops_before_propose(self):
        broker = FakeBroker()
        broker.workspace = lambda diff: {}
        state = self.run_analyze(broker)
        self.assertEqual(state.termination, PLATFORM_UNAVAILABLE)
        self.assertIn("未读到任何候选文件", state.escalation_detail)

    def test_reading_nothing_at_all_stops_the_session(self):
        class EmptyBroker(FakeBroker):
            def repo_read(self, paths):
                raise RuntimeError("broker unreachable")

        state = self.run_analyze(EmptyBroker())

        self.assertEqual(state.termination, PLATFORM_UNAVAILABLE)
        self.assertIn("repo.read 读取工作区失败", state.escalation_detail)


if __name__ == "__main__":
    unittest.main()
