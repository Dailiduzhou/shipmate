"""Shared DEP/DATA/OPS helpers driving cmd/deployer through its real CLI.

The deployer CLI (`cmd/deployer/main.go`) takes no manifest path: `apply` polls
the latest authorized Release asset from the ops repo. Failures surface as a
process exit code plus `err_code` in stderr/events; the mapping below mirrors
`internal/releaseauth.ExitCodeOf` and is asserted by exit code first, then by
the documented err_code string when present.
"""

from __future__ import annotations

import json
import time
from typing import Optional

from . import docker_cli as dc
from .report import CaseFailure, EnvNotProvisioned

# err_code -> deployer process exit code (internal/releaseauth.ExitCodeOf).
ERR_EXIT_CODES = {
    "ERR_MANIFEST_UNAUTHORIZED": 3,
    "ERR_DEPENDENCY_DB_DOWN": 4,
    "INITIAL_DEPLOY_FAILED": 5,
    "ManualRequired": 6,
    "ERR_CANDIDATE_ROLLED_BACK": 7,
    "ERR_CANDIDATE_REJECTED": 8,
    "ERR_PREFLIGHT_FAILED": 9,
    "ERR_BACKUP_GATE_FAILED": 10,
    "ERR_MIGRATION_BUNDLE_MISMATCH": 11,
    "ERR_MIGRATION_LOCK_BUSY": 11,
    "ERR_MIGRATION_DRIFT_OR_TAMPER": 11,
    "ERR_MIGRATION_SQL_FAILED": 11,
    "ERR_MIGRATION_FAILED": 11,
    "ERR_MANIFEST_FETCH_FAILED": 12,
    "ERR_HOST_LOCK_BUSY": 13,
}


def ensure_stage_host(ctx) -> None:
    """Stand up the acceptance host fixtures the DEP/DATA/OPS cases need."""
    ctx.stage.ensure_pg()
    ctx.stage.ensure_registry()
    ctx.stage.ensure_app_images()
    ctx.stage.stage_host_files()


def status_report(ctx) -> dict:
    """Parse the `deployer status` JSON snapshot from stdout."""
    proc = ctx.scenario.status(ctx.res.case_id)
    if proc.timed_out or proc.exit_code != 0:
        raise CaseFailure("deployer.status", "exit 0 JSON snapshot",
                          f"exit={proc.exit_code} timeout={proc.timed_out}",
                          proc.combined()[:400])
    raw = proc.stdout or ""
    if not raw.strip():
        raise EnvNotProvisioned("deployer status returned no JSON payload",
                                "STUDENT_DEPLOYER_STATE_DIR")
    try:
        return json.loads(raw.strip())
    except json.JSONDecodeError as exc:
        raise CaseFailure("deployer.status", "valid JSON", raw[:200],
                          f"decode error: {exc}")


def slot_containers() -> dict[int, str]:
    """Fixed slot ports (blue 18080 / green 18081) -> container name or ''."""
    return {port: (dc.container_for_port(port) or "") for port in (18080, 18081)}


def non_active_ports(report: dict) -> list[int]:
    active = (report.get("active") or {}).get("slot")
    ports = [18080, 18081]
    if active == "blue":
        ports.remove(18080)
    elif active == "green":
        ports.remove(18081)
    return ports


def wait_for(fn, timeout: float, interval: float = 0.5,
             label: str = "condition") -> Optional[object]:
    """Poll a predicate; return its first truthy value or None on timeout."""
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        value = fn()
        if value:
            return value
        time.sleep(interval)
    return None
