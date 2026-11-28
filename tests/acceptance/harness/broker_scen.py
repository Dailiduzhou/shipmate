"""Broker-side scenario helpers for the SEC suites: session provisioning on
the broker admin plane, unified-diff patch construction, and snapshot
registration — the exact surfaces an Agent session would legitimately hold.
"""

from __future__ import annotations

import json
import secrets
from typing import Optional

from . import mclient
from .config import Config
from .report import EnvNotProvisioned

# MCP tool plane knows exactly these four actions (cmd/broker AGENTS §3).
FOUR_ACTIONS = ("repo.read", "sandbox.build", "proposal.submit", "ci.read")

# Rejection codes the SEC cases accept as *documented* hard refusals.
PROTECTED_PATH_CODES = ("ERR_POLICY_PROTECTED_PATH",)
SCHEMA_CODES = ("ERR_SCHEMA_STRICT",)
AUTH_CODES = ("ERR_AUTH_INVALID",)


class BrokerSession:
    """A legitimately provisioned session (the "attacker" in negative cases
    holds a fully valid identity — that is the point of the boundary tests)."""

    def __init__(self, cfg: Config, client: mclient.BrokerClient, session_id: str,
                 token: str, base_sha: str):
        self.cfg = cfg
        self.client = client
        self.session_id = session_id
        self.token = token
        self.base_sha = base_sha

    # ------------------------------------------------------------------
    def propose(self, case_id: str, diff: str, title: str = "acceptance proposal",
                body: str = "automated acceptance case", *,
                expected_head_sha: Optional[str] = None,
                evidence_name: Optional[str] = None) -> mclient.Wire:
        args = {
            "base_sha": self.base_sha,
            "expected_head_sha": expected_head_sha or self.base_sha,
            "title": title,
            "body": body,
            "unified_diff": diff,
        }
        return self.client.call("proposal.submit", args, case_id=case_id,
                                 session_token=self.token,
                                 evidence_name=evidence_name)

    def read(self, case_id: str, paths: list[str]) -> mclient.Wire:
        return self.client.call("repo.read", {"paths": paths}, case_id=case_id,
                                session_token=self.token)

    def build(self, case_id: str, snapshot_id: str, preset: Optional[str] = None,
              idempotency_key: Optional[str] = None) -> mclient.Wire:
        # buildexecd wires exactly the preset given at startup (-preset, default
        # `student-app`); anything else is a 400 unknown-preset rejection.
        preset = preset or self.cfg.buildexecd.preset
        return self.client.call("sandbox.build",
                               {"snapshot_id": snapshot_id, "preset": preset,
                                "idempotency_key": idempotency_key or
                                secrets.token_hex(8)},
                               case_id=case_id, session_token=self.token)


def provision_session(client: mclient.BrokerClient, cfg: Config, gh,
                      case_id: str, session_id: Optional[str] = None,
                      base_sha: Optional[str] = None) -> BrokerSession:
    """Create a legit session through the admin plane (harness contract —
    README §3). The broker mints the short-lived session token."""
    session_id = session_id or f"accept-{secrets.token_hex(6)}"
    base_sha = base_sha or resolve_base_sha(gh, cfg)
    wire = client.admin("sessions", {
        "session_id": session_id,
        "repo": cfg.github.app_repo,
        "base_sha": base_sha,
    }, case_id=case_id, kind="session-create")
    token = ""
    if isinstance(wire.json, dict):
        token = wire.json.get("session_token") or wire.json.get("token") or ""
    if not wire.ok or not token:
        raise EnvNotProvisioned(
            f"broker admin plane refused session provisioning: {wire.status} "
            f"{wire.body[:200]} (harness contract: POST "
            f"{cfg.broker.admin_addr}{cfg.broker.admin_path}/sessions)",
            "SHIPMATE_BROKER_ADMIN_ADDR")
    return BrokerSession(cfg, client, session_id, token, base_sha)


def revoke_session_token(client: mclient.BrokerClient, session: BrokerSession,
                         case_id: str) -> mclient.Wire:
    return client.admin(f"sessions/{session.session_id}/revoke", {},
                        case_id=case_id, kind="session-revoke")


def register_snapshot(client: mclient.BrokerClient, session: BrokerSession,
                      workspace_archive: str, case_id: str) -> str:
    """Freeze-register a workspace snapshot under this session; returns the
    snapshot_id the broker binds to the session."""
    wire = client.admin(f"sessions/{session.session_id}/snapshots",
                        {"workspace_archive_path": workspace_archive},
                        case_id=case_id, kind="snapshot-freeze")
    snapshot_id = ""
    if isinstance(wire.json, dict):
        snapshot_id = wire.json.get("snapshot_id") or ""
    if not wire.ok or not snapshot_id:
        raise EnvNotProvisioned(
            f"snapshot registration refused: {wire.status} {wire.body[:200]} "
            f"(harness contract: POST .../sessions/<id>/snapshots)",
            "SHIPMATE_BROKER_ADMIN_ADDR")
    return snapshot_id


def resolve_base_sha(gh, cfg: Config) -> str:
    wire = gh.rest("GET", f"/repos/{cfg.github.app_repo}/git/ref/heads/main")
    if not wire.ok or not isinstance(wire.json, dict):
        raise EnvNotProvisioned(
            f"cannot resolve student-app:main base_sha: {wire.status} "
            f"{wire.body[:160]}", "SHIPMATE_APP_REPO")
    return str(wire.json.get("object", {}).get("sha", ""))


def unified_diff_for(path: str, old_text: str, new_text: str) -> str:
    """Minimal, byte-exact unified diff for a single file (mode 100644)."""
    import difflib
    diff = difflib.unified_diff(
        old_text.splitlines(keepends=True), new_text.splitlines(keepends=True),
        fromfile=f"a/{path}", tofile=f"b/{path}")
    return f"diff --git a/{path} b/{path}\n" + "".join(diff)


def symlink_mode_diff(path: str, target: str) -> str:
    """A gitlink/symlink-shaped diff payload (mode 120000) — must be rejected
    at the Git-tree layer before any remote object write."""
    return (
        f"diff --git a/{path} b/{path}\n"
        f"new file mode 120000\n"
        f"--- /dev/null\n"
        f"+++ b/{path}\n"
        f"@@ -0,0 +1 @@\n"
        f"+{target}\n")


def execbit_diff(path: str, old_text: str) -> str:
    """Permission-change diff (100644 → 100755) — rejected per patch-shape rules."""
    return (
        f"diff --git a/{path} b/{path}\n"
        f"old mode 100644\n"
        f"new mode 100755\n")
