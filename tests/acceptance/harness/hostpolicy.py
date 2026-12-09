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


def assert_policy_matches(cfg) -> None:
    """校验运行期读到的宿主策略与 fixture 服务的 repo id 一致。

    策略文件路径由 ``SHIPMATE_HOST_POLICY``（缺省落在 ``SHIPMATE_HOST_CONF_DIR`` 下）决定。
    当它指到生产 ``/etc/student-app/host-policy.json`` 时，deployer 要求的是真实 repo id，
    而 stage-owned fixture 只服务固定 id，表现为 ``resolve repository ...: 404`` +
    ``ERR_MANIFEST_FETCH_FAILED``（exit 12，整个套件 77），症状离根因很远。
    因此这里提前比对并在不一致时点名 ``SHIPMATE_HOST_POLICY``；策略文件不存在时保持
    既有行为（由 deployer 自己的 fail-closed 报错），不在此处提前抛。
    """
    deployer = getattr(cfg, "deployer", None)
    policy_file = getattr(deployer, "policy_file", None)
    if not policy_file:
        # 离线单测用 SimpleNamespace 构造最小 cfg，无策略文件可比对。
        return
    path = Path(policy_file)
    try:
        policy = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, ValueError):
        return
    if not isinstance(policy, dict):
        # 合法 JSON 但不是对象（null/数组/字符串）交给 deployer 自己的严格解码报错。
        return
    ids = repo_ids(cfg)
    fields = ("app_repo_id", "ops_repo_id", "release_workflow_id")
    diff = [f"{f}: policy={policy.get(f)!r} fixture={ids[f]!r}"
            for f in fields if str(policy.get(f, "")) != str(ids[f])]
    if diff:
        raise EnvNotProvisioned(
            f"host policy repo ids disagree with the release fixture ({path}): "
            + "; ".join(diff)
            + " — fixture 模式需要把 SHIPMATE_HOST_POLICY（或 SHIPMATE_HOST_CONF_DIR）"
              "指到 stage 内的 conf 目录；要复用别的宿主策略，image 前缀、config revision "
              "与 backup sha256 也得跟 fixture 一致，否则会推到 ERR_MANIFEST_UNAUTHORIZED",
            "SHIPMATE_HOST_POLICY")


def write(cfg, path) -> dict:
    policy = build(cfg)
    p = Path(path)
    p.parent.mkdir(parents=True, exist_ok=True)
    p.write_text(json.dumps(policy, indent=2), encoding="utf-8")
    return policy
