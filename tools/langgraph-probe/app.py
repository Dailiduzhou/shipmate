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
    PostgreSQL 建连失败时**不**让进程崩掉：记录原因并回退 SQLite，便于在平台日志里
    直接看到「库连不上」而不是看到一个反复重启的容器。
    """
    if DSN:
        try:
            # 用显式连接而不是 from_conn_string 的上下文管理器：后者在生成器退出时
            # 会关掉连接，表现为 setup() 阶段 "the connection is closed"。
            import psycopg
            from langgraph.checkpoint.postgres import PostgresSaver
            conn = psycopg.connect(DSN, autocommit=True, prepare_threshold=0, connect_timeout=5)
            saver = PostgresSaver(conn)
            saver.setup()
            print("[lg] checkpoint backend=postgres connected", flush=True)
            return saver
        except Exception as exc:  # 记录后回退，保证服务可用且原因可见
            host = DSN.split("@")[-1].split("/")[0] if "@" in DSN else "?"
            print(f"[lg] checkpoint backend=postgres FAILED target={host}: {type(exc).__name__}: {exc}", flush=True)
    import sqlite3
    from langgraph.checkpoint.sqlite import SqliteSaver
    conn = sqlite3.connect("/tmp/checkpoint.sqlite", check_same_thread=False)
    return SqliteSaver(conn)


_GRAPH_LOCK = threading.Lock()
GRAPH = None
_READY = threading.Event()


def init_backend() -> None:
    """后台初始化 checkpointer：先让 HTTP 端口起来，避免被平台健康检查判死。"""
    global GRAPH
    try:
        GRAPH = build_graph(make_checkpointer())
    finally:
        _READY.set()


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
        if self.path.startswith("/env"):
            # 只回显会话/checkpoint 相关变量，密码打码；用于核对平台注入的实际目标。
            out = {}
            for k, v in os.environ.items():
                if "SESSION" not in k and "CHECKPOINT" not in k:
                    continue
                if k.endswith("_DSN") and v:
                    import re
                    out[k] = re.sub(r"(://[^:]+:)[^@]*@", r"\1<pw>@", v)
                else:
                    out[k] = v
            self._json(200, out)
            return
        if self.path.startswith("/egress"):
            # 按需出网探测：把「平台 pod 能不能连到某个地址」变成可查询结果。
            from urllib.parse import parse_qs, urlparse
            qs = parse_qs(urlparse(self.path).query)
            targets = (qs.get("targets") or [""])[0]
            items = [t for t in targets.split(",") if t.strip()]
            http_url = (qs.get("http") or [""])[0]
            payload = {"results": probe_targets(items) if items else []}
            if http_url:
                import urllib.request
                try:
                    with urllib.request.urlopen(http_url, timeout=8) as r:
                        payload["http"] = {"url": http_url, "status": r.status,
                                           "body": r.read(200).decode("utf-8", "replace")}
                except Exception as exc:
                    payload["http"] = {"url": http_url, "error": f"{type(exc).__name__}: {exc}"}
            self._json(200, payload)
            return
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
        if not _READY.is_set() or GRAPH is None:
            self._json(503, {"error": "backend initializing"})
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


def probe_targets(targets: list[str]) -> list[dict]:
    import socket
    out = []
    for t in targets:
        host, _, port = t.strip().partition(":")
        rec = {"target": t.strip()}
        try:
            with socket.create_connection((host, int(port or "80")), timeout=5):
                rec["result"] = "reachable"
        except Exception as exc:
            rec["result"] = f"{type(exc).__name__}: {exc}"
        out.append(rec)
    return out


def egress_probe() -> None:
    """启动时做一次出网探测：直接 TCP 连目标，记录成功/超时与对端。
    用于判断平台 pod 是否能访问外部地址（不是凭据问题）。"""
    targets = [t for t in (os.environ.get("PROBE_EGRESS_TARGETS") or "").split(",") if t.strip()]
    if not targets:
        return
    import socket
    for t in targets:
        host, _, port = t.strip().partition(":")
        try:
            with socket.create_connection((host, int(port or "80")), timeout=6):
                print(f"[egress] {t} reachable", flush=True)
        except Exception as exc:
            print(f"[egress] {t} failed: {type(exc).__name__}: {exc}", flush=True)


if __name__ == "__main__":
    threading.Thread(target=init_backend, daemon=True).start()
    threading.Thread(target=egress_probe, daemon=True).start()
    print(f"[lg] listening :{PORT} store={'postgres' if DSN else 'sqlite'}", flush=True)
    ThreadingHTTPServer(("0.0.0.0", PORT), Handler).serve_forever()
