"""Trusted repo.read client for the local F02 check (not the MCP transport)."""

from __future__ import annotations

import http.client
import json
import re
import ssl
from pathlib import Path
from urllib.parse import urlsplit

_MAX_REPLY = 8 * 1024 * 1024  # Includes JSON escaping of a bounded source reply.


class BrokerReadError(RuntimeError):
    def __init__(self, status: int):
        super().__init__(f"repo.read rejected (HTTP {status})")
        self.status = status


class BrokerRepoRead:
    """Bind credentials and origin at construction; the tool supplies only paths."""

    def __init__(self, origin: str, ca_file: Path, cert_file: Path, key_file: Path, token: str):
        url = urlsplit(origin)
        if (url.scheme != "https" or not url.hostname or url.username is not None
                or url.path not in ("", "/") or url.query or url.fragment):
            raise ValueError("repo.read requires a fixed HTTPS origin")
        if not re.fullmatch(r"[A-Za-z0-9_-]{43}", token):
            raise ValueError("invalid repo.read session token format")
        self._host, self._port = url.hostname, url.port or 443
        self._tls = ssl.create_default_context(cafile=str(ca_file))
        self._tls.minimum_version = ssl.TLSVersion.TLSv1_3
        self._tls.load_cert_chain(str(cert_file), str(key_file))
        self._token = token

    def repo_read(self, paths: list[str]) -> list[dict[str, str]]:
        conn = http.client.HTTPSConnection(self._host, self._port, context=self._tls, timeout=5)
        try:
            conn.request("POST", "/v1/repo.read", json.dumps({"paths": paths}), {
                "Content-Type": "application/json",
                "Authorization": "Bearer " + self._token,
            })
            reply = conn.getresponse()
            if reply.status != 200:
                raise BrokerReadError(reply.status)
            raw = reply.read(_MAX_REPLY + 1)
            if len(raw) > _MAX_REPLY:
                raise ValueError("repo.read reply too large")
            return json.loads(raw)["files"]
        finally:
            conn.close()
