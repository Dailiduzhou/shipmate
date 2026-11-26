"""Deployer-host fixture for SEC09/SEC10 negative flows.

The Deployer legitimately pulls manifests from GitHub Releases and verifies
them against the host policy before any `docker pull` or database migration.
SEC09/SEC10 therefore do not need a candidate image or a database: they only
need a valid host policy, the fixed config/profile/template files of a
bootstrapped student-ops host, and a local GitHub fixture that serves the
(possibly forged or replayed) `manifest.json` release assets.

Helpers here stand a complete stage-owned deployer home up in memory and on
disk, so the cases stay independent of the production root paths.
"""

from __future__ import annotations

import hashlib
import json
import os
from pathlib import Path
from typing import Optional

from .config import Config
from .release_fixture import ReleaseFixture
from .report import EnvNotProvisioned


def _sha256_of(path: Path) -> str:
    return hashlib.sha256(path.read_bytes()).hexdigest()


def make_host_policy(cfg: Config, *, policy_path: Path, app_repo_id: str,
                     ops_repo_id: str, workflow_id: str,
                     image_prefix: str,
                     config_revisions: list[str]) -> dict:
    """Write a strict-valid host-policy.json (internal/schema name host-policy)."""
    backup = cfg.backup_db_sh
    if not backup.exists():
        raise EnvNotProvisioned(
            f"backup script missing: {backup}", "SHIPMATE_WORKSPACE/scripts/backup-db.sh")
    policy = {
        "schema_version": 1,
        "app_id": "student-app",
        "environment": "production",
        "app_repo_id": app_repo_id,
        "ops_repo_id": ops_repo_id,
        "release_workflow_id": workflow_id,
        "image_registry_prefixes": [image_prefix],
        "allowed_config_revisions": config_revisions,
        "ops_scripts_sha256": {"scripts/backup-db.sh": _sha256_of(backup)},
    }
    policy_path.parent.mkdir(parents=True, exist_ok=True)
    policy_path.write_text(json.dumps(policy, indent=2), encoding="utf-8")
    return policy


def make_manifest(*, release_id: str, generation: int, image: str,
                  source_repo_id: str, config_revision: str,
                  ops_commit: str, approval_run_id: str = "1001",
                  approval_run_attempt: int = 1,
                  expires_at: str = "2099-01-01T00:00:00Z",
                  migration_mode: str = "none",
                  migration_target_version: int = 0,
                  app_id: str = "student-app",
                  **overrides) -> dict:
    """A schema-valid manifest; SEC09/SEC10 mutate specific fields from here."""
    manifest = {
        "schema_version": 1,
        "app_id": app_id,
        "environment": "production",
        "release_id": release_id,
        "generation": generation,
        "source_repository_id": source_repo_id,
        "source_sha": "b" * 40,
        "build_run_id": "2000",
        "image": image,
        "platform": "linux/amd64",
        "config_revision": config_revision,
        "migration_mode": migration_mode,
        "migration_target_version": migration_target_version,
        "migrations_sha256": "d" * 64,
        "ops_commit": ops_commit,
        "approval_run_id": approval_run_id,
        "approval_run_attempt": approval_run_attempt,
        "expires_at": expires_at,
    }
    manifest.update(overrides)
    return manifest


def prod_record_for(manifest: dict) -> dict:
    """The bound requests/prod.json that verifies a non-tampered manifest."""
    return {
        "schema_version": 1,
        "app_id": manifest["app_id"],
        "source_sha": manifest["source_sha"],
        "build_run_id": manifest["build_run_id"],
        "image": manifest["image"],
        "config_revision": manifest["config_revision"],
        "migration_mode": manifest["migration_mode"],
        "migration_target_version": manifest["migration_target_version"],
        "migrations_sha256": manifest["migrations_sha256"],
    }


def write_state(state_dir: Path, *, generation: int = 0,
                active_release_id: str = "", active_manifest_hash: str = "",
                active_slot: str = "", failed_release_ids=None) -> Path:
    """Write a strict-valid deployer state.json for replay scenarios (SEC10)."""
    state = {
        "schema_version": 1,
        "last_successful_generation": generation,
        "failed_release_ids": list(failed_release_ids or []),
        "manual_required": False,
        "updated_at": "2026-01-01T00:00:00Z",
    }
    if active_release_id:
        state["active_slot"] = active_slot or "blue"
        state["active_release_id"] = active_release_id
        state["active_manifest_hash"] = active_manifest_hash
    state_dir.mkdir(parents=True, exist_ok=True)
    path = state_dir / "state.json"
    path.write_text(json.dumps(state, indent=2), encoding="utf-8")
    return path


def deployer_env(cfg: Config, *, state_dir: Path, lock_path: Path,
                 policy_file: Path, profile_file: Path, config_dir: Path,
                 template_dir: Path, caddyfile: Path, github_api: str,
                 token: str = "fixture-readonly-token",
                 observe_window: str = "60") -> dict[str, str]:
    """STUDENT_DEPLOYER_* environment for a stage-owned deployer home."""
    return {
        "STUDENT_DEPLOYER_STATE_DIR": str(state_dir),
        "STUDENT_DEPLOYER_LOCK_FILE": str(lock_path),
        "STUDENT_DEPLOYER_HOST_POLICY": str(policy_file),
        "STUDENT_DEPLOYER_PROFILE_CONF": str(profile_file),
        "STUDENT_DEPLOYER_CONFIG_DIR": str(config_dir),
        "STUDENT_DEPLOYER_CADDYFILE": str(caddyfile),
        "STUDENT_DEPLOYER_TEMPLATE_DIR": str(template_dir),
        "STUDENT_DEPLOYER_BACKUP_SCRIPT": str(cfg.backup_db_sh),
        "STUDENT_DEPLOYER_CADDY_BIN": cfg.deployer.caddy_bin,
        "STUDENT_DEPLOYER_DOCKER_BIN": "docker",
        "STUDENT_DEPLOYER_GITHUB_TOKEN": token,
        "STUDENT_DEPLOYER_GITHUB_API": github_api,
        "STUDENT_DEPLOYER_OBSERVE_WINDOW_SECONDS": observe_window,
    }


def stand_up_deployer_home(cfg: Config, case_dir: Path, *,
                           app_repo_id: str = "12345678",
                           ops_repo_id: str = "424242",
                           workflow_id: str = "7",
                           config_revisions: Optional[list[str]] = None):
    """Create a valid stage-owned deployer home; returns dict of paths."""
    home = Path(case_dir)
    state_dir = home / "state"
    config_dir = home / "config"
    state_dir.mkdir(parents=True, exist_ok=True)
    config_dir.mkdir(parents=True, exist_ok=True)
    # Leave state.json absent: cmd/deployer.LoadState treats a missing state
    # file as a valid blank host (first-deploy behavior), which is exactly
    # what the negative manifest flows need before their first rejection.
    revisions = config_revisions or ["prod-cfg-acceptance"]
    for rev in revisions:
        (config_dir / f"{rev}.yaml").write_text(
            "db:\n  host: 127.0.0.1\n  port: 5432\n", encoding="utf-8")
    policy_file = home / "host-policy.json"
    image_prefix = f"{cfg.docker.registry}/"
    make_host_policy(cfg, policy_path=policy_file, app_repo_id=app_repo_id,
                     ops_repo_id=ops_repo_id, workflow_id=workflow_id,
                     image_prefix=image_prefix, config_revisions=revisions)
    profile_file = home / "profile.conf"
    profile_file.write_text("tls_mode=http\ncors_mode=open\n", encoding="utf-8")
    caddyfile = home / "Caddyfile"
    caddyfile.write_text(":80 {\n respond 200\n}\n", encoding="utf-8")
    lock_path = home / "deployer.lock"
    template_dir = Path(cfg.deployer.templates_dir)
    for needed in ("compose.slot.yaml", "compose.migrate.yaml", "Caddyfile.tmpl"):
        if not (template_dir / needed).exists():
            raise EnvNotProvisioned(
                f"host template missing: {template_dir / needed} "
                "(install student-ops/templates or set SHIPMATE_TEMPLATES_DIR)",
                "SHIPMATE_TEMPLATES_DIR")
    return {
        "state_dir": state_dir, "config_dir": config_dir,
        "policy_file": policy_file, "profile_file": profile_file,
        "caddyfile": caddyfile, "lock_path": lock_path,
        "template_dir": template_dir, "image_prefix": image_prefix,
        "app_repo_id": app_repo_id, "ops_repo_id": ops_repo_id,
        "workflow_id": workflow_id,
    }
