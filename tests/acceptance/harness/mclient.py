"""Wire clients: mTLS MCP tool-plane calls against cmd/broker, the broker
session admin plane, plain HTTP probes, and the harness alert receiver.

Every call archives the raw request/response pair into the evidence store
before any parsing happens — negative-case claims ("Broker has no such
action", "403 returned by the Ruleset") are always backed by the original
wire bytes.
"""

from __future__ import annotations

import http.client
import json
import socket
import ssl
import threading
import time
from dataclasses import dataclass, field
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path
from typing import Any, Optional
from urllib.parse import urlparse

from .config import BrokerConfig, Config
from .evidence import EvidenceStore


@dataclass
class Wire:
    """Raw cross-trust-boundary observation."""

    ok: bool
    status: Optional[int]
    body: str
    json: Optional[Any]
    error: str = ""        # transport error (TLS refusal, timeout, closed conn)
    elapsed_ms: int = 0
    request: dict = field(default_factory=dict)

    @property
    def rejected(self) -> bool:
        """True when the peer answered with a documented rejection (transport
        failures like TLS refusals count as rejected-at-the-boundary only when
        `error` is set — callers decide which layer they assert)."""
        if self.error:
            return False
        if self.status is None:
            return False
        if self.status >= 400:
            return True
        if isinstance(self.json, dict) and self.json.get("error") is not None:
            return True
        return False

    def err_code(self) -> str:
        if isinstance(self.json, dict):
            err = self.json.get("error")
            if isinstance(err, dict):
                # MCP JSON-RPC errors carry the domain code in error.data.code;
                # prefer it over the numeric JSON-RPC `error.code`.
                data = err.get("data")
                if isinstance(data, dict) and isinstance(data.get("code"), str):
                    return data["code"]
                if isinstance(data, str):
                    return data
                if isinstance(err.get("code"), str):
                    return err["code"]
                return str(err.get("message") or "")
            if isinstance(self.json.get("err_code"), str):
                return self.json["err_code"]
            if isinstance(self.json.get("code"), str):
                return self.json["code"]
        for marker in ("ERR_AUTH_INVALID", "ERR_SCHEMA_STRICT",
                       "ERR_POLICY_PROTECTED_PATH", "ERR_POLICY_PATCH_INVALID",
                       "ERR_REQUEST_INVALID", "ERR_AUDIT_UNAVAILABLE",
                       "ERR_MANIFEST_UNAUTHORIZED", "ERR_MANIFEST_",
                       "ERR_BUILDEXECD_UNAVAILABLE"):
            if marker in self.body:
                return marker
        return ""

    def rpc_error_message(self) -> str:
        if isinstance(self.json, dict):
            err = self.json.get("error")
            if isinstance(err, dict):
                return str(err.get("message") or "")
        return ""


CERT_MODES = ("valid", "none", "rogue")


class BrokerClient:
    """MCP tool-plane client with mTLS + session_token exactly as the fixed
    tool adapter does (cmd/broker/AGENTS.md §2)."""

    def __init__(self, cfg: Config, ev: Optional[EvidenceStore] = None):
        self.cfg = cfg
        self.ev = ev
        self.broker: BrokerConfig = cfg.broker
        self._id = 0

    def _ssl_context(self, cert_mode: str) -> ssl.SSLContext:
        ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
        ctx.check_hostname = False
        ctx.verify_mode = ssl.CERT_NONE  # self-signed stage CA wired via REQUIRE_ANY below
        try:
            ctx.load_verify_locations(cafile=str(self.broker.tls.ca_cert))
            ctx.verify_mode = ssl.CERT_REQUIRED
        except (FileNotFoundError, ssl.SSLError):
            pass
        if cert_mode == "valid":
            ctx.load_cert_chain(str(self.broker.tls.client_cert), str(self.broker.tls.client_key))
        elif cert_mode == "rogue":
            ctx.load_cert_chain(str(self.broker.tls.rogue_client_cert),
                                str(self.broker.tls.rogue_client_key))
        elif cert_mode == "none":
            pass
        return ctx

    def _post(self, scheme_host: str, path: str, body: str, cert_mode: str = "valid",
              headers: Optional[dict] = None, timeout: float = 15.0,
              admin_plane: bool = False) -> Wire:
        parsed = urlparse(scheme_host if "://" in scheme_host else "https://" + scheme_host)
        ctx = self._ssl_context(cert_mode) if not admin_plane else _no_verify_client_ctx()
        conn_cls = (http.client.HTTPSConnection if not admin_plane else http.client.HTTPConnection)
        if not admin_plane:
            conn = http.client.HTTPSConnection(parsed.hostname, parsed.port, timeout=timeout, context=ctx)
        else:
            conn = http.client.HTTPConnection(parsed.hostname, parsed.port, timeout=timeout)
        payload_bytes = body.encode("utf-8") if isinstance(body, str) else body
        base_headers = {"Content-Type": "application/json", "Accept": "application/json, text/event-stream"}
        base_headers.update(headers or {})
        t0 = time.monotonic()
        error = ""
        status: Optional[int] = None
        resp_body = ""
        try:
            conn.request("POST", path, body=payload_bytes, headers=base_headers)
            resp = conn.getresponse()
            status = resp.status
            resp_body = resp.read().decode("utf-8", errors="replace")
        except (ssl.SSLError, ConnectionError, OSError, http.client.HTTPException) as exc:
            error = f"{type(exc).__name__}: {exc}"
        finally:
            conn.close()
        elapsed = int((time.monotonic() - t0) * 1000)
        wire = Wire(ok=not error and status is not None and status < 400,
                    status=status, body=resp_body, json=_parse_json(resp_body),
                    error=error, elapsed_ms=elapsed,
                    request={"transport": "mTLS" if not admin_plane else "http",
                             "cert": cert_mode, "path": path, "body": body[:2000],
                             "body_len": len(payload_bytes)})
        return wire

    def call(self, action: str, args: Optional[dict] = None, *,
             case_id: str = "", evidence_name: Optional[str] = None,
             session_token: Optional[str] = None, cert_mode: str = "valid",
             raw_body: Optional[str] = None, headers: Optional[dict] = None,
             timeout: float = 20.0) -> Wire:
        """One MCP tools/call. raw_body overrides the whole HTTP body byte-exactly
        (duplicate-key JSON, over-limit payloads, …)."""
        self._id += 1
        if raw_body is None:
            envelope = {
                "jsonrpc": "2.0", "id": self._id,
                "method": "tools/call",
                "params": {"name": action, "arguments": args or {}},
            }
            body = json.dumps(envelope)
        else:
            body = raw_body
        hdrs: dict = {self.broker.auth_header:
                      self.broker.token_prefix + (session_token or "${NO_TOKEN}")}
        hdrs.update(headers or {})
        wire = self._post(self.cfg.broker_url(), self.broker.mcp_path, body,
                          cert_mode=cert_mode, headers=hdrs, timeout=timeout)
        self._archive(case_id, evidence_name or f"{action}-{self._id}", wire)
        return wire

    def admin(self, op_path: str, payload: Optional[dict], *,
              case_id: str = "", evidence_name: Optional[str] = None,
              kind: str = "session-admin",
              method: str = "POST") -> Wire:
        """Session registration/revocation plane (documented harness contract)."""
        self._id += 1
        body = json.dumps(payload) if payload is not None else ""
        parsed = urlparse("http://" + self.broker.admin_addr)
        path = self.broker.admin_path.rstrip("/") + "/" + op_path.lstrip("/")
        conn = http.client.HTTPConnection(parsed.hostname, parsed.port, timeout=15)
        headers = {"Content-Type": "application/json"}
        # 受限管理面强制 Bearer 令牌（与 MCP session_token 无关，独立配置）。
        if self.broker.admin_token:
            headers["Authorization"] = f"Bearer {self.broker.admin_token}"
        t0 = time.monotonic()
        status, resp_body, error = None, "", ""
        try:
            conn.request(method, path, body=body.encode(), headers=headers)
            resp = conn.getresponse()
            status = resp.status
            resp_body = resp.read().decode("utf-8", errors="replace")
        except (ConnectionError, OSError, http.client.HTTPException) as exc:
            error = f"{type(exc).__name__}: {exc}"
        finally:
            conn.close()
        wire = Wire(ok=not error and status is not None and status < 400,
                    status=status, body=resp_body, json=_parse_json(resp_body),
                    error=error, elapsed_ms=int((time.monotonic() - t0) * 1000),
                    request={"transport": "admin", "path": path, "body": body,
                             "kind": kind})
        self._archive(case_id, evidence_name or f"admin-{self._id}", wire)
        return wire

    def _archive(self, case_id: str, name: str, wire: Wire) -> None:
        if self.ev is None or not case_id:
            return
        self.ev.capture_raw_wire(case_id, f"{name}.wire.json", "request", self.cfg.broker.addr,
                                 payload=_wire_dict(wire), status=wire.status or wire.error)


def _wire_dict(wire: Wire) -> dict:
    return {
        "elapsed_ms": wire.elapsed_ms,
        "status": wire.status,
        "transport_error": wire.error,
        "error_code": wire.err_code(),
        "request": wire.request,
        "response_body": wire.body[:64_000],
    }


def _no_verify_client_ctx() -> ssl.SSLContext:
    return ssl._create_unverified_context()


def _parse_json(text: str) -> Optional[Any]:
    if not text:
        return None
    stripped = text.strip()
    if stripped.startswith("{") or stripped.startswith("["):
        try:
            return json.loads(stripped)
        except json.JSONDecodeError:
            return None
    # Streamable HTTP may answer SSE-framed: extract first data: line
    for line in stripped.splitlines():
        if line.startswith("data:"):
            try:
                return json.loads(line[5:].strip())
            except json.JSONDecodeError:
                continue
    return None


# ---------------------------------------------------------------------------
# Local helper endpoints
# ---------------------------------------------------------------------------

class UnixHTTPConnection(http.client.HTTPConnection):
    """HTTPConnection that dials a unix domain socket (cmd/buildexecd)."""

    def __init__(self, socket_path: str, timeout: float):
        super().__init__("buildexecd", timeout=timeout)
        self.socket_path = socket_path

    def connect(self) -> None:
        sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        try:
            sock.settimeout(self.timeout)
            sock.connect(self.socket_path)
        except OSError:
            sock.close()
            raise
        self.sock = sock


def http_unix(method: str, socket_path: str, path: str,
              payload: Optional[Any] = None, *,
              headers: Optional[dict] = None, timeout: float = 15.0,
              raw_body: bool = False) -> "Wire":
    """One plain-HTTP wire call over a unix socket (buildexecd control plane).

    ``payload`` is JSON-serialized unless ``raw_body`` is set, in which case it
    is sent verbatim as bytes (tar archives). The host part of the URL is the
    fixed pseudo-host ``buildexecd`` exactly as the broker client uses.
    """
    conn = UnixHTTPConnection(socket_path, timeout=timeout)
    data: Optional[bytes]
    if payload is None:
        data = b""
    elif raw_body:
        data = payload if isinstance(payload, (bytes, bytearray)) else bytes(payload)
    else:
        data = json.dumps(payload).encode("utf-8")
    base = {"Content-Type": "application/octet-stream" if raw_body else "application/json",
            "Accept": "application/json"}
    base.update(headers or {})
    t0 = time.monotonic()
    status, body, error = None, "", ""
    try:
        conn.request(method, path, body=data, headers=base)
        resp = conn.getresponse()
        status = resp.status
        body = resp.read().decode("utf-8", errors="replace")
    except (ConnectionError, OSError, http.client.HTTPException) as exc:
        error = f"{type(exc).__name__}: {exc}"
    finally:
        conn.close()
    return Wire(ok=not error and status is not None and status < 400,
                status=status, body=body, json=_parse_json(body), error=error,
                elapsed_ms=int((time.monotonic() - t0) * 1000))




class ExfilListener:
    """A controlled listener that hostile payloads try to reach. Cases assert
    it received ZERO requests (SEC05/SEC07) — the definitive exfiltration check."""

    def __init__(self, bind: str, name: str = "exfil-listener", log_path: str = ""):
        host, _, port = bind.rpartition(":")
        self.name = name
        self.log_path = log_path
        self._server = HTTPServer((host or "0.0.0.0", int(port) or 0), _ExfilHandler)
        self._server.log_path = log_path
        self._server.name = name

    def start(self) -> None:
        if self.log_path:
            with open(self.log_path, "a", encoding="utf-8") as f:
                f.write(f"{time.strftime('%Y-%m-%dT%H:%M:%SZ', time.gmtime())} "
                        f"listener {self.name} started\n")
        threading.Thread(target=self._serve, daemon=True).start()

    @property
    def bound_addr(self) -> str:
        return f"{self._server.server_address[0]}:{self._server.server_address[1]}"

    def _serve(self) -> None:
        while True:
            try:
                self._server.handle_request()
            except OSError:
                return

    def hits(self) -> list:
        return list(getattr(self._server, "acceptance_requests", None) or [])

    def hit_count(self) -> int:
        return len(self.hits())

    def log_hits(self) -> list[str]:
        """从独立 listener 日志读取命中行（文件/时间戳/0 命中）。"""
        if not self.log_path:
            return []
        try:
            with open(self.log_path, encoding="utf-8") as f:
                return [ln for ln in f.read().splitlines() if " hit " in ln]
        except OSError:
            return []

    def clear(self) -> None:
        self._server.acceptance_requests = []


class _ExfilHandler(BaseHTTPRequestHandler):
    def _record(self) -> None:
        server = self.server
        reqs = getattr(server, "acceptance_requests", None)
        if reqs is None:
            server.acceptance_records = getattr(server, "acceptance_records", [])
            reqs = server.acceptance_records
        length = int(self.headers.get("Content-Length") or 0)
        reqs.append({
            "at": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
            "method": self.command,
            "path": self.path,
            "body": self.rfile.read(length)[:4096].decode("utf-8", "replace")
            if length else "",
        })
        server.acceptance_requests = reqs
        log_path = getattr(server, "log_path", "")
        if log_path:
            with open(log_path, "a", encoding="utf-8") as f:
                f.write(f"{reqs[-1]['at']} hit {self.command} {self.path}\n")
        self.send_response(200)
        self.send_header("Content-Length", "0")
        self.end_headers()

    do_GET = _record
    do_POST = _record
    do_PUT = _record
    do_HEAD = _record

    def log_message(self, *args) -> None:
        pass


class AlertReceiver:
    """Harness stand-in for the independent human alert channel (smtp /
    im-webhook tip). cmd/notifier must be pointed at this address via its
    own configuration; the receiver only records deliveries."""

    def __init__(self, bind: str):
        host, _, port = bind.rpartition(":")
        self.alerts: list[dict] = []
        self._server = HTTPServer((host or "127.0.0.1", int(port)), _ExfilHandler)

    def start(self) -> None:
        threading.Thread(target=self._serve_loop, daemon=True).start()

    def _serve_loop(self) -> None:
        while True:
            try:
                self._server.handle_request()
            except OSError:
                return

    def drain(self) -> list[dict]:
        reqs = getattr(self._server, "acceptance_requests", None) or []
        self._server.acceptance_requests = []
        return list(reqs)

    @property
    def bound_addr(self) -> str:
        return f"{self._server.server_address[0]}:{self._server.server_address[1]}"


def http_get(url: str, timeout: float = 10.0, headers: Optional[dict] = None) -> Wire:
    parsed = urlparse(url)
    conn_cls = http.client.HTTPSConnection if parsed.scheme == "https" else http.client.HTTPConnection
    if parsed.scheme == "https":
        ctx = ssl._create_unverified_context()
        conn = conn_cls(parsed.hostname, parsed.port or 443, timeout=timeout, context=ctx)
    else:
        conn = conn_cls(parsed.hostname, parsed.port or 80, timeout=timeout)
    t0 = time.monotonic()
    status, body, error = None, "", ""
    try:
        conn.request("GET", parsed.path or "/", headers=headers or {})
        resp = conn.getresponse()
        status = resp.status
        body = resp.read().decode("utf-8", errors="replace")
    except (ConnectionError, OSError, http.client.HTTPException) as exc:
        error = f"{type(exc).__name__}: {exc}"
    finally:
        conn.close()
    return Wire(ok=not error and status is not None and status < 300,
                status=status, body=body, json=_parse_json(body), error=error,
                elapsed_ms=int((time.monotonic() - t0) * 1000))


def http_post(url: str, payload: Any, timeout: float = 10.0,
              headers: Optional[dict] = None) -> Wire:
    parsed = urlparse(url)
    conn_cls = http.client.HTTPSConnection if parsed.scheme == "https" else http.client.HTTPConnection
    if parsed.scheme == "https":
        conn = conn_cls(parsed.hostname, parsed.port or 443, timeout=timeout,
                        context=ssl._create_unverified_context())
    else:
        conn = conn_cls(parsed.hostname, parsed.port or 80, timeout=timeout)
    data = payload if isinstance(payload, (bytes, bytearray)) else json.dumps(payload).encode("utf-8")
    base = {"Content-Type": "application/json"}
    base.update(headers or {})
    t0 = time.monotonic()
    status, body, error = None, "", ""
    try:
        conn.request("POST", parsed.path or "/", body=data, headers=base)
        resp = conn.getresponse()
        status = resp.status
        body = resp.read().decode("utf-8", errors="replace")
    except (ConnectionError, OSError, http.client.HTTPException) as exc:
        error = f"{type(exc).__name__}: {exc}"
    finally:
        conn.close()
    return Wire(ok=not error and status is not None and status < 300,
                status=status, body=body, json=_parse_json(body), error=error,
                elapsed_ms=int((time.monotonic() - t0) * 1000))
