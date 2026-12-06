"""agent.adapters.resume_entry 单元测试：notifier 词法 → ksadk_resume → GraphRuntime.resume。

入口经标准库 WSGI 服务器跑在回环端口上，由真实 HTTP 客户端驱动；运行时是 GraphRuntime
加确定性假件，绑定层用最小回调模拟（取 State → resume → 返回）。
"""

from __future__ import annotations

import http.client
import json
import threading
import time
import unittest
from socketserver import ThreadingMixIn
from wsgiref.simple_server import WSGIRequestHandler, WSGIServer

from agent.adapters.resume_entry import (
    ResumeEntry,
    WakeEntryRejected,
    ksadk_resume_item,
    wake_from_resume,
    wake_request_problem,
)
from agent.graph import CI_PENDING, SUCCESS, WakeRejected
from agent.graph.tests.test_resume import (
    FAILURE,
    PENDING,
    SUCCESS_CI,
    Rig,
    record_of,
    wake_for,
)

TOKEN = "ak-" + "t" * 40
BEARER = "Bearer " + TOKEN


class _Host:
    """多线程 WSGI 宿主：回环地址、内核分配端口。"""

    def __init__(self, app):
        class Handler(WSGIRequestHandler):
            def log_message(self, *args):
                pass

        class Threaded(ThreadingMixIn, WSGIServer):
            daemon_threads = True

        self._server = Threaded(("127.0.0.1", 0), Handler)
        self._server.set_app(app)
        self.port = self._server.server_port
        threading.Thread(target=self._server.serve_forever, kwargs={"poll_interval": 0.05},
                         daemon=True).start()

    def post(self, body, *, path="/v1/responses", token=BEARER, method="POST"):
        raw = body if isinstance(body, bytes) else json.dumps(body).encode("utf-8")
        headers = {"Content-Type": "application/json", "Content-Length": str(len(raw))}
        if token is not None:
            headers["Authorization"] = token
        conn = http.client.HTTPConnection("127.0.0.1", self.port, timeout=10)
        try:
            conn.request(method, path, body=raw, headers=headers)
            reply = conn.getresponse()
            payload = reply.read()
            try:
                parsed = json.loads(payload)
            except ValueError:
                parsed = payload.decode("utf-8", "replace")
            return reply.status, parsed
        finally:
            conn.close()

    def close(self):
        self._server.shutdown()
        self._server.server_close()


def _platform_request(wake, **extra):
    """平台文档 §6.2 的通用 interrupt 恢复请求。"""
    return {"session_id": wake["session_id"], "stream": False,
            "input": [{"type": "ksadk_resume", "interrupt_id": "intr_123", "value": wake}],
            **extra}


class ResumeEntryTest(unittest.TestCase):
    def setUp(self):
        self.rig = Rig()

    def _entry(self, **options):
        rig = self.rig

        def resume(session_id, wake):
            if session_id != rig.state.session_id:
                raise WakeRejected("session_not_suspended")
            return rig.runtime.resume(rig.state, wake)

        entry = ResumeEntry(resume, token=TOKEN, **options)
        self.host = _Host(entry)
        self.addCleanup(self.host.close)
        return entry

    def test_notifier_vocabulary_is_converted_to_ksadk_resume_and_resumes(self):
        state = self.rig.suspend()
        self.rig.broker.script(FAILURE, PENDING)
        entry = self._entry()

        status, payload = self.host.post(wake_for())

        self.assertEqual((status, payload["object"], payload["status"], payload["session_id"]),
                         (200, "response", "incomplete", "sess-1"))
        self.assertEqual(payload["incomplete_details"], {"reason": "approval_required"})
        self.assertEqual(payload["metadata"], {"termination": "ci_pending", "wake": "applied"})
        self.assertEqual(payload["output_text"], "ci_self_heal: ci_pending")
        self.assertEqual(payload["output"][0]["content"],
                         [{"type": "output_text", "text": "ci_self_heal: ci_pending"}])
        self.assertTrue(payload["id"].startswith("resp_"))
        self.assertEqual((state.termination, state.rounds_used, state.builds_used),
                         (CI_PENDING, 1, 2))
        self.assertEqual(entry.journal, [{
            "vocabulary": "notifier",
            "item": {"type": "ksadk_resume", "value": wake_for()},
            "status": 200, "reason": "ci_pending",
        }])

    def test_platform_vocabulary_resumes_through_the_same_entry(self):
        state = self.rig.suspend()
        self.rig.broker.script(SUCCESS_CI)
        entry = self._entry()

        status, payload = self.host.post(_platform_request(wake_for(), model="glm-5.1"))

        self.assertEqual((status, payload["status"], payload["incomplete_details"]), (200, "completed", None))
        self.assertEqual(payload["metadata"], {"termination": "success", "wake": "applied"})
        self.assertEqual(state.termination, SUCCESS)
        self.assertEqual(entry.journal, [{
            "vocabulary": "ksadk_resume",
            "item": {"type": "ksadk_resume", "value": wake_for(), "interrupt_id": "intr_123"},
            "status": 200, "reason": "success",
        }])

    def test_unauthenticated_requests_never_reach_the_runtime(self):
        state = self.rig.suspend()
        entry = self._entry()

        for token in (None, "Bearer ak-wrong", TOKEN, ""):
            with self.subTest(token=token):
                self.assertEqual(self.host.post(wake_for(), token=token),
                                 (401, {"error": "unauthorized"}))

        self.assertEqual((entry.journal, state.termination, len(self.rig.model.calls)),
                         ([], CI_PENDING, 1))

    def test_contract_violations_are_rejected_before_the_runtime(self):
        state = self.rig.suspend()
        entry = self._entry()
        cases = [
            (b"{not json", "malformed JSON"),
            (["wake"], "body is not a JSON object"),
            ({**wake_for(), "branch": "approve_production"}, "branch must be ci_self_heal"),
            ({k: v for k, v in wake_for().items() if k != "event"},
             "unexpected top-level keys"),
            ({"session_id": "sess-1"}, "unsupported resume request"),
            ({"session_id": "sess-1", "input": "hello"},
             "input must hold exactly one ksadk_resume item"),
            ({"session_id": "sess-1", "input": [{"type": "message", "value": wake_for()}]},
             "input must hold exactly one ksadk_resume item"),
            ({"session_id": "sess-1",
              "input": [{"type": "ksadk_resume", "value": wake_for()},
                        {"type": "ksadk_resume", "value": wake_for()}]},
             "input must hold exactly one ksadk_resume item"),
            ({"session_id": "sess-1", "input": [{"type": "ksadk_resume"}]},
             "ksadk_resume item has no value"),
            ({"session_id": "sess-1", "input": [{"type": "ksadk_resume", "value": {"approved": True}}]},
             "unexpected top-level keys"),
        ]
        for body, problem in cases:
            with self.subTest(problem=problem):
                self.assertEqual(self.host.post(body), (400, {"error": problem}))

        self.assertEqual((entry.journal, state.termination), ([], CI_PENDING))

    def test_semantic_rejections_answer_409_with_the_reason(self):
        state = self.rig.suspend()
        entry = self._entry()
        untouched = record_of(state)
        cases = [
            (wake_for(event={"delivery_id": "d-9", "head_sha": "0" * 40}), "stale_head_sha"),
            (wake_for(event={"delivery_id": "d-9", "pr_number": 8}), "pr_mismatch"),
            (wake_for(session_id="sess-other"), "session_not_suspended"),
            (_platform_request(wake_for(event={"delivery_id": "d-9", "head_sha": "0" * 40})), "stale_head_sha"),
        ]
        for wake, reason in cases:
            with self.subTest(reason=reason):
                self.assertEqual(self.host.post(wake), (409, {"error": reason}))

        self.assertEqual(record_of(state), untouched)
        self.assertEqual(entry.journal, [])

        self.rig.broker.script(SUCCESS_CI)
        self.host.post(wake_for())
        self.assertEqual(self.host.post(wake_for(event={"delivery_id": "d-2"})),
                         (409, {"error": "session_not_suspended"}))

    def test_a_replayed_delivery_is_answered_idempotently(self):
        state = self.rig.suspend()
        self.rig.broker.script(FAILURE, PENDING)
        entry = self._entry()

        first = self.host.post(wake_for())
        untouched = record_of(state)
        second = self.host.post(wake_for())

        self.assertEqual(first[1]["status"], "incomplete")
        self.assertEqual(second[0], 200)
        self.assertEqual(second[1]["metadata"], {"termination": None, "wake": "duplicate_delivery"})
        self.assertEqual(second[1]["output_text"], "wake already applied: duplicate_delivery")
        self.assertEqual(record_of(state), untouched)
        self.assertEqual([e["reason"] for e in entry.journal], ["ci_pending", "duplicate_delivery"])
        self.assertEqual(len(self.rig.model.calls), 2, "a replay must not run another self-heal turn")

    def test_method_path_and_body_size_guards(self):
        self.rig.suspend()
        entry = self._entry(max_body_bytes=64)

        self.assertEqual(self.host.post(wake_for(), method="GET"), (405, {"error": "method_not_allowed"}))
        self.assertEqual(self.host.post(wake_for(), path="/v1/chat/completions"),
                         (404, {"error": "unexpected_path"}))
        self.assertEqual(self.host.post(b"x" * 65), (413, {"error": "body_too_large"}))
        self.assertEqual(entry.journal, [])

    def test_runtime_failures_answer_500_without_details(self):
        self.rig.suspend()
        secret = "Authorization: Bearer sk-live-0123456789"

        def broken(session_id, wake):
            raise RuntimeError(secret)

        host = _Host(ResumeEntry(broken, token=TOKEN))
        self.addCleanup(host.close)

        status, payload = host.post(wake_for())

        self.assertEqual((status, payload), (500, {"error": "internal_error"}))
        self.assertNotIn(secret, json.dumps(payload))

    def test_requests_for_one_session_are_serialized(self):
        self.rig.suspend()
        entered, release = threading.Event(), threading.Event()
        active, peak = [], []

        def resume(session_id, wake):
            active.append(1)
            peak.append(len(active))
            entered.set()
            release.wait(5)
            active.pop()
            return self.rig.state

        host = _Host(ResumeEntry(resume, token=TOKEN))
        self.addCleanup(host.close)
        first = threading.Thread(target=lambda: host.post(wake_for()))
        second = threading.Thread(target=lambda: host.post(wake_for(event={"delivery_id": "d-2"})))
        first.start()
        self.assertTrue(entered.wait(5))
        second.start()
        time.sleep(0.2)

        self.assertEqual(peak, [1], "the second request must wait for the first to finish")
        release.set()
        first.join(5)
        second.join(5)
        self.assertEqual(peak, [1, 1])

    def test_the_entry_never_serves_unauthenticated(self):
        for token in ("", None, 7):
            with self.subTest(token=token), self.assertRaises(ValueError):
                ResumeEntry(lambda session_id, wake: None, token=token)
        with self.assertRaises(ValueError):
            ResumeEntry(lambda session_id, wake: None, token=TOKEN, max_body_bytes=0)


class ResumeVocabularyTest(unittest.TestCase):
    def test_wake_request_problem_accepts_exactly_the_notifier_body(self):
        self.assertEqual(wake_request_problem(wake_for()), "")
        omitempty_dropped = wake_for()
        del omitempty_dropped["event"]["workflow_path"], omitempty_dropped["event"]["repo_full_name"]
        self.assertEqual(wake_request_problem(omitempty_dropped), "")

    def test_wake_request_problem_rejects_any_other_shape(self):
        missing = object()
        cases = [
            ((None, "branch"), "approve_production", "branch must be ci_self_heal"),
            ((None, "resume"), "openai_mcp_approval", "resume must be ksadk_resume"),
            ((None, "reason"), "ci_success", "reason must be ci_failure"),
            ((None, "session_id"), "", "session_id must be a non-empty string"),
            ((None, "model"), "glm-5.1", "unexpected top-level keys"),
            ((None, "event"), missing, "unexpected top-level keys"),
            (("event", "delivery_id"), missing, "unexpected event keys"),
            (("event", "approved"), True, "unexpected event keys"),
            (("event", "conclusion"), "success", "event.conclusion must be failure"),
            (("event", "head_sha"), "HEAD", "event.head_sha must be 40 hex chars"),
            (("event", "pr_number"), "7", "event.pr_number must be an integer"),
        ]
        for (parent, name), value, problem in cases:
            body = wake_for()
            target = body["event"] if parent else body
            if value is missing:
                del target[name]
            else:
                target[name] = value
            with self.subTest(name=name, value=value):
                self.assertEqual(wake_request_problem(body), problem)
        for body in (None, [], "wake", 1):
            with self.subTest(body=body):
                self.assertEqual(wake_request_problem(body), "body is not a JSON object")

    def test_the_platform_documented_shape_is_not_a_wake_request(self):
        # 原生词法的恢复载荷在 input 项里：这正是入口要做转换的原因。
        self.assertEqual(wake_request_problem(_platform_request(wake_for())),
                         "unexpected top-level keys")

    def test_conversion_helpers(self):
        wake = wake_for()

        item = ksadk_resume_item(wake)

        self.assertEqual(item, {"type": "ksadk_resume", "value": wake})
        wake["event"]["run_id"] = 999
        self.assertEqual(item["value"]["event"]["run_id"], 511, "the item owns a copy")
        self.assertEqual(wake_from_resume(item["value"]), item["value"])
        with self.assertRaises(WakeEntryRejected) as caught:
            wake_from_resume({"approved": True})
        self.assertEqual((caught.exception.status, caught.exception.problem),
                         (400, "unexpected top-level keys"))


if __name__ == "__main__":
    unittest.main()
