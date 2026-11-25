"""HTTP client for cmd/buildexecd (SandboxProvider + BuildExecutor).

URL contract (harness↔SUT, README §3): the daemon serves JSON over the
control address with these resources:

    POST /sandboxes                    {"workspace_archive_path": ...}
                                       -> {"sandbox_id": ...}
    POST /sandboxes/{id}/exec          {"cmd": [..]}       -> exec result
    POST /sandboxes/{id}/snapshots     {}                  -> {"snapshot_id"}
    POST /jobs                         BuildSpec           -> {"job_id"}
    GET  /jobs/{id}                                          -> JobState
    GET  /health)

Every wire exchange is captured into evidence verbatim.
"""

from __future__ import annotations

import json
import time
from dataclasses import dataclass, field
from typing import Any, Optional

from . import mclient
from .config import Config
from .evidence import EvidenceStore
from .report import EnvNotProvisioned


class BuildexecdClient:
    def __init__(self, cfg: Config, ev: Optional[EvidenceStore] = None):
        self.cfg = cfg
        self.ev = ev

    def _call(self, method: str, path: str, payload: Optional[dict], *,
              case_id: str = "", name: Optional[str] = None,
              timeout: float = 60.0) -> mclient.Wire:
        url = f"http://{self.cfg.buildexecd.addr}{path}"
        wire = (mclient.http_post(url, payload, timeout=timeout) if method == "POST"
                else mclient.http_get(url, timeout=timeout))
        if self.ev and case_id:
            self.ev.capture_raw_wire(
                case_id, f"{name or path.replace('/', '-')}-{time.strftime('%H%M%S')}.wire.json",
                "request", url,
                request={"method": method, "path": path, "body": payload},
                status=wire.status or wire.error,
                meta={"response": wire.body[:30_000]})
        return wire

    def health(self) -> mclient.Wire:
        return self._call("GET", "/health", None, name="health")

    def create_sandbox(self, workspace_archive_path: str, *, case_id: str) -> str:
        wire = self._call("POST", "/sandboxes",
                          {"workspace_archive_path": workspace_archive_path},
                          case_id=case_id, name="create-sandbox")
        sid = wire.json.get("sandbox_id") if isinstance(wire.json, dict) else None
        if not wire.ok or not sid:
            raise EnvNotProvisioned(
                f"buildexecd sandbox creation refused: {wire.status} {wire.body[:200]}")
        return str(sid)

    def exec(self, sandbox_id: str, cmd: list[str], *, case_id: str,
             timeout: float = 60.0) -> mclient.Wire:
        return self._call("POST", f"/sandboxes/{sandbox_id}/exec",
                          {"cmd": cmd}, case_id=case_id, name="exec",
                          timeout=timeout)

    def export_snapshot(self, sandbox_id: str, *, case_id: str) -> str:
        wire = self._call("POST", f"/sandboxes/{sandbox_id}/snapshots", {},
                          case_id=case_id, name="export-snapshot")
        snap = wire.json.get("snapshot_id") if isinstance(wire.json, dict) else None
        if not wire.ok or not snap:
            raise EnvNotProvisioned(
                f"snapshot export refused: {wire.status} {wire.body[:200]}")
        return str(snap)

    def submit_build(self, snapshot_id: str, *, case_id: str,
                     preset: str = "default",
                     params: Optional[dict] = None) -> str:
        wire = self._call("POST", "/jobs",
                          {"snapshot_id": snapshot_id, "preset": preset,
                           "params": params or {}},
                          case_id=case_id, name="submit-build", timeout=120)
        job_id = wire.json.get("job_id") if isinstance(wire.json, dict) else None
        if not wire.ok or not job_id:
            raise EnvNotProvisioned(
                f"build job submit refused: {wire.status} {wire.body[:200]}")
        return str(job_id)

    def wait_job(self, job_id: str, *, case_id: str,
                  timeout: float = 1800.0) -> mclient.Wire:
        deadline = time.monotonic() + timeout
        wire: Optional[mclient.Wire] = None
        while time.monotonic() < deadline:
            wire = self._call("GET", f"/jobs/{job_id}", None, case_id=case_id,
                              name="job-status")
            state = (wire.json or {}).get("state") if isinstance(wire.json, dict) else None
            if state in ("done", "failed", "blocked", "completed", "error", "rejected"):
                return wire
            time.sleep(2)
        raise EnvNotProvisioned(f"build job {job_id} did not finish in {timeout}s")

    def job_result(self, job_id: str, *, case_id: str) -> mclient.Wire:
        return self._call("GET", f"/jobs/{job_id}/result", None, case_id=case_id,
                          name="job-result")
