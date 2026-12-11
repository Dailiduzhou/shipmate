"""运行入口：notifier 的 ``WakeRequest`` → 平台 ``ksadk_resume`` → ``GraphRuntime.resume``。

``cmd/notifier`` 把 ``WakeRequest``（``session_id`` / ``resume`` / ``branch`` / ``reason`` /
``event``）直接 POST 到 ``endpoint + resume_path``；星源 AgentEngine 原生 ``POST /v1/responses``
只认 ``input: [{"type": "ksadk_resume", "interrupt_id": …, "value": …}]``（``input`` 必填，
未知顶层字段被忽略）。两种词法在运行入口归一，notifier 无需改动：

    notifier 词法 WakeRequest     ──┐
                                   ├─▶ ksadk_resume 项 ──value──▶ GraphRuntime.resume(state, wake)
    平台词法 input: [ksadk_resume] ──┘

在原生 LangGraph 运行时上，图的中断点拿到的就是该项的 ``value``：节点里用
``wake_from_resume`` 取回 ``WakeRequest`` 再续跑。

入口是 WSGI 应用（仅标准库），由部署方或验收 harness 托管，是入站信任边界：Bearer
运行时 API Key、请求体契约与同会话串行都在这里完成。响应按平台 ``/v1/responses`` 的形态
返回：续跑后再次挂起是 ``incomplete``，其余终态是 ``completed``，对 notifier 都是 2xx。
"""

from __future__ import annotations

import copy
import hmac
import http.client
import json
import logging
import re
import threading
import time
import uuid
from contextlib import contextmanager
from typing import Any, Callable, Iterator, Mapping

from agent.graph.runtime import (
    WAKE_BRANCH_CI_SELF_HEAL,
    WAKE_REASON_CI_FAILURE,
    WAKE_RESUME,
    WakeRejected,
)
from agent.graph.state import CI_PENDING

KSADK_RESUME = "ksadk_resume"
DEFAULT_PATH = "/v1/responses"
MAX_BODY_BYTES = 1 << 20

_REQUEST_KEYS = frozenset({"session_id", "resume", "branch", "reason", "event"})
_NOTIFIER_MARKERS = frozenset({"resume", "branch", "reason", "event"})
_EVENT_REQUIRED = frozenset({"delivery_id", "run_id", "workflow_id", "head_sha",
                             "pr_number", "repo_id", "conclusion"})
_EVENT_OPTIONAL = frozenset({"workflow_path", "repo_full_name"})   # omitempty on the Go side
_EVENT_INTS = ("run_id", "workflow_id", "pr_number", "repo_id")
_SHA40 = re.compile(r"[0-9a-f]{40}\Z")
_log = logging.getLogger("shipmate.agent.resume_entry")


class WakeEntryRejected(Exception):
    """入口以 HTTP ``status`` 拒绝请求；``problem`` 是稳定原因码，不含请求体。"""

    def __init__(self, status: int, problem: str):
        super().__init__(f"{status} {problem}")
        self.status = status
        self.problem = problem


def wake_request_problem(body: Any) -> str:
    """返回 ``body`` 为何不是 cmd/notifier 的 WakeRequest；恰为其请求体时返回空串。"""
    if not isinstance(body, dict):
        return "body is not a JSON object"
    if frozenset(body) != _REQUEST_KEYS:
        return "unexpected top-level keys"
    if body["resume"] != WAKE_RESUME:
        return f"resume must be {WAKE_RESUME}"
    if body["branch"] != WAKE_BRANCH_CI_SELF_HEAL:
        return f"branch must be {WAKE_BRANCH_CI_SELF_HEAL}"
    if body["reason"] != WAKE_REASON_CI_FAILURE:
        return f"reason must be {WAKE_REASON_CI_FAILURE}"
    if not isinstance(body["session_id"], str) or not body["session_id"]:
        return "session_id must be a non-empty string"
    event = body["event"]
    if not isinstance(event, dict):
        return "event is not an object"
    keys = frozenset(event)
    if not _EVENT_REQUIRED <= keys or not keys <= _EVENT_REQUIRED | _EVENT_OPTIONAL:
        return "unexpected event keys"
    for name in _EVENT_INTS:
        if not isinstance(event[name], int) or isinstance(event[name], bool):
            return f"event.{name} must be an integer"
    if not isinstance(event["delivery_id"], str) or not event["delivery_id"]:
        return "event.delivery_id must be a non-empty string"
    if not isinstance(event["head_sha"], str) or not _SHA40.fullmatch(event["head_sha"]):
        return "event.head_sha must be 40 hex chars"
    for name in _EVENT_OPTIONAL:
        if name in event and not isinstance(event[name], str):
            return f"event.{name} must be a string"
    if event["conclusion"] != "failure":
        return "event.conclusion must be failure"
    return ""


def ksadk_resume_item(wake: Mapping[str, Any]) -> dict[str, Any]:
    """notifier 的 WakeRequest → 平台的 ``ksadk_resume`` 项（恢复载荷放在 ``value``）。"""
    return {"type": KSADK_RESUME, "value": copy.deepcopy(dict(wake))}


def wake_from_resume(value: Any) -> dict[str, Any]:
    """图的中断点拿到的恢复值 → WakeRequest；不是该契约即以 400 拒绝。"""
    problem = wake_request_problem(value)
    if problem:
        raise WakeEntryRejected(400, problem)
    return value


def _normalize(body: Any) -> tuple[dict[str, Any], str]:
    """把入站请求体归一成平台的 ksadk_resume 项；返回 (项, 入站词法)。"""
    if not isinstance(body, dict):
        raise WakeEntryRejected(400, "body is not a JSON object")
    if "input" not in body and _NOTIFIER_MARKERS & frozenset(body):
        return ksadk_resume_item(body), "notifier"
    if "input" in body:
        items = body["input"]
        if (not isinstance(items, list) or len(items) != 1
                or not isinstance(items[0], dict) or items[0].get("type") != KSADK_RESUME):
            raise WakeEntryRejected(400, "input must hold exactly one ksadk_resume item")
        item = items[0]
        if "value" not in item:
            raise WakeEntryRejected(400, "ksadk_resume item has no value")
        normalized = {"type": KSADK_RESUME, "value": copy.deepcopy(item["value"])}
        if item.get("interrupt_id"):
            normalized["interrupt_id"] = str(item["interrupt_id"])
        return normalized, KSADK_RESUME
    raise WakeEntryRejected(400, "unsupported resume request")


def _response(status: str, session_id: str, text: str, *, termination: str | None,
               wake: str) -> dict[str, Any]:
    return {
        "id": "resp_" + uuid.uuid4().hex[:24],
        "object": "response",
        "created_at": int(time.time()),
        "status": status,
        "error": None,
        "incomplete_details": {"reason": "approval_required"} if status == "incomplete" else None,
        "instructions": None,
        "metadata": {"termination": termination, "wake": wake},
        "output": [{
            "id": "msg_" + uuid.uuid4().hex[:22], "type": "message", "status": "completed",
            "role": "assistant", "content": [{"type": "output_text", "text": text}],
        }],
        "output_text": text,
        "session_id": session_id,
    }


def authenticate(authorization: str | None, token: str) -> None:
    """入站信任边界：``Authorization: Bearer <运行时 API Key>`` 恒时校验，不符即 401。"""
    presented = (authorization or "").encode("utf-8")
    expected = ("Bearer " + token).encode("utf-8")
    if not hmac.compare_digest(presented, expected):
        raise WakeEntryRejected(401, "unauthorized")


def read_json_body(environ, max_body_bytes: int) -> Any:
    """读取并解析有上限的 JSON 请求体；超限 413，截断或非 JSON 400。"""
    try:
        length = int(environ.get("CONTENT_LENGTH") or 0)
    except ValueError:
        raise WakeEntryRejected(400, "invalid Content-Length") from None
    if length > max_body_bytes:
        raise WakeEntryRejected(413, "body_too_large")
    raw = environ["wsgi.input"].read(length) if length > 0 else b""
    if len(raw) < length:
        raise WakeEntryRejected(400, "truncated body")
    try:
        return json.loads(raw)
    except ValueError:
        raise WakeEntryRejected(400, "malformed JSON") from None


class ResumeEntry:
    """WSGI 应用：``POST <path>`` 收恢复请求，归一后经 ``resume(session_id, wake)`` 驱动运行时。

    ``resume`` 由绑定层提供（取 Checkpoint、调用 ``GraphRuntime.resume``、落盘）；它抛
    ``WakeRejected`` 表示语义拒绝。``journal`` 记录每条通过鉴权与契约校验并被处理的请求，
    不含令牌。入口不以无鉴权方式运行：``token``（运行时 API Key）必填。
    """

    def __init__(self, resume: Callable[[str, Mapping[str, Any]], Any], *,
                 token: str, path: str = DEFAULT_PATH,
                 max_body_bytes: int = MAX_BODY_BYTES):
        if not isinstance(token, str) or not token:
            raise ValueError("a runtime API key is required; the entry never serves unauthenticated")
        if not isinstance(max_body_bytes, int) or max_body_bytes <= 0:
            raise ValueError("max_body_bytes must be a positive integer")
        self.path = path
        self.journal: list[dict[str, Any]] = []
        self._resume = resume
        self._token = token
        self._max_body_bytes = max_body_bytes
        self._guard = threading.Lock()
        self._sessions: dict[str, list] = {}   # session_id → [Lock, 持有数]

    def __call__(self, environ, start_response):
        try:
            status, payload = self._handle(environ)
        except WakeEntryRejected as rejected:
            status, payload = rejected.status, {"error": rejected.problem}
        except Exception as exc:
            _log.error("resume entry failed: %s", type(exc).__name__)
            status, payload = 500, {"error": "internal_error"}
        body = json.dumps(payload, ensure_ascii=False).encode("utf-8")
        reason = http.client.responses.get(status, "")
        start_response(f"{status} {reason}".rstrip(), [
            ("Content-Type", "application/json"),
            ("Content-Length", str(len(body))),
            ("Cache-Control", "no-store"),
        ])
        return [body]

    def _handle(self, environ) -> tuple[int, dict[str, Any]]:
        if environ.get("REQUEST_METHOD") != "POST":
            raise WakeEntryRejected(405, "method_not_allowed")
        if environ.get("PATH_INFO", "") != self.path:
            raise WakeEntryRejected(404, "unexpected_path")
        authenticate(environ.get("HTTP_AUTHORIZATION"), self._token)
        item, vocabulary = _normalize(read_json_body(environ, self._max_body_bytes))
        wake = wake_from_resume(item["value"])
        status, payload, reason = self._dispatch(wake)
        with self._guard:
            self.journal.append({"vocabulary": vocabulary, "item": item,
                                 "status": status, "reason": reason})
        return status, payload

    def _dispatch(self, wake: Mapping[str, Any]) -> tuple[int, dict[str, Any], str]:
        session_id = wake["session_id"]
        with self._serial(session_id):
            try:
                state = self._resume(session_id, wake)
            except WakeRejected as exc:
                if exc.reason != "duplicate_delivery":
                    raise WakeEntryRejected(409, exc.reason) from None
                # 同一 delivery 重放：此前已处理，幂等返回 2xx，不让对端重试到死信。
                return (200, _response("completed", session_id,
                                      "wake already applied: duplicate_delivery",
                                      termination=None, wake="duplicate_delivery"),
                        exc.reason)
        termination = state.termination
        text = f"{WAKE_BRANCH_CI_SELF_HEAL}: {termination}"
        suspended = termination == CI_PENDING
        return (200, _response("incomplete" if suspended else "completed", session_id, text,
                               termination=termination, wake="applied"),
                termination)

    @contextmanager
    def _serial(self, session_id: str) -> Iterator[None]:
        """同会话串行：同一 session_id 的恢复请求不并发进入运行时。"""
        with self._guard:
            entry = self._sessions.setdefault(session_id, [threading.Lock(), 0])
            entry[1] += 1
        try:
            with entry[0]:
                yield
        finally:
            with self._guard:
                entry[1] -= 1
                if not entry[1]:
                    del self._sessions[session_id]


__all__ = [
    "DEFAULT_PATH", "KSADK_RESUME", "MAX_BODY_BYTES", "ResumeEntry", "WakeEntryRejected",
    "authenticate", "ksadk_resume_item", "read_json_body", "wake_from_resume",
    "wake_request_problem",
]
