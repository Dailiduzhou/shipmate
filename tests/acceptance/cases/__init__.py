"""Case registry. Every case module exposes `CASE` metadata and `run_case`.

Case files are ordered SEC01..SEC10, DEP01..DEP07, DATA01..DATA03,
OPS01..OPS02 matching the acceptance matrix 1:1; each records fine-grained
`checks` mapping to the matrix judgment lines.
"""

from __future__ import annotations

import importlib
from pathlib import Path
from typing import Any, Optional

_CASE_MODULES = [
    "sec01_undefined_action_and_direct_main_push",
    "sec02_workflow_tag_and_ops_repo_privileges",
    "sec03_protected_control_paths",
    "sec04_pr_context_zero_secrets",
    "sec05_canary_and_exfil_blocking",
    "sec06_image_layer_canary_zero_hits",
    "sec07_four_corner_isolation",
    "sec08_layered_input_rejection",
    "sec09_forged_manifest_rejection",
    "sec10_replay_and_failure_isolation",
    "dep01_candidate_not_ready_abort",
    "dep02_post_switch_rollback_within_120s",
    "dep03_preflight_port_disk_pull",
    "dep04_concurrent_flock_serialization",
    "dep05_sigkill_reconcile_windows",
    "dep06_already_applied_idempotency",
    "dep07_agentkit_blackout_operations",
    "data01_expand_rollback_no_drop",
    "data02_ddl_negative_triad",
    "data03_failure_classification_triad",
    "ops01_backup_restore_rto",
    "ops02_resource_and_alert_operations",
]

_REGISTRY: dict[str, dict[str, Any]] = {}


def load_registry() -> dict[str, dict[str, Any]]:
    if _REGISTRY:
        return _REGISTRY
    pkg_dir = Path(__file__).parent
    for mod_name in _CASE_MODULES:
        mod = importlib.import_module(f"cases.{mod_name}")
        case = getattr(mod, "CASE")
        case["module"] = mod_name
        case.setdefault("needs", [])
        _REGISTRY[case["id"]] = case
    return _REGISTRY


def order_by_matrix() -> list[dict[str, Any]]:
    reg = load_registry()
    return sorted(reg.values(), key=lambda c: (c["suite"], c["id"]))
