"""agent.adapters.broker_tools_adapter 单元测试：四动作映射、拒绝分类与零上游正文泄露。

MCP 传输由按 (工具名) 脚本化应答的替身承担；真实的 mTLS 与 JSON-RPC 线格式由
``tests/acceptance`` 对 cmd/broker 取证。
"""

from __future__ import annotations

import unittest

from agent.adapters.broker_mcp_adapter import BrokerReadError, _rejection
from agent.adapters.broker_tools_adapter import (
    BrokerActionError,
    BrokerBuildExecutor,
    BrokerToolsAdapter,
)
from agent.adapters.ports import BuildOutcome, CiStatus, PolicyProtectedPath

SNAPSHOT = "a" * 64
PR_HEAD = "c" * 40


class FakeMCP:
    def __init__(self):
        self.calls: list[dict] = []
        self.replies: dict[str, list] = {}

    def script(self, name: str, *replies) -> None:
        self.replies.setdefault(name, []).extend(replies)

    def call(self, name, arguments):
        self.calls.append({"name": name, "arguments": arguments})
        reply = self.replies[name].pop(0)
        if isinstance(reply, Exception):
            raise reply
        return reply


def build_result(**overrides) -> dict:
    result = {"job_id": "job-1", "status": "succeeded", "exit_code": 0, "err_code": "",
              "checks": [{"check": "readyz", "passed": True, "expected": "200", "actual": "200"}],
              "log_tail": "build finished", "builds_remaining": 5}
    result.update(overrides)
    return result


class BrokerToolsAdapterTest(unittest.TestCase):
    def setUp(self):
        self.mcp = FakeMCP()
        self.broker = BrokerToolsAdapter(self.mcp, session_id="sess-1")

    def test_repo_read_returns_bytes_by_path(self):
        self.mcp.script("repo.read", {"files": [{"path": "go.mod", "content": "module x\n"}]})

        self.assertEqual(self.broker.repo_read(["go.mod"]), {"go.mod": b"module x\n"})
        self.assertEqual(self.mcp.calls, [{"name": "repo.read", "arguments": {"paths": ["go.mod"]}}])

    def test_proposal_submit_returns_the_managed_pr(self):
        self.mcp.script("proposal.submit", {"branch": "agent/sess-1", "head_sha": PR_HEAD,
                                            "pr_number": 7, "pr_url": "https://x/7"})

        result = self.broker.proposal_submit("b" * 40, "c" * 40, "title", "--- diff ---")

        self.assertEqual((result.pr_number, result.head_sha), (7, PR_HEAD))
        self.assertEqual(self.mcp.calls[0]["arguments"], {
            "base_sha": "b" * 40, "expected_head_sha": "c" * 40, "title": "title",
            "body": "", "unified_diff": "--- diff ---"})

    def test_proposal_submit_surfaces_protected_paths_and_stable_codes(self):
        self.mcp.script("proposal.submit", BrokerReadError(400, "ERR_POLICY_PROTECTED_PATH"))
        self.mcp.script("proposal.submit", BrokerReadError(502, "ERR_REPO_SUBMIT_FAILED",
                                                           {"secret": "upstream text"}))
        self.mcp.script("proposal.submit", {"pr_number": 0, "head_sha": "short"})

        with self.assertRaises(PolicyProtectedPath):
            self.broker.proposal_submit("b" * 40, "c" * 40, "t", "d")
        with self.assertRaises(BrokerActionError) as caught:
            self.broker.proposal_submit("b" * 40, "c" * 40, "t", "d")
        self.assertEqual((caught.exception.status, caught.exception.code),
                         (502, "ERR_REPO_SUBMIT_FAILED"))
        self.assertNotIn("upstream text", str(caught.exception))
        with self.assertRaises(BrokerActionError) as caught:
            self.broker.proposal_submit("b" * 40, "c" * 40, "t", "d")
        self.assertEqual(caught.exception.code, "ERR_REPO_SUBMIT_FAILED")

    def test_ci_read_maps_run_state_and_collects_diagnostics(self):
        self.mcp.script(
            "ci.read",
            {"status": "in_progress", "conclusion": "", "head_sha": PR_HEAD, "logs": ""},
            {"status": "completed", "conclusion": "success", "head_sha": PR_HEAD, "logs": ""},
            {"status": "completed", "conclusion": "failure", "head_sha": PR_HEAD,
             "failed_steps": [{"job_name": "pr-checks", "step_name": "test", "step_number": 5,
                               "conclusion": "failure"}],
             "logs": "--- FAIL: TestX"})
        self.mcp.script("ci.read", OSError("tls"))

        pending, success, failure = (self.broker.ci_read() for _ in range(3))

        self.assertEqual(pending, CiStatus(state="pending", head_sha=PR_HEAD))
        self.assertEqual(success, CiStatus(state="success", head_sha=PR_HEAD))
        self.assertEqual(failure, CiStatus(state="failure", head_sha=PR_HEAD, diagnostics=(
            "pr-checks / test: failure\n--- FAIL: TestX")))
        self.assertEqual(self.mcp.calls[0]["arguments"], {},
                         "run_id is omitted so the Broker reads the latest run")
        with self.assertRaises(BrokerActionError) as caught:
            self.broker.ci_read()
        self.assertEqual((caught.exception.status, caught.exception.code),
                         (0, "ERR_UPSTREAM_UNAVAILABLE"))
        self.assertNotIn("tls", str(caught.exception))

    def test_build_outcomes_separate_code_failures_from_platform_failures(self):
        failed = _rejection(502, ('{"jsonrpc":"2.0","id":1,"error":{"code":-32000,'
                                  '"message":"Build did not succeed","data":{"code":"ERR_BUILD_FAILED",'
                                  '"build":{"log_tail":"step 3/9 : RUN go test"}}}}').encode())
        self.mcp.script("sandbox.build",
                        build_result(),
                        failed,
                        BrokerReadError(503, "ERR_AUDIT_UNAVAILABLE"),
                        BrokerReadError(502, "ERR_BUILD_CANCELED"),
                        build_result(checks=[{"check": "readyz", "passed": False,
                                              "expected": "200", "actual": "503"}]))

        outcomes = [self.broker.sandbox_build(SNAPSHOT, "go-http") for _ in range(5)]

        self.assertEqual(outcomes[0], BuildOutcome(ok=True, summary="build finished"))
        self.assertEqual(outcomes[1], BuildOutcome(ok=False, error_kind=None,
                                                   summary="step 3/9 : RUN go test"))
        self.assertTrue(all(o.error_kind == "platform_unavailable" for o in outcomes[2:4]))
        self.assertEqual(outcomes[4].error_kind, None)
        self.assertIn("expected 200, got 503", outcomes[4].summary)
        keys = [call["arguments"]["idempotency_key"] for call in self.mcp.calls]
        self.assertEqual(len(set(keys)), 5, "each attempt carries its own idempotency key")
        self.assertTrue(all(len(key) == 64 and set(key) <= set("0123456789abcdef") for key in keys))
        self.assertTrue(all(call["arguments"]["snapshot_id"] == SNAPSHOT for call in self.mcp.calls))

    def test_the_build_executor_port_delegates_to_the_same_channel(self):
        self.mcp.script("sandbox.build", build_result())

        outcome = BrokerBuildExecutor(self.broker).build(SNAPSHOT, "go-http", 900)

        self.assertTrue(outcome.ok)
        self.assertEqual(self.mcp.calls[0]["name"], "sandbox.build")


class RejectionParsingTest(unittest.TestCase):
    def test_the_domain_code_and_data_come_from_the_error_body(self):
        rejected = _rejection(502, b'{"jsonrpc":"2.0","id":1,"error":{"code":-32000,'
                                  b'"data":{"code":"ERR_BUILD_FAILED","build":{"job_id":"j"}}}}')
        self.assertEqual((rejected.status, rejected.code), (502, "ERR_BUILD_FAILED"))
        self.assertEqual(rejected.data["build"], {"job_id": "j"})
        plain = _rejection(503, b'{"code":"ERR_AUDIT_UNAVAILABLE"}')
        self.assertEqual((plain.status, plain.code, plain.data), (503, "ERR_AUDIT_UNAVAILABLE", None))
        broken = _rejection(400, b"not json")
        self.assertEqual((broken.status, broken.code), (400, ""))


if __name__ == "__main__":
    unittest.main()
