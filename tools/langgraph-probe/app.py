"""LangGraph 运行时探针：验证平台侧 checkpoint（断点恢复）与内容上报。

一个节点的小图：输入文本 -> 原样回显，把会话状态交给 checkpointer。
thread_id 用请求里的 session_id，同一 session 连续调用会累积 checkpoint。
checkpointer 存储优先级：KSADK_LANGGRAPH_CHECKPOINT_DSN（PostgreSQL）> SQLite（本地文件）。
"""

from __future__ import annotations

import json
import os
import threading
import uuid
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from typing import Any, TypedDict

from langgraph.graph import END, START, StateGraph

PORT = int(os.environ.get("PORT") or 8080)
DSN = os.environ.get("KSADK_LANGGRAPH_CHECKPOINT_DSN") or ""


class State(TypedDict, total=False):
    turns: list[str]
    last: str


def respond(state: State) -> State:
    turns = list(state.get("turns") or [])
    turns.append(state.get("last", ""))
    return {"turns": turns, "last": state.get("last", "")}


def build_graph(checkpointer):
    g = StateGraph(State)
    g.add_node("respond", respond)
    g.add_edge(START, "respond")
    g.add_edge("respond", END)
    return g.compile(checkpointer=checkpointer)


def make_checkpointer():
    """有 DSN 走 PostgreSQL，否则落到容器内 SQLite。

    from_conn_string 返回上下文管理器，必须显式进入并保持引用，否则连接会被回收。
    """
    if DSN:
        from langgraph.checkpoint.postgres import PostgresSaver
        saver = PostgresSaver.from_conn_string(DSN).__enter__()
        saver.setup()
        return saver
    import sqlite3
    from langgraph.checkpoint.sqlite import SqliteSaver
    conn = sqlite3.connect("/tmp/checkpoint.sqlite", check_same_thread=False)
    return SqliteSaver(conn)


GRAPH = build_graph(make_checkpointer())
_GRAPH_LOCK = threading.Lock()


def run_turn(session_id: str, text: str) -> dict[str, Any]:
    cfg = {"configurable": {"thread_id": session_id}}
    with _GRAPH_LOCK:
        out = GRAPH.invoke({"last": text}, cfg)
        state = GRAPH.get_state(cfg)
    return {
        "probe": os.environ.get("PROBE_VERSION", "lg-v1"),
        "turns": out.get("turns", []),
        "checkpoint_id": str(getattr(state, "config", {}).get("configurable", {}).get("checkpoint_id")),
        "checkpoint_store": "postgres" if DSN else "sqlite",
    }


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def _json(self, code: int, body: dict[str, Any]) -> None:
        raw = json.dumps(body, ensure_ascii=False).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def do_GET(self) -> None:  # noqa: N802
        if self.path == "/healthz":
            self._json(200, {"status": "ok", "checkpoint_store": "postgres" if DSN else "sqlite"})
            return
        if self.path.startswith("/checkpoint"):
            # 导出某个 session 的 checkpoint 原文，用于核对 state 里究竟存了什么。
            from urllib.parse import parse_qs, urlparse
            sid = (parse_qs(urlparse(self.path).query).get("session_id") or [""])[0]
            if not sid:
                self._json(400, {"error": "session_id required"})
                return
            cfg = {"configurable": {"thread_id": sid}}
            try:
                with _GRAPH_LOCK:
                    snap = GRAPH.get_state(cfg)
                self._json(200, {
                    "session_id": sid,
                    "checkpoint_id": str(snap.config.get("configurable", {}).get("checkpoint_id")),
                    "checkpoint_store": "postgres" if DSN else "sqlite",
                    "channel_values": snap.values,
                    "next": list(snap.next),
                })
            except Exception as exc:
                self._json(500, {"error": f"{type(exc).__name__}: {exc}"})
            return
        self._json(404, {"error": "not found"})

    def do_POST(self) -> None:  # noqa: N802
        if self.path != "/invocations":
            self._json(404, {"error": "not found"})
            return
        n = int(self.headers.get("Content-Length") or 0)
        try:
            payload = json.loads(self.rfile.read(n) or b"{}")
        except ValueError:
            self._json(400, {"error": "invalid json"})
            return
        session_id = str(payload.get("session_id") or f"conv_{uuid.uuid4().hex[:12]}")
        text = str(payload.get("input") or payload.get("prompt") or "")
        try:
            result = run_turn(session_id, text)
        except Exception as exc:  # 把失败如实回给调用方，便于判据
            self._json(500, {"error": f"{type(exc).__name__}: {exc}", "session_id": session_id})
            return
        print(f"[lg] session={session_id} turns={len(result['turns'])} store={result['checkpoint_store']}", flush=True)
        self._json(200, {"response": json.dumps(result, ensure_ascii=False), "session_id": session_id})

    def log_message(self, *args: Any) -> None:
        pass


if __name__ == "__main__":
    print(f"[lg] listening :{PORT} store={'postgres' if DSN else 'sqlite'}", flush=True)
    ThreadingHTTPServer(("0.0.0.0", PORT), Handler).serve_forever()
