"""Stage-owned `host-policy.json` generation.

`internal/releaseauth.LoadHostPolicy` strict-decodes this file with
`internal/schema` name `host-policy` (`additionalProperties: false`, all
required fields present, every id a positive decimal string) and then applies
semantic checks (non-empty prefix/allowlist, `environment == production`).
A scaffold that merely *looks* like a policy is rejected before any manifest
is read — so the acceptance host must emit exactly the production shape,
including the real `sha256` of `scripts/backup-db.sh` (the deployer refuses to
run the backup gate for a script whose digest is not fixed by policy).

The fixture repo ids are the ones the stage-owned GitHub fixture serves
(`harness/release_fixture.py`), which is what makes DEP/DATA/OPS runnable
without a real GitHub approval chain when `SHIPMATE_RELEASE_MODE=fixture`.
"""

from __future__ import annotations

import hashlib
import json
from pathlib import Path

from .report import EnvNotProvisioned

# Fixture ids are fixed so the host policy and the fixture server agree without
# an operator hand-editing either side. Real deployments (bootstrap.sh writes
# the scaffold; student-ops/policies/host-policy.json is the source of truth)
# always carry the operator's real ids.
FIXTURE_APP_REPO_ID = "12345678"
FIXTURE_OPS_REPO_ID = "424242"
FIXTURE_RELEASE_WORKFLOW_ID = "7"
FIXTURE_BACKUP_SCRIPT = "scripts/backup-db.sh"


def repo_ids(cfg) -> dict[str, str]:
    """Ids that both the host policy and the release source must agree on."""
    return {
        "app_repo_id": cfg.github.app_repo_id or FIXTURE_APP_REPO_ID,
        "ops_repo_id": cfg.github.ops_repo_id or FIXTURE_OPS_REPO_ID,
        "release_workflow_id": cfg.github.release_workflow_id or FIXTURE_RELEASE_WORKFLOW_ID,
    }


def image_registry_prefix(cfg) -> str:
    """`internal/releaseauth.HostPolicy.imageAllowed` requires the allowlist
    entry to end with `/` and the manifest image to start with it, so the
    prefix is the image name minus its last path segment."""
    name = cfg.docker.app_image_name.rstrip("/")
    prefix = name.rsplit("/", 1)[0] + "/" if "/" in name else name + "/"
    return prefix


def build(cfg) -> dict:
    """Schema-valid host policy for the acceptance host."""
    backup = Path(cfg.backup_db_sh)
    if not backup.exists():
        raise EnvNotProvisioned(
            f"backup script missing: {backup}", "SHIPMATE_WORKSPACE")
    ids = repo_ids(cfg)
    return {
        "schema_version": 1,
        "app_id": "student-app",
        "environment": "production",
        "app_repo_id": ids["app_repo_id"],
        "ops_repo_id": ids["ops_repo_id"],
        "release_workflow_id": ids["release_workflow_id"],
        "image_registry_prefixes": [image_registry_prefix(cfg)],
        "allowed_config_revisions": [
            cfg.deployer.base_config_revision,
            cfg.deployer.failure_config_revision,
            "prod-cfg-smoke-fail",
            "prod-cfg-write-fail",
        ],
        "ops_scripts_sha256": {
            FIXTURE_BACKUP_SCRIPT: hashlib.sha256(backup.read_bytes()).hexdigest(),
        },
    }


def write(cfg, path) -> dict:
    policy = build(cfg)
    p = Path(path)
    p.parent.mkdir(parents=True, exist_ok=True)
    p.write_text(json.dumps(policy, indent=2), encoding="utf-8")
    return policy
