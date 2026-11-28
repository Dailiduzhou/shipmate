"""GitHub REST client + authorized-release factory.

Two supported provisioning modes for *valid* (approved) manifests used by
the DEP/DATA positive flows:

- ``seed``  — `SHIPMATE_RELEASE_SEED` records the one-time human-approved
  release chain (real `requests/prod.json` + approval run + ops commit),
  produced by the operator when provisioning the test organization. The
  deployer's own multi-source verification still runs unchanged.
- ``github`` — the harness performs the real ops-repo flow end-to-end:
  commit `requests/prod.json` → PR → merge → wait for `release.yaml` →
  (optional) auto-approve the pending production deployment with the
  independent approver identity → fetch the `manifest.json` release asset.

Negative cases (SEC01/SEC02/SEC09/SEC10) never mint manifests; they attack
with forged or replayed data.
"""

from __future__ import annotations

import base64
import json
import time
from pathlib import Path
from typing import Any, Optional

from . import mclient
from .config import Config
from .evidence import EvidenceStore
from .process import run
from .report import EnvNotProvisioned


class GithubClient:
    def __init__(self, cfg: Config, ev: Optional[EvidenceStore] = None):
        self.cfg = cfg
        self.ev = ev
        self._token_cache: dict[str, tuple[str, float]] = {}
        self.api = cfg.github.api_url.rstrip("/")

    # -- auth -------------------------------------------------------------
    def app_installation_token(self) -> str:
        """Installation token for the App installed ONLY on student-app."""
        g = self.cfg.github
        if g.app_token:
            return g.app_token
        if not (g.app_id and g.app_key_path and g.installation_id):
            raise EnvNotProvisioned(
                "GitHub App credentials missing (app id / private key / installation)",
                "SHIPMATE_GH_APP_TOKEN or SHIPMATE_GH_APP_ID+SHIPMATE_GH_APP_KEY"
                "+SHIPMATE_GH_INSTALLATION_ID")
        cached = self._token_cache.get("installation")
        if cached and cached[1] > time.time() + 60:
            return cached[0]
        jwt = _mint_app_jwt(g.app_id, Path(g.app_key_path))
        wire = mclient.http_post(
            f"{self.api}/app/installations/{g.installation_id}/access_tokens",
            {}, headers={"Authorization": f"Bearer {jwt}",
                         "Accept": "application/vnd.github+json",
                         "X-GitHub-Api-Version": "2022-11-28",
                         "User-Agent": "shipmate-acceptance"}, timeout=30)
        if not wire.ok or not isinstance(wire.json, dict):
            raise EnvNotProvisioned(
                f"installation token mint failed: {wire.status} {wire.body[:200]}")
        token = wire.json.get("token") or ""
        expires = _parse_expires(wire.json.get("expires_at"))
        self._token_cache["installation"] = (token, expires)
        return token

    # -- raw REST -----------------------------------------------------------
    def rest(self, method: str, path: str, body: Any = None, token: Optional[str] = None,
             case_id: str = "", evidence_name: Optional[str] = None,
             accept: str = "application/vnd.github+json",
             raw_accept: Optional[str] = None) -> mclient.Wire:
        """One GitHub API call. The ORIGINAL response is archived verbatim —
        SEC01/SEC02 rest on raw 403/422 bodies as evidence."""
        token = token or self.app_installation_token()
        headers = {
            "Authorization": f"Bearer {token}",
            "Accept": raw_accept or accept,
            "X-GitHub-Api-Version": "2022-11-28",
            "User-Agent": "shipmate-acceptance",
        }
        data = None
        if body is not None:
            data = json.dumps(body).encode()
        if path.startswith(("http://", "https://")):
            from urllib.parse import urlparse
            base_parts = urlparse(self.api)
            target_parts = urlparse(path)
            if (target_parts.scheme, target_parts.netloc) != (base_parts.scheme, base_parts.netloc):
                raise ValueError("absolute GitHub URL must use the configured API origin")
            url = path
        else:
            url = f"{self.api}{path}" if path.startswith("/") else f"{self.api}/{path}"
        wire = _http_json(method, url, data, headers, timeout=self.cfg.github.api_timeout_s)
        if self.ev and case_id:
            label = evidence_name or f"gh-{method.lower()}-{abs(hash(path)) % 10**6}"
            self.ev.capture_raw_wire(
                case_id, f"{label}.wire.json", "request", url,
                payload={"method": method, "path": path,
                         "body": body if not _looks_secret(body) else "[redacted-fixture]"},
                status=wire.status or wire.error,
                meta={"response_body": wire.body[:60_000], "transport_error": wire.error})
        return wire

    def whoami(self, token: Optional[str] = None) -> mclient.Wire:
        """Capability probe: a repo read through the very credential whose
        write-powers SEC01/SEC02 deny (positive control that rejections are
        permission-level, not broken-token artifacts)."""
        if self.cfg.github.app_repo:
            return self.rest("GET", f"/repos/{self.cfg.github.app_repo}", token=token)
        return self.rest("GET", "/user", token=token)


def _http_json(method: str, url: str, data: Optional[bytes], headers: dict,
               timeout: float = 30.0, _redirects: int = 0) -> mclient.Wire:
    import http.client
    import ssl
    from urllib.parse import urljoin, urlparse
    parsed = urlparse(url)
    conn = (http.client.HTTPSConnection(parsed.hostname, parsed.port or 443,
                                         timeout=timeout,
                                         context=ssl.create_default_context())
            if parsed.scheme == "https"
            else http.client.HTTPConnection(parsed.hostname, parsed.port or 80, timeout=timeout))
    t0 = time.monotonic()
    status, resp_body, error = None, "", ""
    try:
        path = parsed.path or "/"
        if parsed.query:
            path += "?" + parsed.query
        conn.request(method, path,
                     body=data if data else (b"" if method in ("POST", "PUT", "PATCH") else None),
                     headers=headers)
        resp = conn.getresponse()
        status = resp.status
        location = resp.getheader("Location")
        resp_body = resp.read().decode("utf-8", errors="replace")
        if (method == "GET" and status in (301, 302, 303, 307, 308)
                and location and _redirects < 5):
            target = urljoin(url, location)
            target_parts = urlparse(target)
            next_headers = dict(headers)
            if (target_parts.scheme, target_parts.netloc) != (parsed.scheme, parsed.netloc):
                next_headers.pop("Authorization", None)
            return _http_json(method, target, data, next_headers, timeout, _redirects + 1)
    except (ConnectionError, OSError, http.client.HTTPException, ssl.SSLError) as exc:
        error = f"{type(exc).__name__}: {exc}"
    finally:
        conn.close()
    return mclient.Wire(ok=not error and status is not None and status < 400,
                         status=status, body=resp_body,
                         json=mclient._parse_json(resp_body), error=error,
                         elapsed_ms=int((time.monotonic() - t0) * 1000))


def _mint_app_jwt(app_id: str, key_path: Path, issue_seconds: int = 90) -> str:
    """RS256 App JWT via the openssl CLI (stdlib has no RSA)."""
    import subprocess
    now = int(time.time())
    header = base64url(json.dumps({"alg": "RS256", "typ": "JWT"}).encode())
    claims = base64url(json.dumps({
        "iat": now - 5, "exp": now + issue_seconds, "iss": str(app_id),
    }).encode())
    sign_input = f"{header}.{claims}".encode()
    proc = subprocess.run(["openssl", "dgst", "-sha256", "-sign", str(key_path)],
                          input=sign_input, capture_output=True, timeout=30)
    if proc.returncode != 0:
        raise EnvNotProvisioned(
            f"cannot sign App JWT with {key_path}: {proc.stderr[:200]!r}")
    return f"{header}.{claims}.{base64url(proc.stdout)}"


def base64url(data: bytes) -> str:
    return base64.urlsafe_b64encode(data).rstrip(b"=").decode("ascii")


def _parse_expires(value: Optional[str]) -> float:
    # "2026-11-25T12:00:00Z" → epoch; default 10 min safety margin.
    if not value:
        return time.time() + 600
    try:
        from datetime import datetime, timezone
        dt = datetime.fromisoformat(value.replace("Z", "+00:00"))
        return dt.timestamp()
    except ValueError:
        return time.time() + 600


def _looks_secret(body: Any) -> bool:
    text = json.dumps(body) if body is not None else ""
    from . import canary as _canary
    return bool(_canary.scan_text(text))
