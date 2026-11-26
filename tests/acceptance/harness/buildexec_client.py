"""HTTP client for cmd/buildexecd (SandboxProvider + BuildExecutor).

Wire contract (harness <-> SUT, cmd/buildexecd/AGENTS.md §5):

    transport   unix domain socket (directory 0700, socket 0600)
    auth        `Authorization: Bearer <session_token>`; the token is read
                from the trusted scheduler's `{session_id: token}` sessions
                file — the SAME file `buildexecd -sessions` reads.
    resources   GET  /livez /readyz /version
                POST /v1/snapshots                    raw tar bytes -> {snapshot_id}
                POST /v1/builds                       {snapshot_id,preset,idempotency_key} -> 202 {job_id}
                GET  /v1/builds/{id}                  -> {job:{status},result?}
                POST /v1/builds/{id}/cancel           -> {job_id,status:"canceled"}
                POST /v1/sandboxes?template=<name>    raw tar bytes -> 201 {sandbox_id,session_id}
                POST /v1/sandboxes/{id}/exec          {cmd,timeout_seconds} -> exec observation
                POST /v1/sandboxes/{id}/snapshot      {} -> 201 {sandbox_id,snapshot_id}
                DELETE /v1/sandboxes/{id}             -> {sandbox_id,verified_zero_state}

Every wire exchange is captured verbatim into evidence.
"""

from __future__ import annotations

import json
import secrets
import time
from pathlib import Path
from typing import Any, Optional
from urllib.parse import urlencode

from . import mclient
from .config import Config
from .evidence import EvidenceStore
from .report import CaseFailure, EnvNotProvisioned

TERMINAL_JOB_STATES = ("succeeded", "failed", "canceled")


class BuildexecdClient:
    """One session's view of the buildexecd control plane.

    Session identity is NOT a request-body field: it is the Bearer token bound
    to a session in the trusted sessions file. Cross-session tests construct a
    second client with an explicit ``session_id``/``token`` override.
    """

    def __init__(self, cfg: Config, ev: Optional[EvidenceStore] = None, *,
                 session_id: Optional[str] = None, token: Optional[str] = None):
        self.cfg = cfg
        self.ev = ev
        self.session_id = session_id or cfg.buildexecd.session_id
        self._token_override = token

    # ---------------------------------------------------------------- tokens
    def _sessions(self) -> dict[str, str]:
        path = Path(self.cfg.buildexecd.sessions_file)
        if not path.exists():
            raise EnvNotProvisioned(
                f"buildexecd sessions file missing: {path} "
                "(provision {session_id: token} before starting buildexecd; "
                "see tests/acceptance/AGENTS.md)",
                "SHIPMATE_BUILDEXECD_SESSIONS")
        try:
            data = json.loads(path.read_text(encoding="utf-8"))
        except json.JSONDecodeError as exc:
            raise EnvNotProvisioned(
                f"buildexecd sessions file malformed: {path}: {exc}") from exc
        if not isinstance(data, dict) or not data:
            raise EnvNotProvisioned(
                f"buildexecd sessions file empty/invalid: {path}",
                "SHIPMATE_BUILDEXECD_SESSIONS")
        return {str(k): str(v) for k, v in data.items()}

    def session_ids(self) -> list[str]:
        return sorted(self._sessions().keys())

    def session_token(self) -> str:
        if self._token_override:
            return self._token_override
        try:
            token = self._sessions().get(self.session_id)
        except EnvNotProvisioned:
            # Fall back to the explicitly configured token so the client can
            # drive an externally launched daemon whose sessions file path the
            # harness cannot read (operator-provided SHIPMATE_BUILDEXECD_*).
            token = getattr(self.cfg.buildexecd, "session_token", "")
        if not token:
            raise EnvNotProvisioned(
                f"session {self.session_id!r} has no token in "
                f"{self.cfg.buildexecd.sessions_file}",
                "SHIPMATE_BUILDEXECD_SESSIONS")
        return token

    # ------------------------------------------------------------- transport
    def _call(self, method: str, path: str, payload: Optional[Any] = None, *,
              case_id: str = "", name: Optional[str] = None,
              timeout: float = 60.0, raw_body: bool = False) -> mclient.Wire:
        token = self.session_token()
        wire = mclient.http_unix(
            method, str(self.cfg.buildexecd.socket_path), path, payload,
            headers={"Authorization": "Bearer " + token},
            timeout=timeout, raw_body=raw_body)
        if self.ev and case_id:
            self.ev.capture_raw_wire(
                case_id, f"{name or path.replace('/', '-')}-{secrets.token_hex(3)}.wire.json",
                "request", str(self.cfg.buildexecd.socket_path),
                request={"method": method, "path": path,
                         "body": _redact_payload(payload, raw_body)},
                status=wire.status or wire.error,
                meta={"response": wire.body[:30_000], "transport_error": wire.error})
        return wire

    # ------------------------------------------------------------ lifecycle
    def livez(self, *, case_id: str = "") -> mclient.Wire:
        return self._call("GET", "/livez", None, case_id=case_id, name="livez",
                          timeout=10)

    def readyz(self, *, case_id: str = "") -> mclient.Wire:
        return self._call("GET", "/readyz", None, case_id=case_id, name="readyz",
                          timeout=10)

    def version(self, *, case_id: str = "") -> mclient.Wire:
        return self._call("GET", "/version", None, case_id=case_id, name="version",
                          timeout=10)

    def health(self) -> mclient.Wire:
        return self.livez()

    # ------------------------------------------------------------- sandboxes
    def create_sandbox(self, workspace_archive_path: str, *, case_id: str,
                       template: Optional[str] = None) -> str:
        wire = self.create_sandbox_wire(workspace_archive_path, case_id=case_id,
                                        template=template)
        sid = wire.json.get("sandbox_id") if isinstance(wire.json, dict) else None
        if wire.status != 201 or not sid:
            raise CaseFailure("sandbox.create", "201 with sandbox_id", f"{wire.status} {wire.err_code() or wire.error}")
        return str(sid)

    def create_sandbox_wire(self, workspace_archive_path: str, *, case_id: str,
                            template: Optional[str] = None) -> mclient.Wire:
        raw = Path(workspace_archive_path).read_bytes()
        query = urlencode({"template": template or self.cfg.buildexecd.template_name})
        return self._call("POST", f"/v1/sandboxes?{query}", raw,
                          case_id=case_id, name="create-sandbox", raw_body=True,
                          timeout=120)

    def exec(self, sandbox_id: str, cmd: list[str], *, case_id: str,
             timeout_seconds: Optional[int] = None,
             timeout: float = 60.0) -> mclient.Wire:
        payload: dict[str, Any] = {"cmd": list(cmd)}
        if timeout_seconds is not None:
            payload["timeout_seconds"] = int(timeout_seconds)
        return self._call("POST", f"/v1/sandboxes/{sandbox_id}/exec", payload,
                          case_id=case_id, name="exec", timeout=timeout)

    def export_snapshot(self, sandbox_id: str, *, case_id: str) -> str:
        wire = self._call("POST", f"/v1/sandboxes/{sandbox_id}/snapshot", {},
                          case_id=case_id, name="export-snapshot", timeout=120)
        snap = wire.json.get("snapshot_id") if isinstance(wire.json, dict) else None
        if wire.status != 201 or not snap:
            raise CaseFailure("sandbox.snapshot", "201 with snapshot_id", f"{wire.status} {wire.err_code() or wire.error}")
        return str(snap)

    def destroy_sandbox(self, sandbox_id: str, *, case_id: str) -> mclient.Wire:
        return self._call("DELETE", f"/v1/sandboxes/{sandbox_id}", {},
                          case_id=case_id, name="destroy-sandbox", timeout=60)

    # ---------------------------------------------------------------- builds
    def submit_build(self, snapshot_id: str, *, case_id: str,
                     preset: Optional[str] = None,
                     idempotency_key: Optional[str] = None,
                     params: Optional[dict] = None) -> str:
        wire = self.submit_build_wire(snapshot_id, case_id=case_id, preset=preset,
                                      idempotency_key=idempotency_key,
                                      params=params)
        job_id = wire.json.get("job_id") if isinstance(wire.json, dict) else None
        if wire.status != 202 or not job_id:
            raise CaseFailure("build.submit", "202 with job_id", f"{wire.status} {wire.err_code() or wire.error}")
        return str(job_id)

    def submit_build_wire(self, snapshot_id: str, *, case_id: str,
                          preset: Optional[str] = None,
                          idempotency_key: Optional[str] = None,
                          params: Optional[dict] = None) -> mclient.Wire:
        body: dict[str, Any] = {
            "snapshot_id": snapshot_id,
            "preset": preset or self.cfg.buildexecd.preset,
            "idempotency_key": idempotency_key or secrets.token_hex(8),
        }
        if params:
            body.update(params)
        return self._call("POST", "/v1/builds", body, case_id=case_id,
                          name="submit-build", timeout=120)

    def job_status(self, job_id: str, *, case_id: str) -> mclient.Wire:
        return self._call("GET", f"/v1/builds/{job_id}", None, case_id=case_id,
                          name="job-status", timeout=60)

    def job_state(self, job_id: str, *, case_id: str) -> Optional[str]:
        wire = self.job_status(job_id, case_id=case_id)
        return _job_state(wire)

    def wait_job(self, job_id: str, *, case_id: str,
                 timeout: float = 1800.0) -> mclient.Wire:
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            wire = self.job_status(job_id, case_id=case_id)
            state = _job_state(wire)
            if wire.status != 200 or state not in (*TERMINAL_JOB_STATES, "queued", "running"):
                raise CaseFailure("build.status", "200 with job.status", f"{wire.status} {state or wire.error}")
            if state in TERMINAL_JOB_STATES:
                if not isinstance(wire.json.get("result"), dict):
                    raise CaseFailure("build.result", "terminal job with result", "result missing or invalid")
                return wire
            time.sleep(2)
        raise CaseFailure("build.wait", f"terminal job within {timeout}s", f"job {job_id} did not finish")

    def job_result(self, job_id: str, *, case_id: str) -> mclient.Wire:
        """Return the `result` node of a terminal job as a Wire (json=result)."""
        wire = self.job_status(job_id, case_id=case_id)
        result = (wire.json or {}).get("result") if isinstance(wire.json, dict) else None
        body = json.dumps(result, ensure_ascii=False) if result is not None else wire.body
        return mclient.Wire(ok=wire.ok, status=wire.status, body=body,
                            json=result, error=wire.error,
                            elapsed_ms=wire.elapsed_ms, request=wire.request)

    def cancel_job(self, job_id: str, *, case_id: str) -> mclient.Wire:
        return self._call("POST", f"/v1/builds/{job_id}/cancel", {},
                          case_id=case_id, name="cancel-job", timeout=60)


def _job_state(wire: mclient.Wire) -> Optional[str]:
    if not isinstance(wire.json, dict):
        return None
    job = wire.json.get("job")
    if isinstance(job, dict):
        return job.get("status") if isinstance(job.get("status"), str) else None
    return None


def _redact_payload(payload: Any, raw_body: bool) -> Any:
    if payload is None:
        return None
    if raw_body:
        return {"_bytes": len(payload) if isinstance(payload, (bytes, bytearray)) else 0}
    return payload
