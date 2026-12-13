"""Stateless Streamable HTTP client for the trusted repo.read tool."""

from __future__ import annotations

import http.client
import itertools
import json
import re
import ssl
from pathlib import Path
from urllib.parse import urlsplit

_VERSION = "2025-06-18"
_MAX_REPLY = 16 * 1024 * 1024  # Includes escaped text and structured MCP content.


class BrokerReadError(RuntimeError):
    """Broker 以非 2xx 拒绝；``code`` 是稳定错误码，``data`` 是错误体里的 ``error.data``。"""

    def __init__(self, status: int, code: str = "", data: dict | None = None):
        super().__init__(f"Broker request rejected (HTTP {status} {code})".rstrip())
        self.status = status
        self.code = code
        self.data = data


def _rejection(status: int, raw: bytes) -> BrokerReadError:
    try:
        payload = json.loads(raw)
    except ValueError:
        payload = None
    error = payload.get("error") if isinstance(payload, dict) else None
    data = error.get("data") if isinstance(error, dict) else None
    code = (data.get("code") if isinstance(data, dict) else None) or (
        payload.get("code") if isinstance(payload, dict) else None)
    if not isinstance(code, str):
        code = ""
    return BrokerReadError(status, code, data if isinstance(data, dict) else None)


class BrokerMCPAdapter:
    """Bind credentials at construction; the tool call only supplies paths."""

    def __init__(self, origin: str, ca_file: Path, cert_file: Path, key_file: Path, token: str):
        url = urlsplit(origin)
        if (url.scheme != "https" or not url.hostname or url.username is not None
                or url.path not in ("", "/") or url.query or url.fragment):
            raise ValueError("Broker requires a fixed HTTPS origin")
        if not re.fullmatch(r"[A-Za-z0-9_-]{43}", token):
            raise ValueError("invalid Broker session token format")
        self._host, self._port = url.hostname, url.port if url.port is not None else 443
        self._tls = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
        self._tls.load_verify_locations(cafile=str(ca_file))
        self._tls.minimum_version = ssl.TLSVersion.TLSv1_3
        self._tls.load_cert_chain(str(cert_file), str(key_file))
        self._token = token
        self._ids = itertools.count(1)
        self._initialized = False

    def _post(self, method: str, params: dict, *, notification: bool = False, timeout_s: float = 12) -> dict | None:
        request_id = None if notification else next(self._ids)
        body = {"jsonrpc": "2.0", "method": method, "params": params}
        headers = {
            "Content-Type": "application/json",
            "Accept": "application/json, text/event-stream",
            "Authorization": "Bearer " + self._token,
        }
        if request_id is not None:
            body["id"] = request_id
        if method != "initialize":
            headers["MCP-Protocol-Version"] = _VERSION
        conn = http.client.HTTPSConnection(self._host, self._port, context=self._tls, timeout=timeout_s)
        try:
            conn.request("POST", "/mcp", json.dumps(body), headers)
            reply = conn.getresponse()
            expected = 202 if notification else 200
            if reply.status != expected:
                raise _rejection(reply.status, reply.read(_MAX_REPLY + 1))
            if notification:
                return None
            raw = reply.read(_MAX_REPLY + 1)
            if len(raw) > _MAX_REPLY:
                raise ValueError("MCP reply too large")
            response = json.loads(raw)
            if response.get("jsonrpc") != "2.0" or response.get("id") != request_id or "error" in response:
                raise ValueError("invalid or failed MCP response")
            return response["result"]
        finally:
            conn.close()

    def _initialize(self) -> None:
        if self._initialized:
            return
        result = self._post("initialize", {
            "protocolVersion": _VERSION,
            "capabilities": {},
            "clientInfo": {"name": "shipmate-agent", "version": "0.1.0"},
        })
        if result["protocolVersion"] != _VERSION or "tools" not in result["capabilities"]:
            raise ValueError("Broker does not support the required MCP tools protocol")
        self._post("notifications/initialized", {}, notification=True)
        self._initialized = True

    def list_tools(self) -> list[dict]:
        self._initialize()
        return self._post("tools/list", {})["tools"]

    def call(self, name: str, arguments: dict, *, timeout_s: float = 12) -> dict:
        """调用一个在册工具并返回其 ``structuredContent``。"""
        self._initialize()
        result = self._post("tools/call", {"name": name, "arguments": arguments}, timeout_s=timeout_s)
        content = result.get("structuredContent")
        if not isinstance(content, dict):
            raise ValueError("Broker tool returned no structuredContent")
        return content

    def repo_read(self, paths: list[str]) -> list[dict[str, str]]:
        self._initialize()
        result = self._post("tools/call", {"name": "repo.read", "arguments": {"paths": paths}})
        return result["structuredContent"]["files"]
