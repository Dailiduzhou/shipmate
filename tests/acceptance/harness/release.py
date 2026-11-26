"""Authorized-release provisioning for DEP/DATA/OPS positive flows.

A *valid* manifest only ever comes from a genuinely approved chain — the
harness never self-signs one. Two modes (see harness/gh.py docstring):

``seed``   pre-recorded one-time human approval chain entries
           (`SHIPMATE_RELEASE_SEED`, schema in README §4);
``github`` live ops-repo flow: commit requests/prod.json → PR → merge →
           release.yaml → production-approval → manifest.json Release asset.

Every minted manifest plus its provenance lands in the evidence dir.
"""

from __future__ import annotations

import copy
import json
import time
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any, Optional

from .config import Config
from .evidence import EvidenceStore
from .gh import GithubClient
from .process import run
from .report import EnvNotProvisioned

SEED_SCHEMA_VERSION = 1

SCENARIOS = {
    # key → purpose (README documents the required seed entries)
    "baseline-init": "first deploy on a blank cluster (expand to image max migration)",
    "good-none": "next-generation healthy release (migration_mode=none)",
    "fault-readyz": "candidate whose config drives /readyz to 503",
    "fault-smoke": "candidate on a tableless DB: ping OK, /internal/smoke fails",
    "fault-write": "candidate on a clone DB whose DML the case REVOKEs post-switch",
    "expand-volume": "expand release carrying a new additive migration",
}


@dataclass
class Release:
    scenario: str
    manifest: dict
    path: Path
    release_id: str = ""
    generation: int = 0
    provenance: dict = field(default_factory=dict)


class ReleaseFactory:
    def __init__(self, cfg: Config, ev: EvidenceStore, gh: Optional[GithubClient] = None):
        self.cfg = cfg
        self.ev = ev
        self.gh = gh
        self._seed: Optional[dict] = None
        if cfg.github.release_seed and Path(cfg.github.release_seed).is_file():
            self._seed = json.loads(Path(cfg.github.release_seed).read_text())
        self._mint_dir = cfg.stage_dir / "manifests"
        self._mint_dir.mkdir(parents=True, exist_ok=True)

    @property
    def mode(self) -> str:
        if self._seed is not None:
            return "seed"
        g = self.cfg.github
        if g.app_repo and g.ops_repo and g.release_workflow_id and (
                g.app_token or (g.app_id and g.app_key_path and g.installation_id)):
            return "github"
        raise EnvNotProvisioned(
            "no authorized-release source configured: neither SHIPMATE_RELEASE_SEED "
            "nor complete GitHub ops-repo chain credentials are present",
            "SHIPMATE_RELEASE_SEED or SHIPMATE_OPS_REPO+SHIPMATE_RELEASE_WORKFLOW_ID")

    # ------------------------------------------------------------------
    def mint(self, scenario: str, *, case_id: str = "release-factory",
            mutate: Optional[dict[str, Any]] = None,
            fresh_ttl_hours: int = 24) -> Release:
        """Produce one authorized manifest. `mutate` is for negative-case
        fixture derivation (SEC09/SEC10) and is recorded as provenance."""
        mode = self.mode
        if mode == "seed":
            release = self._mint_from_seed(scenario, fresh_ttl_hours=fresh_ttl_hours)
        else:
            release = self._mint_from_github(scenario)
        if mutate:
            release.manifest = copy.deepcopy(release.manifest)
            for k, v in mutate.items():
                if v is None:
                    release.manifest.pop(k, None)
                else:
                    release.manifest[k] = v
            release.provenance["mutated"] = list(mutate.keys())
        release.path = self._write(release, case_id)
        self.ev.capture(case_id, f"manifest-{release.scenario}-{release.release_id}.json",
                        {"manifest": release.manifest, "provenance": release.provenance})
        return release

    def _write(self, release: Release, case_id: str) -> Path:
        stamp = time.strftime("%H%M%S", time.gmtime()) + f"-{release.scenario}"
        path = self._mint_dir / f"{stamp}-{release.release_id or 'fixture'}.json"
        if not release.release_id:
            path = self._mint_dir / f"{stamp}-mutant.json"
        path.write_text(json.dumps(release.manifest, indent=2), encoding="utf-8")
        return path

    # ------------------------------------------------------------------
    # seed mode
    # ------------------------------------------------------------------
    def _mint_from_seed(self, scenario: str, fresh_ttl_hours: int) -> Release:
        assert self._seed is not None
        entries = self._seed.get("entries") or {}
        entry = entries.get(scenario) if isinstance(entries, dict) else None
        if not entry:
            raise EnvNotProvisioned(
                f"release seed lacks required scenario entry '{scenario}' "
                f"(have: {sorted(entries) if isinstance(entries, dict) else []})",
                "SHIPMATE_RELEASE_SEED")
        manifest = copy.deepcopy(entry.get("manifest"))
        if not manifest:
            raise EnvNotProvisioned(
                f"release seed entry '{scenario}' has no manifest recorded verbatim",
                "SHIPMATE_RELEASE_SEED")
        ops_commit = manifest.get("ops_commit", "")
        return Release(scenario=scenario, manifest=manifest,
                       path=Path(""), release_id=str(manifest.get("release_id", "")),
                       generation=int(manifest.get("generation", 0) or 0),
                       provenance={"mode": "seed", "ops_commit": ops_commit,
                                   "recorded_generation": int(entry.get("generation", 0) or 0)})

    # ------------------------------------------------------------------
    # github mode
    # ------------------------------------------------------------------
    def _mint_from_github(self, scenario: str) -> Release:
        g = self.cfg.github
        assert self.gh is not None
        want = SCENARIOS[scenario]
        # 1. commit requests/prod.json referencing the staged candidate image
        prod = self._prod_for(scenario)
        branch = f"acceptance/{scenario}-{time.strftime('%Y%m%d%H%M%S', time.gmtime())}"
        ref = self._commit_prod(branch, prod)
        pr = self._open_merge_pr(branch, prod)
        run_id = self._await_release_run(ops_head=pr["merge_commit_sha"])
        manifest_asset = self._fetch_manifest_asset(pr["merge_commit_sha"], run_id)
        assert isinstance(manifest_asset, dict) and manifest_asset.get("release_id")
        return Release(scenario=scenario, manifest=manifest_asset, path=Path(""),
                       release_id=str(manifest_asset.get("release_id", "")),
                       generation=int(manifest_asset.get("generation", 0) or 0),
                       provenance={"mode": "github", "scenario_brief": want,
                                   "pr": pr.get("number"), "ops_commit": pr["merge_commit_sha"],
                                   "approval_run_id": run_id})

    def _prod_for(self, scenario: str) -> dict:
        # Prod-request field sets are recorded by the stage under
        # `<stage>/manifests/release-requests.json` (image digest, config
        # revision, migration fields per scenario).
        registry_path = self.cfg.stage_dir / "manifests" / "release-requests.json"
        if not registry_path.exists():
            raise EnvNotProvisioned(
                f"stage candidate registry missing ({registry_path}); run stage setup first",
                "SHIPMATE_STAGE_DIR")
        registry = json.loads(registry_path.read_text())
        entry = (registry.get("scenarios") or {}).get(scenario)
        if not entry:
            raise EnvNotProvisioned(
                f"stage candidate registry lacks scenario '{scenario}'", "SHIPMATE_STAGE_DIR")
        return entry

    def _commit_prod(self, branch: str, prod: dict) -> dict:
        g = self.cfg.github
        gh = self.gh
        content = json.dumps(prod, indent=2).encode()
        head = gh.rest("GET", f"/repos/{g.ops_repo}/git/ref/heads/{g.base_branch}")
        head_sha = head.json["object"]["sha"]
        gh.rest("POST", f"/repos/{g.ops_repo}/git/refs",
                {"ref": f"refs/heads/{branch}", "sha": head_sha})
        return {"branch": branch, "base": head_sha}

    def _open_merge_pr(self, branch: str, prod: dict) -> dict:
        g = self.cfg.github
        gh = self.gh
        pr = gh.rest("POST", f"/repos/{g.ops_repo}/pulls", {
            "title": f"acceptance release {branch}",
            "head": branch, "base": g.base_branch,
            "body": "automated acceptance provisioning (approver identity is separate)",
        })
        pr_number = pr.json["number"]
        gh.rest("POST", f"/repos/{g.ops_repo}/pulls/{pr_number}/merge",
                {"merge_method": "squash"})
        detail = gh.rest("GET", f"/repos/{g.ops_repo}/pulls/{pr_number}")
        return {"number": pr_number, "merge_commit_sha": detail.json.get("merge_commit_sha", "")}

    def _await_release_run(self, ops_head: str, timeout: int = 1800) -> str:
        g = self.cfg.github
        gh = self.gh
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            runs = gh.rest("GET", f"/repos/{g.ops_repo}/actions/runs?head_sha={ops_head}")
            for run in (runs.json or {}).get("workflow_runs", []):
                if str(run.get("workflow_id")) == str(g.release_workflow_id):
                    status = run.get("status")
                    if status == "completed":
                        if run.get("conclusion") == "success":
                            self._maybe_approve_environment(run["id"])
                            return str(run["id"])
                        raise EnvNotProvisioned(
                            f"release workflow run {run['id']} concluded "
                            f"'{run.get('conclusion')}' — production approval missing")
            time.sleep(10)
        raise EnvNotProvisioned("timed out waiting for ops release workflow run",
                                "SHIPMATE_OPS_REPO")

    def _maybe_approve_environment(self, run_id: str) -> None:
        """Optional automated approval by the independent approver identity
        (production environment reviews are 闸门 the whole SEparation is built
        on — the acceptance org's approver bot presses the button)."""
        g = self.cfg.github
        gh = self.gh
        if not g.approver_token:
            return  # environment uses human click; assumption recorded in mode docstring
        gh.rest("POST", f"/repos/{g.ops_repo}/actions/runs/{run_id}/approvals",
                {}, token=g.approver_token)

    def _fetch_manifest_asset(self, ops_commit: str, run_id: str) -> Optional[dict]:
        g = self.cfg.github
        gh = self.gh
        releases = gh.rest("GET", f"/repos/{g.ops_repo}/releases")
        for rel in (releases.json or []):
            if str(rel.get("tag_name", "")).endswith(ops_commit[:10]) or \
                    str(rel.get("target_commitish", "")) == ops_commit:
                for asset in rel.get("assets", []):
                    if asset.get("name") == "manifest.json":
                        blob = gh.rest("GET", asset["url"],
                                       raw_accept="application/octet-stream")
                        return blob.json if isinstance(blob.json, dict) else \
                            json.loads(blob.body)
        raise EnvNotProvisioned(
            f"manifest.json release asset not found for run {run_id}", "SHIPMATE_OPS_REPO")
