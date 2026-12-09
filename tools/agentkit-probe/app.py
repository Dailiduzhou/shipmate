"""AgentKit 运行时探针：验证 A2（唤醒/恢复语义）与 F02（上下文上报）。

契约（docs.ksyun.com/documents/45546 AgentKit 运行时）：
- 容器监听环境变量 PORT（或 _FAAS_RUNTIME_PORT），健康检查 200；
- `POST /invocations` 返回 `{"response": "...", "session_id": "..."}`。

本服务额外做两件事：
1. 接受 notifier `WakeClient` 的恢复字段（`resume`/`branch`/`reason`/`event`）并在响应里回显，
   用来证明平台网关会把这类字段透传给运行时（A2）；
2. 配置 LANGFUSE_* 时把输入输出原文写进 Langfuse（F02）——直接调 ingestion API，
   不依赖 SDK，避免镜像构建时的依赖解析问题。
"""

from __future__ import annotations

import base64
import json
import os
import threading
import time
import urllib.error
import urllib.request
import uuid
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from typing import Any

PORT = int(os.environ.get("PORT") or os.environ.get("_FAAS_RUNTIME_PORT") or 8080)
APP_VERSION = os.environ.get("PROBE_VERSION", "v1")

LF_HOST = (os.environ.get("LANGFUSE_HOST") or os.environ.get("LANGFUSE_BASE_URL") or "").rstrip("/")
LF_PUBLIC = os.environ.get("LANGFUSE_PUBLIC_KEY", "")
LF_SECRET = os.environ.get("LANGFUSE_SECRET_KEY", "")
LF_ENABLED = bool(LF_HOST and LF_PUBLIC and LF_SECRET)


def _ts() -> str:
    return time.strftime("%Y-%m-%dT%H:%M:%S.000Z", time.gmtime())


def _ingest(events: list[dict[str, Any]]) -> None:
    """把一批事件发到 Langfuse ingestion API；失败只打日志，不影响运行时契约。"""
    if not LF_ENABLED or not events:
        return
    body = json.dumps({"batch": events}).encode("utf-8")
    token = base64.b64encode(f"{LF_PUBLIC}:{LF_SECRET}".encode()).decode()
    req = urllib.request.Request(
        f"{LF_HOST}/api/public/ingestion",
        data=body,
        headers={
            "Content-Type": "application/json",
            "Authorization": f"Basic {token}",
        },
        method="POST",
    )
    try:
        with urllib.request.urlopen(req, timeout=8) as resp:
            if resp.status >= 300:
                print(f"[probe] langfuse ingest status={resp.status}", flush=True)
    except urllib.error.URLError as exc:
        print(f"[probe] langfuse ingest failed: {exc}", flush=True)


def report(payload: dict[str, Any], reply: str, session_id: str) -> None:
    """写 trace + generation，带输入输出原文（F02 要看的正是这两个字段）。"""
    trace_id = uuid.uuid4().hex
    gen_id = uuid.uuid4().hex
    _ingest(
        [
            {
                "id": str(uuid.uuid4()),
                "type": "trace-create",
                "timestamp": _ts(),
                "body": {
                    "id": trace_id,
                    "name": "probe.turn",
                    "sessionId": session_id,
                    "input": payload,
                    "output": reply,
                    "metadata": {"probe": APP_VERSION},
                },
            },
            {
                "id": str(uuid.uuid4()),
                "type": "generation-create",
                "timestamp": _ts(),
                "body": {
                    "id": gen_id,
                    "traceId": trace_id,
                    "name": "probe.invocations",
                    "model": os.environ.get("PROBE_MODEL", "probe-echo"),
                    "input": payload,
                    "output": reply,
                    "startTime": _ts(),
                    "endTime": _ts(),
                },
            },
        ]
    )


def build_reply(payload: dict[str, Any]) -> str:
    text = payload.get("input") or payload.get("prompt") or ""
    if isinstance(text, list):
        text = " ".join(str(part) for part in text)
    resume = payload.get("resume")
    if resume:
        event = payload.get("event") or {}
        return json.dumps(
            {
                "probe": APP_VERSION,
                "resume_accepted": True,
                "resume": resume,
                "branch": payload.get("branch"),
                "reason": payload.get("reason"),
                "run_id": event.get("run_id"),
                "head_sha": (event.get("head_sha") or "")[:12],
                "echo": text,
            },
            ensure_ascii=False,
        )
    return json.dumps({"probe": APP_VERSION, "echo": text}, ensure_ascii=False)


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def _json(self, code: int, body: dict[str, Any]) -> None:
        raw = json.dumps(body, ensure_ascii=False).encode("utf-8")
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def do_GET(self) -> None:  # noqa: N802 (http.server 约定)
        if self.path in ("/healthz", "/health", "/"):
            self._json(200, {"status": "ok", "probe": APP_VERSION})
            return
        self._json(404, {"error": "not found"})

    def do_POST(self) -> None:  # noqa: N802
        if self.path != "/invocations":
            self._json(404, {"error": "not found"})
            return
        length = int(self.headers.get("Content-Length") or 0)
        raw = self.rfile.read(length) if length else b"{}"
        try:
            payload = json.loads(raw or b"{}")
        except ValueError:
            self._json(400, {"error": "invalid json"})
            return
        if not isinstance(payload, dict):
            payload = {"input": payload}
        session_id = str(payload.get("session_id") or f"conv_{uuid.uuid4().hex[:16]}")
        reply = build_reply(payload)
        print(
            f"[probe] {_ts()} session={session_id} resume={bool(payload.get('resume'))}",
            flush=True,
        )
        threading.Thread(target=report, args=(payload, reply, session_id), daemon=True).start()
        self._json(200, {"response": reply, "session_id": session_id})

    def log_message(self, *args: Any) -> None:  # 日志只由 print 产生
        pass


def main() -> None:
    print(f"[probe] {APP_VERSION} listening on :{PORT} langfuse={LF_ENABLED}", flush=True)
    ThreadingHTTPServer(("0.0.0.0", PORT), Handler).serve_forever()


if __name__ == "__main__":
    main()
