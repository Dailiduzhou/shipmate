"""Authorized-release provisioning for DEP/DATA/OPS positive flows.

A *valid* manifest only ever comes from a genuinely approved chain — the
harness never self-signs one. Three modes (see harness/gh.py docstring):

``seed``    pre-recorded one-time human approval chain entries
            (`SHIPMATE_RELEASE_SEED`, schema in README §4);
``github``  live ops-repo flow: commit requests/prod.json → PR → merge →
            release.yaml → production-approval → manifest.json Release asset;
``fixture`` stage-owned GitHub Releases/Actions stand-in
            (`SHIPMATE_RELEASE_MODE=fixture`). Explicitly selected, never
            implied: the real approval chain stays unverified and the run
            records `release_mode=fixture` in evidence.

Every minted manifest plus its provenance lands in the evidence dir.
"""

from __future__ import annotations

import copy
import hashlib
import json
import os
import time
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any, Optional

from . import hostpolicy
from .config import Config
from .deploy_fixture import prod_record_for
from .evidence import EvidenceStore
from .gh import GithubClient
from .process import run
from .release_fixture import ReleaseFixture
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
        self._fixture: Optional[ReleaseFixture] = None
        self._generation = 0

    @property
    def mode(self) -> str:
        want = self.cfg.github.release_mode
        g = self.cfg.github
        has_github_chain = bool(
            g.app_repo and g.ops_repo and g.release_workflow_id and g.ops_token and g.approver_token
            and (g.app_token or (g.app_id and g.app_key_path and g.installation_id)))
        if want == "fixture":
            return "fixture"
        if want == "seed":
            if self._seed is None:
                raise EnvNotProvisioned(
                    "SHIPMATE_RELEASE_MODE=seed but no SHIPMATE_RELEASE_SEED file",
                    "SHIPMATE_RELEASE_SEED")
            return "seed"
        if want == "github":
            if not has_github_chain:
                raise EnvNotProvisioned(
                    "SHIPMATE_RELEASE_MODE=github but the ops-repo chain is incomplete",
                    "SHIPMATE_OPS_REPO+SHIPMATE_RELEASE_WORKFLOW_ID")
            return "github"
        if want != "auto":
            raise EnvNotProvisioned(
                f"unknown SHIPMATE_RELEASE_MODE={want!r} "
                "(expected auto|seed|github|fixture)", "SHIPMATE_RELEASE_MODE")
        if self._seed is not None:
            return "seed"
        if has_github_chain:
            return "github"
        raise EnvNotProvisioned(
            "no authorized-release source configured: set SHIPMATE_RELEASE_SEED or the "
            "complete GitHub ops-repo chain, or opt into the stage-owned fixture "
            "(SHIPMATE_RELEASE_MODE=fixture) for contract verification",
            "SHIPMATE_RELEASE_SEED or SHIPMATE_OPS_REPO+SHIPMATE_RELEASE_WORKFLOW_ID")

    # ------------------------------------------------------------------
    @property
    def fixture_base_url(self) -> str:
        """Base URL of the stage-owned GitHub stand-in (fixture mode only).

        Started lazily so `deployer rollback/status/reconcile` keep a valid
        `STUDENT_DEPLOYER_GITHUB_API` even when no case minted a manifest.
        """
        if self.mode != "fixture":
            return ""
        if self._fixture is None:
            hostpolicy.assert_policy_matches(self.cfg)
            ids = hostpolicy.repo_ids(self.cfg)
            self._fixture = ReleaseFixture(
                ops_repo_id=int(ids["ops_repo_id"]),
                workflow_id=int(ids["release_workflow_id"]),
                port=int(os.environ.get("SHIPMATE_RELEASE_FIXTURE_PORT", "17871")))
            self._fixture.start()
        return self._fixture.base_url()

    def bind_fixture_prod(self, manifest: dict[str, Any]) -> None:
        """Bind a fixture manifest to its matching requests/prod.json record."""
        if self.mode != "fixture" or self._fixture is None:
            raise EnvNotProvisioned(
                "fixture prod binding requires fixture mode and a minted release",
                "SHIPMATE_RELEASE_MODE")
        self._fixture.register_prod_record(
            manifest["ops_commit"], prod_record_for(manifest))

    def close(self) -> None:
        if self._fixture is not None:
            self._fixture.stop()
            self._fixture = None

    # ------------------------------------------------------------------
    def mint(self, scenario: str, *, case_id: str = "release-factory",
            mutate: Optional[dict[str, Any]] = None,
            fresh_ttl_hours: int = 24) -> Release:
        """Produce one authorized manifest. `mutate` is for negative-case
        fixture derivation (SEC09/SEC10) and is recorded as provenance."""
        mode = self.mode
        if mode == "seed":
            release = self._mint_from_seed(scenario, fresh_ttl_hours=fresh_ttl_hours)
        elif mode == "fixture":
            release = self._mint_from_fixture(scenario)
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
            if self.mode == "fixture":
                # 负例注入必须让 SUT 真的拉到被篡改的字节：只改本地对象的话
                # deployer 仍从 fixture 取到未篡改 manifest（DEP03 Leg B 会误判成功）。
                assert self._fixture is not None
                self._fixture.register_release(
                    release.manifest, tag=f"mutant-{release.release_id}")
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
    # fixture mode (stage-owned GitHub Releases/Actions stand-in)
    # ------------------------------------------------------------------
    def _next_generation(self) -> int:
        """Monotonic per-suite generation: the verifier rejects
        `generation <= last_successful_generation` and DEP06 re-applies the same
        minted manifest, so callers mint exactly once per deploy."""
        current = 0
        state_file = Path(self.cfg.deployer.state_dir) / "state.json"
        if state_file.exists():
            try:
                current = int(json.loads(state_file.read_text()).get(
                    "last_successful_generation") or 0)
            except (ValueError, json.JSONDecodeError):
                current = 0
        self._generation = max(self._generation, current) + 1
        return self._generation

    def _mint_from_fixture(self, scenario: str) -> Release:
        """Build the manifest from the stage-recorded candidate field set and
        publish it through the fixture exactly as GitHub would serve it.

        The SUT still runs every check (`internal/releaseauth.Verifier`):
        policy, expiry, generation monotonicity, approval run + job, and the
        `requests/prod.json` binding at `ops_commit`. Only the GitHub side of
        that chain is stage-owned.
        """
        prod = self._prod_for(scenario)
        ids = hostpolicy.repo_ids(self.cfg)
        base_url = self.fixture_base_url
        assert self._fixture is not None
        generation = self._next_generation()
        stamp = time.strftime("%Y%m%dt%H%M%Sz", time.gmtime())
        run_id = 900000 + generation
        ops_commit = hashlib.sha1(
            f"{scenario}:{generation}:{ids['ops_repo_id']}".encode()).hexdigest()
        manifest = {
            "schema_version": 1,
            "app_id": "student-app",
            "environment": "production",
            # 带运行时间戳：上一轮的 release_id 可能已被 deployer 计入
            # failed_release_ids（隔离），复用同一 id 会让本轮的首次发布被
            # 「已隔离，跳过重试」直接跳过。generation 语义不变。
            "release_id": f"acceptance-{scenario}-{stamp}-g{generation}",
            "generation": generation,
            "source_repository_id": ids["app_repo_id"],
            "source_sha": prod["source_sha"],
            "build_run_id": str(prod["build_run_id"]),
            "image": prod["image"],
            "platform": "linux/amd64",
            "config_revision": prod["config_revision"],
            "migration_mode": prod["migration_mode"],
            "migration_target_version": int(prod["migration_target_version"]),
            "migrations_sha256": prod["migrations_sha256"],
            "ops_commit": ops_commit,
            "approval_run_id": str(run_id),
            "approval_run_attempt": 1,
            "expires_at": time.strftime(
                "%Y-%m-%dT%H:%M:%SZ",
                time.gmtime(time.time() + 24 * 3600)),
        }
        self._fixture.register_run(run_id, run_number=generation,
                                   head_sha=ops_commit, attempt=1,
                                   workflow_id=int(ids["release_workflow_id"]))
        self._fixture.register_prod_record(ops_commit, prod)
        self._fixture.register_release(manifest, tag=f"{scenario}-g{generation}")
        return Release(scenario=scenario, manifest=manifest, path=Path(""),
                       release_id=manifest["release_id"], generation=generation,
                       provenance={"mode": "fixture", "ops_commit": ops_commit,
                                   "approval_run_id": str(run_id),
                                   "github_api": base_url,
                                   "note": "stage-owned GitHub Releases/Actions stand-in; "
                                           "the real production approval chain is NOT "
                                           "exercised by this run"})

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
        if self.mode == "github":
            return self._real_candidate_for(scenario)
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
        # DEP05 的扩展已在切流前提交。随后 none 仅能复用与账本同版的实际镜像和迁移树。
        if entry["migration_mode"] == "none":
            ledger = Path(self.cfg.deployer.state_dir) / "state.json"
            if ledger.exists():
                version = json.loads(ledger.read_text())["applied_schema_version"]
                if version != entry["migration_target_version"]:
                    expanded = registry["scenarios"]["expand-volume"]
                    if version != expanded["migration_target_version"]:
                        raise EnvNotProvisioned(f"no staged candidate for schema version {version}")
                    return {**expanded, "migration_mode": "none",
                            "config_revision": entry["config_revision"]}
        return entry

    def _real_candidate_for(self, scenario: str) -> dict:
        g = self.cfg.github
        if scenario == "expand-volume":
            raise EnvNotProvisioned(
                "expand overlay has no independently built F05 candidate",
                "SHIPMATE_GH_CANDIDATE_JSON for a candidate containing the expand migration")
        path = Path(g.candidate_file)
        if not path.is_file():
            raise EnvNotProvisioned(
                "github mode requires the real F05 candidate.json; stage-generated "
                "source/build/image identities are not valid release inputs",
                "SHIPMATE_GH_CANDIDATE_JSON")
        candidate = json.loads(path.read_text(encoding="utf-8"))
        required = {"app_id", "source_sha", "build_run_id", "image",
                    "migrations_sha256", "highest_migration_version"}
        if not required <= set(candidate):
            raise EnvNotProvisioned(
                f"candidate.json missing fields: {sorted(required - set(candidate))}",
                "SHIPMATE_GH_CANDIDATE_JSON")
        if scenario == "baseline-init":
            migration_mode = "expand"
        else:
            migration_mode = "none"
        return {
            "schema_version": 1,
            "app_id": candidate["app_id"],
            "source_sha": candidate["source_sha"],
            "build_run_id": str(candidate["build_run_id"]),
            "image": candidate["image"],
            "config_revision": g.candidate_config_revision,
            "migration_mode": migration_mode,
            "migration_target_version": int(candidate["highest_migration_version"]),
            "migrations_sha256": candidate["migrations_sha256"],
        }

    def _ops_rest(self, method: str, path: str, body: Optional[dict] = None,
                  token: Optional[str] = None, raw_accept: Optional[str] = None) -> Any:
        g = self.cfg.github
        token = token or g.ops_token
        if not token:
            raise EnvNotProvisioned("ops maintainer token missing", "SHIPMATE_GH_OPS_TOKEN")
        wire = self.gh.rest(method, path, body, token=token, raw_accept=raw_accept)
        if not wire.ok:
            raise EnvNotProvisioned(
                f"ops API {method} {path} failed: {wire.status} {wire.body[:200]}")
        return wire.json

    def _commit_prod(self, branch: str, prod: dict) -> dict:
        g = self.cfg.github
        head = self._ops_rest("GET", f"/repos/{g.ops_repo}/git/ref/heads/{g.base_branch}")
        head_sha = head["object"]["sha"]
        head_commit = self._ops_rest("GET", f"/repos/{g.ops_repo}/git/commits/{head_sha}")
        content = json.dumps(prod, indent=2) + "\n"
        blob = self._ops_rest("POST", f"/repos/{g.ops_repo}/git/blobs",
                              {"content": content, "encoding": "utf-8"})
        tree = self._ops_rest("POST", f"/repos/{g.ops_repo}/git/trees", {
            "base_tree": head_commit["tree"]["sha"],
            "tree": [{"path": "requests/prod.json", "mode": "100644",
                      "type": "blob", "sha": blob["sha"]}],
        })
        commit = self._ops_rest("POST", f"/repos/{g.ops_repo}/git/commits", {
            "message": f"acceptance release {branch}",
            "tree": tree["sha"], "parents": [head_sha],
        })
        self._ops_rest("POST", f"/repos/{g.ops_repo}/git/refs",
                       {"ref": f"refs/heads/{branch}", "sha": commit["sha"]})
        return {"branch": branch, "base": head_sha, "head_sha": commit["sha"]}

    def _open_merge_pr(self, branch: str, prod: dict) -> dict:
        g = self.cfg.github
        if not g.approver_token:
            raise EnvNotProvisioned("independent PR reviewer token missing",
                                    "SHIPMATE_GH_APPROVER_TOKEN")
        pr = self._ops_rest("POST", f"/repos/{g.ops_repo}/pulls", {
            "title": f"acceptance release {branch}",
            "head": branch, "base": g.base_branch,
            "body": "automated acceptance provisioning (approver identity is separate)",
        })
        pr_number = pr["number"]
        self._ops_rest("POST", f"/repos/{g.ops_repo}/pulls/{pr_number}/reviews",
                       {"event": "APPROVE", "body": "independent acceptance review"},
                       token=g.approver_token)
        merged = self._ops_rest("PUT", f"/repos/{g.ops_repo}/pulls/{pr_number}/merge",
                                {"merge_method": "squash"})
        if merged.get("merged") is not True or not merged.get("sha"):
            raise EnvNotProvisioned(f"ops PR {pr_number} merge was not completed: {merged}")
        return {"number": pr_number, "merge_commit_sha": merged["sha"]}

    def _await_release_run(self, ops_head: str, timeout: int = 1800) -> str:
        g = self.cfg.github
        gh = self.gh
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            runs = self._ops_rest("GET", f"/repos/{g.ops_repo}/actions/runs?head_sha={ops_head}")
            for run in (runs or {}).get("workflow_runs", []):
                if (str(run.get("workflow_id")) == str(g.release_workflow_id)
                        and run.get("head_sha") == ops_head):
                    status = run.get("status")
                    if status == "waiting":
                        self._maybe_approve_environment(run["id"])
                    if status == "completed":
                        if run.get("conclusion") == "success":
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
        pending = self._ops_rest(
            "GET", f"/repos/{g.ops_repo}/actions/runs/{run_id}/pending_deployments")
        environment_ids = [d["environment"]["id"] for d in pending or []]
        if not environment_ids or not g.approver_token:
            return
        self._ops_rest(
            "POST", f"/repos/{g.ops_repo}/actions/runs/{run_id}/pending_deployments",
            {"environment_ids": environment_ids, "state": "approved",
             "comment": "independent automated production acceptance approval"},
            token=g.approver_token)

    def _fetch_manifest_asset(self, ops_commit: str, run_id: str) -> Optional[dict]:
        g = self.cfg.github
        gh = self.gh
        releases = self._ops_rest("GET", f"/repos/{g.ops_repo}/releases")
        for rel in releases or []:
            if str(rel.get("tag_name", "")).endswith(ops_commit[:10]) or \
                    str(rel.get("target_commitish", "")) == ops_commit:
                for asset in rel.get("assets", []):
                    if asset.get("name") == "manifest.json":
                        manifest = self._ops_rest(
                            "GET", asset["url"], raw_accept="application/octet-stream")
                        if (manifest.get("ops_commit") != ops_commit
                                or str(manifest.get("approval_run_id")) != str(run_id)):
                            raise EnvNotProvisioned(
                                f"manifest binding mismatch for run {run_id}")
                        return manifest
        raise EnvNotProvisioned(
            f"manifest.json release asset not found for run {run_id}", "SHIPMATE_OPS_REPO")
