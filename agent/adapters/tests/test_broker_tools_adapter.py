"""agent.adapters.broker_tools_adapter 单元测试：四动作映射、拒绝分类与零上游正文泄露。

MCP 传输由按 (工具名) 脚本化应答的替身承担；真实的 mTLS 与 JSON-RPC 线格式由
``tests/acceptance`` 对 cmd/broker 取证。
"""

from __future__ import annotations

import http.server
import json
import threading
import unittest

from agent.adapters.broker_mcp_adapter import BrokerReadError, _rejection
from agent.adapters.broker_tools_adapter import (
    BrokerActionError,
    BrokerAdmin,
    BrokerAdminError,
    BrokerBuildExecutor,
    BrokerToolsAdapter,
)
from agent.adapters.ports import BuildOutcome, CiStatus, PatchRejected, PolicyProtectedPath

SNAPSHOT = "a" * 64
PR_HEAD = "c" * 40


class FakeMCP:
    def __init__(self):
        self.calls: list[dict] = []
        self.replies: dict[str, list] = {}

    def script(self, name: str, *replies) -> None:
        self.replies.setdefault(name, []).extend(replies)

    def call(self, name, arguments, *, timeout_s):
        self.timeout_s = timeout_s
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

    def test_workspace_rejects_invalid_patch_without_upstream_detail(self):
        self.mcp.script("repo.read", BrokerReadError(400, "ERR_REQUEST_INVALID",
                                                     {"detail": "upstream text"}))
        with self.assertRaises(PatchRejected) as caught:
            self.broker.workspace("bad diff")

        self.assertEqual(caught.exception.code, "ERR_REQUEST_INVALID")
        self.assertEqual(caught.exception.detail, "Broker 拒绝工作区补丁（HTTP 400 ERR_REQUEST_INVALID）")
        self.assertEqual(str(caught.exception), caught.exception.detail)

    def test_workspace_protected_path_takes_precedence_over_http_400(self):
        self.mcp.script("repo.read", BrokerReadError(400, "ERR_POLICY_PROTECTED_PATH"))
        with self.assertRaises(PolicyProtectedPath):
            self.broker.workspace("protected diff")

    def test_workspace_initial_read_and_platform_errors_are_not_patch_rejections(self):
        for status in (0, 400, 401, 403, 500, 502):
            with self.subTest(status=status):
                self.mcp.script("repo.read", BrokerReadError(status, "ERR_REPO_READ_FAILED"))
                with self.assertRaises(BrokerActionError) as caught:
                    self.broker.workspace("" if status == 400 else "diff")
                self.assertEqual((caught.exception.status, caught.exception.code),
                                 (status, "ERR_REPO_READ_FAILED"))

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

    def test_incomplete_build_results_cannot_authorize_submission(self):
        for reply in ({}, build_result(status="running"), build_result(exit_code=1),
                      build_result(err_code="ERR_BUILD_FAILED"), build_result(checks=[]),
                      build_result(checks=[{"passed": "false"}])):
            with self.subTest(reply=reply):
                self.mcp.script("sandbox.build", reply)
                outcome = self.broker.sandbox_build(SNAPSHOT, "student-app")
                self.assertFalse(outcome.ok)
                self.assertEqual(outcome.error_kind, "platform_unavailable")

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
        self.assertEqual(self.mcp.timeout_s, 900)
        self.assertEqual(self.mcp.calls[0]["name"], "sandbox.build")


class _AdminPlane:
    """回环上的 Broker 管理面替身：记录请求，按路由应答。"""

    def __init__(self):
        self.requests: list[dict] = []
        missing = self

        class Handler(http.server.BaseHTTPRequestHandler):
            def do_POST(self):
                length = int(self.headers.get("Content-Length") or 0)
                body = json.loads(self.rfile.read(length) or b"{}")
                missing.requests.append({"path": self.path, "body": body,
                                         "authorization": self.headers.get("Authorization")})
                path = self.path
                if path.endswith("/revoke"):
                    status, payload = 200, {"revoked": True}
                elif path == "/admin/sessions":
                    status, payload = 201, {"session_id": body["session_id"], "session_token": "n" * 43}
                elif path.endswith("/token") and "sess-absent" not in path:
                    status, payload = 200, {"session_token": "r" * 43}
                elif path.endswith("/snapshots"):
                    status, payload = 200, {"snapshot_id": "s" * 64}
                else:
                    status, payload = 404, {"code": "ERR_SESSION_NOT_FOUND"}
                raw = json.dumps(payload).encode()
                self.send_response(status)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(raw)))
                self.end_headers()
                self.wfile.write(raw)

            def log_message(self, *args):
                pass

        self._server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        threading.Thread(target=self._server.serve_forever, kwargs={"poll_interval": 0.05},
                         daemon=True).start()
        self.port = self._server.server_address[1]

    def close(self) -> None:
        self._server.shutdown()
        self._server.server_close()


class BrokerAdminTest(unittest.TestCase):
    def setUp(self):
        self.plane = _AdminPlane()
        self.addCleanup(self.plane.close)
        self.admin = BrokerAdmin(f"http://127.0.0.1:{self.plane.port}/admin", "admin-token-0123456789",
                                 snapshot_dir="/opt/bx/state/snapshots")

    def test_registration_never_revokes_an_existing_session(self):
        token = self.admin.register("agent-01", "org/app", "a" * 40)

        self.assertEqual(token, "n" * 43)
        register, = self.plane.requests
        self.assertEqual(register["path"], "/admin/sessions")
        self.assertEqual(register["body"], {"session_id": "agent-01", "repo": "org/app",
                                            "base_sha": "a" * 40, "session_ttl_seconds": 86400})
        self.assertEqual(register["authorization"], "Bearer admin-token-0123456789")

    def test_renewal_and_snapshot_registration_use_the_expected_routes(self):
        self.assertEqual(self.admin.renew_token("agent-01"), "r" * 43)
        self.admin.register_snapshot("agent-01", "b" * 64)

        self.assertEqual([request["path"] for request in self.plane.requests],
                         ["/admin/sessions/agent-01/token", "/admin/sessions/agent-01/snapshots"])
        self.assertEqual(self.plane.requests[1]["body"],
                         {"workspace_archive_path": "/opt/bx/state/snapshots/" + "b" * 64 + ".tar"})

    def test_refusals_and_unsafe_inputs_are_errors_without_the_admin_token(self):
        with self.assertRaises(BrokerAdminError) as caught:
            self.admin.renew_token("sess-absent")
        self.assertIn("HTTP 404 ERR_SESSION_NOT_FOUND", str(caught.exception))
        self.assertNotIn("admin-token", str(caught.exception))
        for call in (lambda: self.admin.register("../x", "org/app", "a" * 40),
                     lambda: self.admin.register("agent-01", "org/app", "short"),
                     lambda: self.admin.register_snapshot("agent-01", "not-a-digest")):
            with self.assertRaises(BrokerAdminError):
                call()
        self.assertEqual(len(self.plane.requests), 1, "invalid inputs never reach the admin plane")

    def test_the_admin_plane_must_be_loopback_http_with_a_real_token(self):
        for url in ("https://127.0.0.1:9101/admin", "http://10.0.0.5:9101/admin",
                    "http://127.0.0.1:9101", "http://user:pw@127.0.0.1:9101/admin"):
            with self.subTest(url=url), self.assertRaises(ValueError):
                BrokerAdmin(url, "admin-token-0123456789", snapshot_dir="/s")
        with self.assertRaises(ValueError):
            BrokerAdmin("http://127.0.0.1:9101/admin", "short", snapshot_dir="/s")
        with self.assertRaises(ValueError):
            BrokerAdmin("http://127.0.0.1:9101/admin", "admin-token-0123456789", snapshot_dir="relative")


class TokenRefreshTest(unittest.TestCase):
    def test_an_expired_token_is_renewed_once_and_the_call_retried(self):
        class ExpiringMCP(FakeMCP):
            def __init__(self, replies):
                super().__init__()
                self.replies["repo.read"] = list(replies)

        stale, fresh = ExpiringMCP([BrokerReadError(401, "ERR_AUTH_INVALID")]), ExpiringMCP(
            [{"files": [{"path": "go.mod", "content": "module x"}]}])
        broker = BrokerToolsAdapter(stale, session_id="sess-1", refresh=lambda: fresh)

        self.assertEqual(broker.repo_read(["go.mod"]), {"go.mod": b"module x"})
        self.assertEqual(len(stale.calls), 1)
        self.assertEqual(len(fresh.calls), 1)

    def test_a_second_rejection_after_renewal_is_reported(self):
        class Rejecting(FakeMCP):
            def call(self, name, arguments, *, timeout_s):
                super().call(name, arguments, timeout_s=timeout_s)
                raise BrokerReadError(403, "ERR_AUTH_INVALID")

        rejecting = Rejecting()
        rejecting.script("repo.read", {}, {})
        broker = BrokerToolsAdapter(rejecting, session_id="sess-1", refresh=lambda: rejecting)
        with self.assertRaises(BrokerActionError) as caught:
            broker.repo_read(["go.mod"])
        self.assertEqual((caught.exception.status, caught.exception.code), (403, "ERR_AUTH_INVALID"))
        self.assertEqual(len(rejecting.calls), 2)

    def test_the_build_executor_registers_the_snapshot_before_building(self):
        self.mcp = FakeMCP()
        self.mcp.script("sandbox.build", build_result())
        registered = []
        broker = BrokerToolsAdapter(self.mcp, session_id="sess-1")

        outcome = BrokerBuildExecutor(broker, register_snapshot=registered.append).build(
            SNAPSHOT, "go-http", 900)

        self.assertTrue(outcome.ok)
        self.assertEqual(registered, [SNAPSHOT])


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
