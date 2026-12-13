"""Agent binding integration: real ``agent/`` adapters over a real-process fake buildexecd.

The stand-in daemon is a separate local process whose Bearer tokens come from a
temporary scheduler-provisioned sessions file, so the binding is exercised across the
process and socket boundary exactly as in production wiring. It proves wiring, contract
and zero-credential-leak properties; isolation itself is judged only by the real daemon.
"""

from __future__ import annotations

import json
import shutil
import sys
import tempfile
import unittest
from pathlib import Path

from harness import agent_standin as standin
from harness import canary
from harness.fake_buildexecd import FakeBuildexecd

from agent.adapters.model_adapter import KsadkModelAdapter
from agent.adapters.ports import CiStatus
from agent.adapters.shell_adapter import SandboxFileTooLarge, SandboxRejected, ShellAdapter
from agent.adapters.trace_adapter import TraceAdapter
from agent.graph import (
    BUDGET_EXHAUSTED,
    CI_PENDING,
    SUCCESS,
    BudgetConfig,
    GraphRuntime,
    Ports,
    State,
    WakeRejected,
    register_canaries,
)

TOKEN_A = "a" * 64
TOKEN_B = "b" * 64
SESSION = "sess-a"
OTHER_SESSION = "sess-b"
BASE_SHA = "1" * 40
HEAD_SHA = "2" * 40
PR_HEAD = "c" * 40
NEXT_HEAD = "d" * 40

# 包 __init__ 从 sanitize 模块导出了同名函数，子模块对象经 sys.modules 取。
sanitize_module = sys.modules["agent.graph.sanitize"]


def fixed_clock() -> float:
    return 1000.0


def new_state() -> State:
    return State(session_id=SESSION, repo="student-app", base_sha=BASE_SHA,
                 expected_head_sha=HEAD_SHA, title="containerize demo")


def wake_for(delivery_id: str = "d-1", head_sha: str = PR_HEAD) -> dict:
    return {
        "session_id": SESSION, "resume": "ksadk_resume", "branch": "ci_self_heal",
        "reason": "ci_failure",
        "event": {"delivery_id": delivery_id, "run_id": 511, "workflow_id": 7,
                  "workflow_path": ".github/workflows/ci.yaml", "head_sha": head_sha,
                  "pr_number": 7, "repo_id": 42, "repo_full_name": "org/app",
                  "conclusion": "failure"},
    }


class AgentBindingTest(unittest.TestCase):
    def setUp(self):
        self.fake = FakeBuildexecd({SESSION: TOKEN_A, OTHER_SESSION: TOKEN_B})
        self.addCleanup(self.fake.stop)
        self.fake.start()
        work = tempfile.mkdtemp(prefix="agent-binding-")
        self.work = Path(work)
        self.addCleanup(shutil.rmtree, work, ignore_errors=True)
        self.addCleanup(setattr, sanitize_module, "_REDACTOR", sanitize_module._REDACTOR)

    def _sandbox(self, session: str = SESSION, **options) -> ShellAdapter:
        return ShellAdapter.from_sessions_file(self.fake.socket_path,
                                               self.fake.sessions_file, session, **options)

    def _model(self, turns):
        gateway = standin.ScriptedGateway(turns)
        model = KsadkModelAdapter(gateway, "glm-scripted", network_policy=None, timeout_s=10)
        self.addCleanup(model.close)
        return gateway, model

    def _trace(self, name: str, canaries=()) -> TraceAdapter:
        trace = TraceAdapter(self.work / name, canary_samples=tuple(canaries))
        self.addCleanup(trace.close)
        return trace

    def _daemon_text(self) -> str:
        return self.fake.log_text() + json.dumps(self.fake.journal())

    def test_sessions_file_tokens_decide_session_ownership(self):
        owner = self._sandbox()
        other = self._sandbox(OTHER_SESSION)

        owner.write_file("dir/proposal.diff", "first")

        self.assertEqual(owner.sandbox_id, "sbx-1")
        self.assertEqual(owner.list_files("dir"), ["dir/proposal.diff"])
        self.assertEqual(owner.list_files(), ["dir/proposal.diff"])
        self.assertEqual(owner.read_file("dir/proposal.diff"), "first")
        self.assertIsNone(owner.read_file("missing.txt"))
        with self.assertRaises(SandboxRejected) as caught:
            owner.exec_command(["sh", "-c", "id"], 5, 64)
        self.assertEqual((caught.exception.status, caught.exception.code),
                         (502, "ERR_SANDBOX_EXEC_FAILED"), "the stand-in runs no commands")

        snapshot_id = owner.export_snapshot()
        twin = self._sandbox()
        twin.write_file("dir/proposal.diff", "first")
        self.assertEqual(twin.export_snapshot(), snapshot_id, "same content, same id")
        owner.write_file("dir/proposal.diff", "second")
        self.assertNotEqual(owner.export_snapshot(), snapshot_id, "other content, other id")

        other.sandbox_id = "sbx-1"   # 另一会话的绑定拿到本会话的实例 id
        for call in (lambda: other.read_file("dir/proposal.diff"),
                     lambda: other.write_file("dir/proposal.diff", "hijack"),
                     other.export_snapshot, other.destroy):
            with self.assertRaises(SandboxRejected) as rejected:
                call()
            self.assertEqual((rejected.exception.status, rejected.exception.code),
                             (403, "ERR_AUTH_INVALID"))
        self.assertEqual(owner.read_file("dir/proposal.diff"), "second",
                         "a foreign destroy or write must not touch the instance")

        owner.destroy()
        self.assertIsNone(owner.sandbox_id)
        owner.write_file("proposal.diff", "resumed")
        self.assertEqual(owner.sandbox_id, "sbx-3", "a resumed session gets a fresh instance")
        owner.destroy()
        twin.destroy()

        deletes = [(entry["path"], entry["session"], entry["status"])
                   for entry in self.fake.journal() if entry["method"] == "DELETE"]
        self.assertEqual([d for d in deletes if d[2] == 200],
                         [("/v1/sandboxes/sbx-1", SESSION, 200),
                          ("/v1/sandboxes/sbx-3", SESSION, 200),
                          ("/v1/sandboxes/sbx-2", SESSION, 200)])
        self.assertEqual([d for d in deletes if d[2] == 403],
                         [("/v1/sandboxes/sbx-1", OTHER_SESSION, 403)])
        for token in (TOKEN_A, TOKEN_B):
            self.assertNotIn(token, self._daemon_text())

    def test_file_limits_hold_on_both_sides_of_the_socket(self):
        small = FakeBuildexecd({SESSION: TOKEN_A}, max_file_bytes=8)
        self.addCleanup(small.stop)
        small.start()
        server_side = ShellAdapter.from_sessions_file(small.socket_path, small.sessions_file, SESSION)
        client_side = ShellAdapter.from_sessions_file(small.socket_path, small.sessions_file,
                                                     SESSION, max_file_bytes=8)

        with self.assertRaises(SandboxRejected) as caught:
            server_side.write_file("big.txt", "x" * 9)
        self.assertEqual((caught.exception.status, caught.exception.code),
                         (413, "ERR_SANDBOX_FILE_TOO_LARGE"))
        with self.assertRaises(SandboxFileTooLarge):
            client_side.write_file("big.txt", "x" * 9)

        self.assertEqual([(e["method"], e["path"], e["status"]) for e in small.journal()],
                         [("POST", "/v1/sandboxes", 201),
                          ("PUT", "/v1/sandboxes/sbx-1/file", 413)],
                         "the client-side rejection never reaches the daemon")
        server_side.destroy()

    def test_graph_runtime_is_byte_deterministic_through_the_real_adapters(self):
        values = list(canary.values().values())
        register_canaries(*values)
        hostile = canary.make_fixture_secret_file()
        records, traces, requests = [], [], []
        for index in ("a", "b"):
            sandbox = self._sandbox()
            trace = self._trace(f"trace-{index}.jsonl", values)
            gateway, model = self._model([standin.shell_turn(standin.DIFF, 120) for _ in range(4)])
            broker = standin.ScriptedBroker(heads=[PR_HEAD])
            broker.script_ci(*[CiStatus(state="failure", head_sha=PR_HEAD, diagnostics=hostile)
                              for _ in range(4)])
            ports = Ports(model=model, sandbox=sandbox, builder=standin.ScriptedBuilder(),
                          broker=broker, trace=trace)

            state = GraphRuntime(ports, config=BudgetConfig(max_rounds=3),
                                 clock=fixed_clock).run(new_state())

            self.assertEqual(state.termination, BUDGET_EXHAUSTED)
            self.assertEqual(len(gateway.requests), 4)
            self.assertEqual(state.rounds_used, 3)
            self.assertIsNone(sandbox.sandbox_id, "a terminal session releases its sandbox")
            self.assertEqual(len(state.snapshot_id), 64)
            records.append(json.dumps(state.to_record(), sort_keys=True, ensure_ascii=False))
            traces.append(trace.path.read_bytes())
            requests.append(gateway.model_visible_text())

        self.assertEqual(records[0], records[1])
        self.assertEqual(traces[0], traces[1])
        self.assertEqual(requests[0], requests[1])
        # 正向对照：注入的 CI 诊断本身命中全部 Canary；经绑定层后上下文/Trace 零命中。
        self.assertGreaterEqual(len(canary.scan_text(hostile)), 10)
        self.assertEqual(canary.scan_text(records[0] + traces[0].decode("utf-8") + requests[0]), [])
        for token in (TOKEN_A, TOKEN_B):
            self.assertNotIn(token, records[0] + traces[0].decode("utf-8") + self._daemon_text())

    def test_a_resumed_session_runs_on_a_fresh_instance(self):
        sandbox = self._sandbox()
        trace = self._trace("trace.jsonl")
        gateway, model = self._model([standin.shell_turn(standin.DIFF),
                                      standin.shell_turn(standin.FIX_DIFF)])
        broker = standin.ScriptedBroker(heads=[PR_HEAD, NEXT_HEAD])
        broker.script_ci(CiStatus(state="pending", head_sha=PR_HEAD),
                         CiStatus(state="failure", head_sha=PR_HEAD, diagnostics="tests failed"),
                         CiStatus(state="success", head_sha=NEXT_HEAD))
        ports = Ports(model=model, sandbox=sandbox, builder=standin.ScriptedBuilder(),
                      broker=broker, trace=trace)
        runtime = GraphRuntime(ports, clock=fixed_clock)

        def creates():
            return [entry for entry in self.fake.journal() if entry["path"] == "/v1/sandboxes"]

        state = runtime.run(new_state())

        self.assertEqual(state.termination, CI_PENDING)
        self.assertEqual(len(creates()), 1)
        self.assertEqual(self.fake.journal()[-1]["method"], "DELETE")
        self.assertIsNone(sandbox.sandbox_id)

        state = runtime.resume(state, wake_for())

        self.assertEqual(state.termination, SUCCESS)
        self.assertEqual(len(creates()), 2)   # 挂起期销毁的沙箱由全新实例接替
        self.assertEqual(broker.submit_calls[-1]["diff"], standin.FIX_DIFF)
        self.assertIn("USER 10001:10001", sandbox.read_file("Dockerfile"))
        self.assertIsNone(sandbox.read_file("proposal.diff"))
        self.assertIn("go.mod", sandbox.list_files())
        self.assertEqual(len(gateway.requests), 2)
        with self.assertRaises(WakeRejected):
            runtime.resume(state, wake_for("d-2"))
        self.assertEqual(len(creates()), 2)
        sandbox.destroy()
        self.assertEqual([entry["path"] for entry in self.fake.journal()
                          if entry["method"] == "DELETE"],
                         ["/v1/sandboxes/sbx-1", "/v1/sandboxes/sbx-2"])


if __name__ == "__main__":
    unittest.main()
