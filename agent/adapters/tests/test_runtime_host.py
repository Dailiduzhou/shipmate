"""agent.adapters.runtime_host 单元测试：任务入口、跨进程续跑、幂等唤醒与配置门禁。

入口经标准库 WSGI 服务器跑在回环端口上，由真实 HTTP 客户端驱动；会话记录落在真实的
sqlite 文件上，「进程重启」用同一状态目录上的新 ``RuntimeHost`` 表示。沙箱与仓库四动作用
确定性假件，notifier 控制面是 unix 套接字上的脚本化应答器。
"""

from __future__ import annotations

import contextlib
import io
import json
import os
import sqlite3
import tempfile
import threading
import time
import unittest
from pathlib import Path
from unittest import mock

from agent.adapters.resume_entry import DEFAULT_PATH
from agent.adapters.runtime_host import RuntimeConfig, RuntimeConfigError, RuntimeHost, main
from agent.adapters.session_store import SQLITE_FILENAME, SqliteSessionStore
from agent.adapters.tests.test_shell_adapter import _ScriptedDaemon
from agent.adapters.tests.test_resume_entry import _Host
from agent.adapters.ports import BuildOutcome, CiStatus
from agent.graph.tests.test_graph import BASE_SHA, HEAD_SHA, FakeBuilder, FakeModel, FakeSandbox, shell_turn
from agent.graph.tests.test_resume import (
    FAILURE,
    NEW_HEAD_SHA as PR_HEAD_SHA,
    PENDING,
    SECOND_HEAD_SHA,
    SUCCESS_CI,
    ScriptedBroker,
)

API_KEY = "ak-" + "k" * 40
BEARER = "Bearer " + API_KEY
TOKEN = "buildexecd-token-{:016d}"
TASK = {
    "repo": "student-app", "base_sha": BASE_SHA, "expected_head_sha": HEAD_SHA,
    "title": "containerize demo", "repo_id": 42, "repo_full_name": "org/app",
    "ci_workflow_ids": [7],
}


def wake(delivery_id="d-1", head_sha=PR_HEAD_SHA, session_id="sess-1"):
    return {"session_id": session_id, "resume": "ksadk_resume", "branch": "ci_self_heal",
            "reason": "ci_failure",
            "event": {"delivery_id": delivery_id, "run_id": 511, "workflow_id": 7,
                      "workflow_path": ".github/workflows/ci.yaml", "head_sha": head_sha,
                      "pr_number": 7, "repo_id": 42, "repo_full_name": "org/app",
                      "conclusion": "failure"}}


class Bindings:
    """一次进程生命周期内的端口假件：模型、沙箱与按脚本应答的 Broker。"""

    def __init__(self, *ci_statuses, heads=(PR_HEAD_SHA,), turns=4):
        self.broker = ScriptedBroker(list(heads))
        self.broker.script(*ci_statuses)
        self.builder = FakeBuilder([BuildOutcome(ok=True, summary="build ok") for _ in range(8)])
        self.sandbox = FakeSandbox()
        self.model = FakeModel([shell_turn(usage=100) for _ in range(turns)])

    def repo_for(self, state):
        return self.broker, self.builder

    def sandbox_for(self, session_id, token):
        self.tokens = getattr(self, "tokens", []) + [token]
        return self.sandbox


class RuntimeHostTest(unittest.TestCase):
    def setUp(self):
        self.work = tempfile.TemporaryDirectory()
        self.addCleanup(self.work.cleanup)
        self.state_dir = Path(self.work.name)
        self.notifier = _ScriptedDaemon()
        self.addCleanup(self.notifier.close)
        self.notifier.reply_json(("POST", "/v1/sessions"), 200, {"status": "registered"})
        self.notifier.reply_json(("POST", "/v1/sessions/close"), 200, {"status": "closed"})
        self.server = _Host(None)
        self.addCleanup(self.server.close)

    def host(self, bindings: Bindings, *, sessions=("sess-1", "sess-2")) -> RuntimeHost:
        config = RuntimeConfig(
            listen="127.0.0.1:0", state_dir=self.state_dir, api_key=API_KEY, mode="unix",
            buildexecd_url="unix:///run/shipmate/buildexecd.sock",
            notifier_url=f"unix://{self.notifier.socket_path}", agent_tls=None,
            buildexecd_sessions={name: TOKEN.format(i) for i, name in enumerate(sessions)},
            broker_origin="https://broker.example.invalid",
            broker_tls=(Path("ca.pem"), Path("cert.pem"), Path("key.pem")),
            broker_admin_url="http://127.0.0.1:9101/admin",
            broker_admin_token="a" * 32, broker_snapshot_dir="/opt/buildexecd/state/snapshots")
        host = RuntimeHost(config, SqliteSessionStore(self.state_dir / SQLITE_FILENAME),
                           bindings.model, sandbox_for=bindings.sandbox_for,
                           repo_for=bindings.repo_for)
        self.server._server.set_app(host)
        return host

    def store(self) -> SqliteSessionStore:
        return SqliteSessionStore(self.state_dir / SQLITE_FILENAME)

    def wait_for(self, predicate, timeout_s=5.0):
        deadline = time.monotonic() + timeout_s
        while time.monotonic() < deadline:
            if predicate():
                return
            time.sleep(0.02)
        self.fail("background task did not reach the expected state")

    def post(self, body, path="/v1/tasks", bearer=BEARER, method="POST"):
        return self.server.post(body, path=path, token=bearer, method=method)

    def notifier_posts(self):
        return [(request["path"], json.loads(request["body"]))
                for request in self.notifier.requests]

    def start_task(self, bindings=None, *, sessions=("sess-1", "sess-2")) -> str:
        bindings = bindings or Bindings(PENDING)
        self.host(bindings, sessions=sessions)
        status, payload = self.post(TASK)
        self.assertEqual((status, payload["status"]), (202, "accepted"))
        self.wait_for(lambda: self.store().exists("sess-1")
                      and self.store().load("sess-1").get("termination") == "ci_pending"
                      and bool(self.notifier_posts()))
        return payload["session_id"]

    def test_a_task_runs_to_a_suspended_session_and_registers_with_the_notifier(self):
        bindings = Bindings(PENDING)

        session_id = self.start_task(bindings)

        self.assertEqual(session_id, "sess-1")
        self.assertEqual(bindings.tokens, [TOKEN.format(0)])
        record = self.store().load("sess-1")
        self.assertEqual(record["proposal"], {"pr_number": 7, "head_sha": PR_HEAD_SHA})
        self.assertEqual(self.notifier_posts(), [("/v1/sessions", {
            "session_id": "sess-1", "repo_id": 42, "repo_full_name": "org/app",
            "pr_number": 7, "head_sha": PR_HEAD_SHA, "ci_workflow_ids": [7]})])
        trace = self.state_dir / "traces" / "sess-1.jsonl"
        self.assertEqual(len(trace.read_text(encoding="utf-8").splitlines()), len(record["trace"]))
        self.assertEqual(oct(trace.stat().st_mode & 0o777), "0o600")

    def test_expired_pending_session_closes_without_renewal(self):
        sid = self.start_task(Bindings(PENDING))
        host = self.server._server.get_app()
        record = self.store().load(sid)
        record["context"]["session_deadline"] = 0
        self.store().save(sid, record)
        with mock.patch.object(host, "_repo_for") as repo:
            host._check_success(sid)
            repo.assert_not_called()
        saved = self.store().load(sid)
        self.assertEqual(saved["termination"], "platform_unavailable")
        self.assertIn("会话已过期", saved["human_todo_md"])
        self.assertEqual(self.notifier_posts()[-1][0], "/v1/sessions/close")

    def test_only_matching_success_closes_without_a_model_call(self):
        bindings = Bindings(PENDING, CiStatus(state="success", head_sha=SECOND_HEAD_SHA),
                            FAILURE, SUCCESS_CI)
        sid = self.start_task(bindings)
        host = self.server._server.get_app()
        for _ in range(2):
            host._check_success(sid)
            self.assertEqual(self.store().load(sid)["termination"], "ci_pending")
        host._check_success(sid)
        self.assertEqual(self.store().load(sid)["termination"], "success")
        self.assertEqual(len(bindings.model.calls), 1)
        self.assertEqual(self.notifier_posts()[-1], ("/v1/sessions/close", {"session_id": sid}))

    def test_default_repo_renews_the_suspended_session_without_reregistering(self):
        bindings = Bindings(PENDING)
        sid = self.start_task(bindings)
        host = self.server._server.get_app()
        from agent.graph import State
        state = State.from_record(self.store().load(sid))
        with mock.patch("agent.adapters.runtime_host.BrokerAdmin") as admin, \
                mock.patch("agent.adapters.runtime_host.BrokerMCPAdapter"):
            host._default_repo(state)
            admin.return_value.renew_token.assert_called_once_with(sid)
            admin.return_value.register.assert_not_called()

    def test_a_restarted_process_resumes_the_session_with_its_earlier_context(self):
        self.start_task(Bindings(PENDING))
        resumed = Bindings(FAILURE, CiStatus(state="success", head_sha=SECOND_HEAD_SHA),
                           heads=(SECOND_HEAD_SHA,))

        self.server._server.set_app(self.host(resumed))   # 绑定换成重启后的进程

        status, payload = self.post(wake(), path=DEFAULT_PATH)
        self.assertEqual((status, payload["status"], payload["metadata"]["termination"]),
                         (200, "completed", "success"))
        record = self.store().load("sess-1")
        self.assertEqual((record["rounds_used"], record["builds_used"], record["wakes"]),
                         (1, 2, ["d-1"]))
        self.assertEqual(record["expected_head_sha"], SECOND_HEAD_SHA)
        self.assertEqual(resumed.broker.submit_calls[0]["title"], TASK["title"])
        self.assertEqual(resumed.broker.submit_calls[0]["expected_head_sha"], PR_HEAD_SHA)
        self.assertIn("pr-checks failed", record["context"]["ci_diagnostics"][0])
        self.assertEqual(self.notifier_posts()[1:], [("/v1/sessions/close", {"session_id": "sess-1"})])
        trace = self.state_dir / "traces" / "sess-1.jsonl"
        self.assertEqual(len(trace.read_text(encoding="utf-8").splitlines()), len(record["trace"]),
                         "events emitted before the restart are not emitted again")

    def test_a_replayed_delivery_is_idempotent_and_leaves_the_record_untouched(self):
        self.start_task(Bindings(PENDING))
        self.server._server.set_app(self.host(Bindings(
            FAILURE, CiStatus(state="pending", head_sha=SECOND_HEAD_SHA),
            heads=(SECOND_HEAD_SHA,), turns=8)))

        status, _ = self.post(wake(), path=DEFAULT_PATH)
        self.assertEqual(status, 200)
        before = self.store().load("sess-1")
        self.assertEqual(before["termination"], "ci_pending")
        host = self.server._server.get_app()
        calls_before = len(host._model.calls)

        status, payload = self.post(wake(), path=DEFAULT_PATH)

        self.assertEqual((status, payload["metadata"]["wake"]), (200, "duplicate_delivery"))
        self.assertEqual(self.store().load("sess-1"), before)
        self.assertEqual(len(host._model.calls), calls_before, "the replay never reaches the model")

    def test_an_unreadable_record_is_a_500(self):
        self.start_task(Bindings(PENDING))
        connection = sqlite3.connect(self.state_dir / SQLITE_FILENAME)
        connection.execute("UPDATE agent_sessions SET record = '{not json' WHERE session_id = 'sess-1'")
        connection.commit()
        connection.close()
        self.server._server.set_app(self.host(Bindings(SUCCESS_CI)))

        status, payload = self.post(wake(), path=DEFAULT_PATH)

        self.assertEqual((status, payload), (500, {"error": "internal_error"}))

    def test_an_exhausted_token_pool_is_a_503(self):
        self.start_task(Bindings(PENDING), sessions=("sess-1",))

        status, payload = self.post(TASK)

        self.assertEqual((status, payload), (503, {"error": "ERR_SESSION_POOL_EXHAUSTED"}))

    def test_the_entries_reject_unauthenticated_malformed_and_unknown_requests(self):
        self.host(Bindings(PENDING))
        cases = [
            (dict(body=TASK, bearer=None), 401, "unauthorized"),
            (dict(body=TASK, bearer="Bearer " + "x" * 40), 401, "unauthorized"),
            (dict(body={**TASK, "repo_id": 0}), 400, "repo_id must be a positive integer"),
            (dict(body={**TASK, "extra": 1}), 400, "unexpected top-level keys"),
            (dict(body={k: v for k, v in TASK.items() if k != "title"}), 400, "unexpected top-level keys"),
            (dict(body={**TASK, "base_sha": "abc"}), 400, "base_sha must be 40 hex chars"),
            (dict(body={**TASK, "ci_workflow_ids": [7, 7]}), 400,
             "ci_workflow_ids must be distinct positive integers"),
            (dict(body=b"{not json"), 400, "malformed JSON"),
            (dict(body=TASK, method="PUT"), 405, "method_not_allowed"),
            (dict(body=wake(), path=DEFAULT_PATH), 404, "unknown_session"),
            (dict(body=wake(session_id="sess-9"), path=DEFAULT_PATH), 404, "unknown_session"),
            (dict(body={}, path="/v1/other"), 404, "unexpected_path"),
        ]
        for request, status, problem in cases:
            with self.subTest(request=request):
                reply_status, payload = self.post(**request)
                self.assertEqual(reply_status, status)
                if problem is not None:
                    self.assertEqual(payload, {"error": problem})
        self.assertFalse(self.store().exists("sess-9"))

    def test_task_failures_release_the_claimed_token(self):
        class Broken(Bindings):
            def repo_for(self, state):
                raise OSError("broker unreachable")

        self.host(Broken())
        self.post(TASK)
        self.wait_for(lambda: not self.server._server.get_app()._inflight)
        self.assertFalse(self.store().exists("sess-1"))

        status, _ = self.post(TASK)

        self.assertEqual(status, 202, "a session whose record was never written can be claimed again")


class _RuntimeFixture(unittest.TestCase):
    def setUp(self):
        self.work = tempfile.TemporaryDirectory()
        self.addCleanup(self.work.cleanup)
        root = Path(self.work.name)
        for name in ("runtime.key", "model.key", "ca.pem", "cert.pem", "key.pem"):
            (root / name).write_text("value-" + name, encoding="utf-8")
        (root / "bx.json").write_text(json.dumps({"sess-1": "token-000000000001"}), encoding="utf-8")
        (root / "admin.token").write_text("admin-token-0123456789abcdef", encoding="utf-8")
        self.base = {
            "SHIPMATE_LISTEN": "127.0.0.1:9100",
            "SHIPMATE_STATE_DIR": str(root / "state"),
            "SHIPMATE_RUNTIME_API_KEY_FILE": str(root / "runtime.key"),
            "SHIPMATE_BUILDEXECD_SESSIONS": str(root / "bx.json"),
            "SHIPMATE_BROKER_ORIGIN": "https://127.0.0.1:8443",
            "SHIPMATE_BROKER_CA_FILE": str(root / "ca.pem"),
            "SHIPMATE_BROKER_CLIENT_CERT": str(root / "cert.pem"),
            "SHIPMATE_BROKER_CLIENT_KEY": str(root / "key.pem"),
            "SHIPMATE_BROKER_ADMIN_URL": "http://127.0.0.1:9101/admin",
            "SHIPMATE_BROKER_ADMIN_TOKEN_FILE": str(root / "admin.token"),
            "SHIPMATE_BROKER_SNAPSHOT_DIR": "/opt/buildexecd/state/snapshots",
            "SHIPMATE_AGENT_SERVICES": "unix",
            "SHIPMATE_BUILDEXECD_URL": "unix:///run/shipmate/buildexecd.sock",
            "SHIPMATE_NOTIFIER_URL": "http://127.0.0.1:18090",
        }


class TaskStatusTest(_RuntimeFixture):
    """直接调用 WSGI 入口，用真实 SQLite 和 JSONL 验证任务查询。"""

    def setUp(self):
        super().setUp()
        self.config = RuntimeConfig.from_env({**self.base, "SHIPMATE_BUILD_PRESET": "web-generic"})
        self.store = SqliteSessionStore(self.config.state_dir / SQLITE_FILENAME)
        self.bindings = Bindings(PENDING, FAILURE, CiStatus(state="success", head_sha=SECOND_HEAD_SHA),
                                 heads=(PR_HEAD_SHA, SECOND_HEAD_SHA))
        self.bindings.broker.files = {"main.py": b"import http.server\n"}
        self.host = RuntimeHost(self.config, self.store, self.bindings.model,
                                sandbox_for=self.bindings.sandbox_for, repo_for=self.bindings.repo_for)
        self.bearer = "Bearer " + self.config.api_key
        self.notifier = self.enterContext(mock.patch.object(self.host, "_sync_notifier"))

    def request(self, path="/v1/tasks", *, method="GET", body=None, bearer=None):
        raw = json.dumps(body).encode() if body is not None else b""
        env = {"PATH_INFO": path, "REQUEST_METHOD": method, "CONTENT_LENGTH": str(len(raw)),
               "wsgi.input": io.BytesIO(raw), "HTTP_AUTHORIZATION": self.bearer if bearer is None else bearer}
        response = mock.Mock()
        data = b"".join(self.host(env, response))
        status, headers = response.call_args.args
        self.assertEqual(dict(headers)["Cache-Control"], "no-store")
        return int(status.split()[0]), json.loads(data)

    def test_read_routes_require_auth_and_reject_invalid_requests(self):
        for path in ("/v1/tasks", "/v1/tasks/sess-1"):
            for bearer in ("", "Bearer wrong"):
                self.assertEqual(self.request(path, bearer=bearer), (401, {"error": "unauthorized"}))
            self.assertEqual(self.request(path, method="DELETE")[0], 405)
        self.assertEqual(self.request("/v1/tasks/sess-1", method="POST", body=TASK)[0], 405)
        for sid in ("", "..", "../x", "a/b", "a b", "a" * 129):
            self.assertEqual(self.request("/v1/tasks/" + sid)[0], 400)
        self.assertEqual(self.request("/v1/tasks/sess-1"), (404, {"error": "unknown_session"}))
        self.assertEqual(self.request(), (200, {"tasks": []}))
        self.notifier.assert_not_called()

    def test_bad_preset_or_unknown_keys_never_claim_a_session(self):
        for preset in (None, 1, False, [], "", "-test", "WEB", "a/b", "x" * 65, "web\n"):
            with self.subTest(preset=preset):
                self.assertEqual(self.request(method="POST", body={**TASK, "build_preset": preset})[0], 400)
        valid = {**TASK, "build_preset": "web-generic"}
        for body in ({**valid, "auto_skills": False}, {k: v for k, v in valid.items() if k != "repo"}):
            self.assertEqual(self.request(method="POST", body=body), (400, {"error": "unexpected top-level keys"}))
        self.assertEqual(self.request(), (200, {"tasks": []}))

    def test_preset_override_and_auto_skills_survive_resume(self):
        with mock.patch.object(threading.Thread, "start", threading.Thread.run):
            code, response = self.request(method="POST", body={**TASK, "build_preset": "web_custom"})
        self.assertEqual((code, response), (202, {"session_id": "sess-1", "status": "accepted"}))
        saved = self.store.load("sess-1")
        self.assertTrue(saved["context"]["auto_skills"])
        self.assertEqual(saved["context"]["build_preset"], "web_custom")
        self.assertEqual(saved["context"]["skills"], ["containerize-python-web", "fix-ci-failure"])
        path = "/v1/tasks/sess-1"
        code, pending = self.request(path)
        self.assertEqual((code, pending["status"]), (200, "ci_pending"))
        for key in ("phase", "termination", "escalation_detail", "builds_used", "rounds_used", "tokens_used",
                    "proposal", "ci_results", "human_todo_md", "trace"):
            self.assertEqual(pending[key], saved[key])
        self.assertEqual(self.store.load("sess-1"), saved)
        self.assertEqual(self.request(), (200, {"tasks": [{
            "session_id": "sess-1", "repo": TASK["repo"], "status": "ci_pending",
            "termination": "ci_pending", "proposal": saved["proposal"]}]}))
        self.assertEqual(self.request(DEFAULT_PATH, method="POST", body=wake())[0], 200)
        code, completed = self.request(path)
        self.assertEqual((code, completed["status"], completed["termination"]), (200, "completed", "success"))
        self.assertEqual(completed["proposal"], {"pr_number": 7, "head_sha": SECOND_HEAD_SHA})
        self.assertEqual(completed["trace"][-1]["node"], "finalize")
        self.assertEqual([call[1] for call in self.bindings.builder.calls], ["web_custom", "web_custom"])
        self.assertIn("containerize-python-web", self.bindings.model.calls[1][0].content)
        self.assertEqual(self.notifier.call_count, 2)

    def test_running_trace_and_sorted_list_include_archived_sessions(self):
        self.store.save("archived", {"repo": "old", "termination": "success", "phase": "ci_read"})
        with mock.patch.object(threading.Thread, "start", autospec=True) as start:
            self.assertEqual(self.request(method="POST", body=TASK)[0], 202)
        path = "/v1/tasks/sess-1"
        running = {"session_id": "sess-1", "status": "running", "phase": "running",
                   "termination": None, "trace": []}
        self.assertEqual(self.request(path), (200, running))
        self.assertEqual(self.request(), (200, {"tasks": [
            {"session_id": "archived", "status": "completed", "termination": "success",
             "repo": "old", "proposal": None},
            {"session_id": "sess-1", "status": "running", "termination": None,
             "repo": TASK["repo"], "proposal": None},
        ]}))
        trace = self.config.state_dir / "traces" / "sess-1.jsonl"
        trace.parent.mkdir()
        trace.write_bytes(b'{"node":"analyze","session_token":"hidden","proposed_diff":"private"}\n{"node":')
        self.assertEqual(self.request(path), (200, {**running, "trace": [{"node": "analyze"}]}))
        self.assertFalse(self.store.exists("sess-1"))
        trace.unlink()
        during_sync = []
        self.notifier.side_effect = lambda state: during_sync.append((self.request(), self.request(path)))
        start.call_args.args[0].run()
        self.assertEqual(self.bindings.builder.calls[0][1], "web-generic")
        self.assertEqual(self.request(path)[1]["status"], "ci_pending")
        self.assertEqual(during_sync, [(self.request(), self.request(path))])

    def test_status_excludes_credentials_diff_and_private_record_fields(self):
        hidden = {"token": "private-token", "proposed_diff": "private-patch"}
        proposal = {"pr_number": 7, "head_sha": PR_HEAD_SHA}
        self.store.save("sess-1", {
            **hidden, "context": {"secret": "private-context"}, "phase": "ci_read", "termination": "success",
            "repo": "demo " + self.config.api_key, "proposal": {**proposal, **hidden},
            "escalation_detail": self.config.broker_admin_token,
            "human_todo_md": "password=private-password\nsk-private-model-key-12345678",
            "ci_results": [{"state": "success", **hidden}],
            "trace": [{"node": "sandbox_build", "summary": self.config.buildexecd_sessions["sess-1"], **hidden},
                      {"node": "propose", "summary": "diff --git a/path b/path\n+private-line"}],
        })
        for path in ("/v1/tasks", "/v1/tasks/sess-1"):
            code, data = self.request(path)
            self.assertEqual(code, 200)
            raw = json.dumps(data)
            for value in ("private-", "proposed_diff", "diff --git", self.config.api_key,
                          self.config.broker_admin_token, self.config.buildexecd_sessions["sess-1"]):
                self.assertNotIn(value, raw)
            self.assertEqual((data["tasks"][0] if "tasks" in data else data)["proposal"], proposal)


class RuntimeConfigTest(_RuntimeFixture):
    def test_preset_defaults_and_exact_grammar(self):
        self.assertEqual(RuntimeConfig.from_env(self.base).build_preset, "student-app")
        for preset in ("web-generic", "0", "a" * 64, "web_generic-1"):
            config = RuntimeConfig.from_env({**self.base, "SHIPMATE_BUILD_PRESET": preset})
            self.assertEqual(config.build_preset, preset)
        for preset in ("", " ", "web ", "_bad", "WEB", "../web", "a" * 65, "web\n"):
            with self.subTest(preset=preset), self.assertRaisesRegex(RuntimeConfigError, "SHIPMATE_BUILD_PRESET"):
                RuntimeConfig.from_env({**self.base, "SHIPMATE_BUILD_PRESET": preset})

    def test_each_backend_is_selected_by_its_own_variable(self):
        config = RuntimeConfig.from_env(self.base)
        self.assertEqual((config.mode, config.agent_tls), ("unix", None))
        self.assertEqual(config.buildexecd_sessions, {"sess-1": "token-000000000001"})
        self.assertEqual(config.broker_origin, "https://127.0.0.1:8443")
        self.assertEqual((config.broker_admin_url, config.broker_snapshot_dir),
                         ("http://127.0.0.1:9101/admin", "/opt/buildexecd/state/snapshots"))

        https = {**self.base, "SHIPMATE_AGENT_SERVICES": "https",
                 "SHIPMATE_BUILDEXECD_URL": "https://agent-services.example.invalid",
                 "SHIPMATE_NOTIFIER_URL": "https://agent-services.example.invalid",
                 "SHIPMATE_AGENT_CA_FILE": self.base["SHIPMATE_BROKER_CA_FILE"],
                 "SHIPMATE_AGENT_CERT_FILE": str(Path(self.work.name) / "cert.pem"),
                 "SHIPMATE_AGENT_KEY_FILE": str(Path(self.work.name) / "key.pem")}
        config = RuntimeConfig.from_env(https)
        self.assertEqual(config.mode, "https")
        self.assertEqual(config.agent_tls[0].name, "ca.pem")

    def test_unknown_values_missing_files_and_mismatched_channels_refuse_to_start(self):
        cases = [
            ({**self.base, "SHIPMATE_AGENT_SERVICES": "tcp"}, "SHIPMATE_AGENT_SERVICES"),
            ({k: v for k, v in self.base.items() if k != "SHIPMATE_AGENT_SERVICES"},
             "SHIPMATE_AGENT_SERVICES"),
            ({k: v for k, v in self.base.items() if k != "SHIPMATE_BUILDEXECD_URL"},
             "SHIPMATE_BUILDEXECD_URL"),
            ({**self.base, "SHIPMATE_AGENT_SERVICES": "unix",
              "SHIPMATE_BUILDEXECD_URL": "https://agent.example.invalid",
              "SHIPMATE_NOTIFIER_URL": "unix:///run/shipmate/notifier.sock"}, "unix://"),
            ({**self.base, "SHIPMATE_AGENT_SERVICES": "https",
              "SHIPMATE_BUILDEXECD_URL": "https://agent.example.invalid",
              "SHIPMATE_NOTIFIER_URL": "unix:///run/shipmate/notifier.sock"}, "is required"),
            ({**self.base, "SHIPMATE_AGENT_SERVICES": "https",
              "SHIPMATE_BUILDEXECD_URL": "https://agent.example.invalid",
              "SHIPMATE_NOTIFIER_URL": "https://agent.example.invalid"}, "is required"),
            ({**self.base, "SHIPMATE_AGENT_SERVICES": "https",
              "SHIPMATE_BUILDEXECD_URL": "https://agent.example.invalid",
              "SHIPMATE_NOTIFIER_URL": "https://agent.example.invalid",
              "SHIPMATE_AGENT_CA_FILE": "/absent/ca.pem",
              "SHIPMATE_AGENT_CERT_FILE": str(Path(self.work.name) / "cert.pem"),
              "SHIPMATE_AGENT_KEY_FILE": str(Path(self.work.name) / "key.pem")}, "/absent/ca.pem"),
            ({**self.base, "SHIPMATE_AGENT_CA_FILE": self.base["SHIPMATE_BROKER_CA_FILE"]},
             "SHIPMATE_AGENT_CA_FILE"),
            ({**self.base, "SHIPMATE_NOTIFIER_URL": "http://18090"}, "SHIPMATE_NOTIFIER_URL"),
            ({**self.base, "SHIPMATE_LISTEN": "0.0.0.0:9100"}, "SHIPMATE_LISTEN"),
            ({**self.base, "SHIPMATE_LISTEN": "9100"}, "SHIPMATE_LISTEN"),
            ({k: v for k, v in self.base.items() if k != "SHIPMATE_RUNTIME_API_KEY_FILE"},
             "SHIPMATE_RUNTIME_API_KEY_FILE"),
            ({**self.base, "SHIPMATE_BROKER_CA_FILE": "/absent/ca.pem"}, "/absent/ca.pem"),
            ({**self.base, "SHIPMATE_BUILDEXECD_SESSIONS": "/absent/bx.json"}, "/absent/bx.json"),
        ]
        for environ, problem in cases:
            with self.subTest(problem=problem), self.assertRaises(RuntimeConfigError) as caught:
                RuntimeConfig.from_env(environ)
            self.assertIn(problem, str(caught.exception))

    def test_a_token_file_must_map_session_ids_to_tokens(self):
        bad = Path(self.work.name) / "bad.json"
        for content in ("[]", "{}", '{"sess": 1}', '{"../x": "t"}', "not json"):
            bad.write_text(content, encoding="utf-8")
            with self.subTest(content=content), self.assertRaises(RuntimeConfigError):
                RuntimeConfig.from_env({**self.base, "SHIPMATE_BUILDEXECD_SESSIONS": str(bad)})

    def test_main_exits_2_when_the_configuration_is_refused(self):
        short = Path(self.work.name) / "short.token"
        short.write_text("short", encoding="utf-8")
        for name, value, problem in (
                ("SHIPMATE_AGENT_SERVICES", "tcp", "SHIPMATE_AGENT_SERVICES must be one of"),
                ("SHIPMATE_BROKER_ADMIN_TOKEN_FILE", None, "SHIPMATE_BROKER_ADMIN_TOKEN_FILE"),
                ("SHIPMATE_BROKER_ADMIN_TOKEN_FILE", str(short), "at least 16 characters")):
            environ = {k: v for k, v in self.base.items() if k != name}
            if value is not None:
                environ[name] = value
            stderr = io.StringIO()
            with mock.patch.object(os, "environ", environ), \
                    contextlib.redirect_stderr(stderr):
                self.assertEqual(main(), 2)
            with self.subTest(variable=name, value=value):
                self.assertIn(problem, stderr.getvalue())


if __name__ == "__main__":
    unittest.main()
