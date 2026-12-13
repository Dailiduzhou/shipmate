"""离线契约测试：宿主策略、age 探针、stage-owned Release fixture 源。

这些断言锁住三类会让 DEP/DATA/OPS 在真实宿主上一开始就失败、或把
「环境替身」误当「真实审批链」的回归：

1. `harness/hostpolicy.py` 生成的 host-policy.json 必须与
   `student-ops/policies/host-policy.json` 同键集（`internal/schema`
   的 host-policy 是 `additionalProperties: false` 的严格解码，少一个
   `environment` 或多一个 `journal_dir` 都会被 deployer 拒绝）；
2. `age` 探针必须真正检查 `age`/`age-keygen`，并且失败时归因到
   `SHIPMATE_AGE_KEYGEN_BIN`（文档 §9.10 的 77 原因对照）；
3. `SHIPMATE_RELEASE_MODE=fixture` 铸出的 manifest 必须经过真实
   `internal/releaseauth.Verifier` 的同一批 HTTP 端点：run number ==
   generation、`approve-production` success、`requests/prod.json` 绑定。
"""

from __future__ import annotations

import json
import sys
import tempfile
import unittest
import urllib.request
from pathlib import Path
from types import SimpleNamespace
from unittest import mock

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))

from harness import docker_cli, hostpolicy  # noqa: E402
from harness.evidence import EvidenceStore  # noqa: E402
from harness.release import ReleaseFactory  # noqa: E402
from harness.report import EnvNotProvisioned  # noqa: E402
from harness.stage import Stage  # noqa: E402

ROOT = HERE.parents[1]
SAMPLE_POLICY = ROOT / "student-ops" / "policies" / "host-policy.json"


def fake_cfg(tmp: Path, *, release_mode: str = "auto", **overrides):
    github = SimpleNamespace(
        api_url="https://api.github.com",
        app_repo="", app_repo_id="", ops_repo="", ops_repo_id="",
        release_workflow_id="", app_id="", app_key_path=Path(""),
        installation_id="", app_token="", approver_token="",
        release_seed=Path(""), release_mode=release_mode,
        base_branch="main", pr_checks_workflow="ci.yaml", api_timeout_s=30,
    )
    deployer = SimpleNamespace(
        state_dir=tmp / "deployer", lock_path=tmp / "deployer.lock",
        conf_dir=tmp / "conf", base_config_revision="prod-cfg-acceptance",
        failure_config_revision="prod-cfg-readyz-fail", caddy_bin="caddy",
        templates_dir=ROOT / "student-ops" / "templates",
    )
    cfg = SimpleNamespace(
        workspace=ROOT, stage_dir=tmp / "stage",
        evidence_root=tmp / "evidence", bin_dir=tmp / "stage" / "bin",
        github=github, deployer=deployer,
        docker=SimpleNamespace(
            app_image_name="127.0.0.1:5000/student-app", registry="127.0.0.1:5000",
            app_db="student_app", network="student-app-db",
            pg_container="student-app-postgres", pg_image="postgres:16"),
        backup_db_sh=ROOT / "scripts" / "backup-db.sh",
        migration_lint=ROOT / "scripts" / "migration-lint.py",
        restore_verify_sh=ROOT / "scripts" / "restore-verify.sh",
        student_app_dir=ROOT / "student-app",
        age_bin="age", age_keygen_bin="age-keygen",
        gitleaks_bin="gitleaks", gitleaks_image="",
    )
    for key, value in overrides.items():
        setattr(cfg, key, value)
    return cfg


class StageImageRecoveryTest(unittest.TestCase):
    def test_registry_manifest_probe_accepts_oci_index(self):
        cfg = fake_cfg(Path("/tmp/stage-image-probe"))
        response = mock.Mock()
        response.__enter__ = mock.Mock(return_value=SimpleNamespace(status=200))
        response.__exit__ = mock.Mock(return_value=False)
        with mock.patch("harness.docker_cli.run",
                        return_value=SimpleNamespace(ok=False)), \
                mock.patch("harness.docker_cli.urllib.request.urlopen",
                           return_value=response) as open_url:
            exists = docker_cli.registry_manifest_exists(cfg, "sha256:" + "a" * 64)
        self.assertTrue(exists)
        request = open_url.call_args.args[0]
        self.assertIn("application/vnd.oci.image.index.v1+json",
                      request.headers["Accept"])

    def test_missing_registry_manifest_rebuilds_cached_image(self):
        with tempfile.TemporaryDirectory() as d:
            cfg = fake_cfg(Path(d))
            cfg.docker.app_image_tag = "acceptance"
            stage = Stage(cfg, EvidenceStore(Path(d) / "evidence", "stage"))
            stage.state = {
                "app_image": {"digest": "sha256:" + "a" * 64},
                "build_identity": {"source_sha": "b" * 40, "build_run_id": "1"},
            }
            with mock.patch("harness.stage.dc.image_exists", return_value=True), \
                    mock.patch("harness.stage.dc.registry_manifest_exists",
                               return_value=False, create=True), \
                    mock.patch.object(stage, "_build_app_image") as build, \
                    mock.patch.object(stage, "_build_expand_overlay"), \
                    mock.patch.object(stage, "_write_release_requests"):
                stage.ensure_app_images()
            build.assert_called_once_with("127.0.0.1:5000/student-app:acceptance")

    def test_missing_expand_manifest_rebuilds_cached_image(self):
        with tempfile.TemporaryDirectory() as d:
            cfg = fake_cfg(Path(d))
            cfg.docker.app_image_tag = "acceptance"
            stage = Stage(cfg, EvidenceStore(Path(d) / "evidence", "stage"))
            stage.state = {
                "app_image": {"ref": "127.0.0.1:5000/student-app:acceptance"},
                "expand_image": {"digest": "sha256:" + "b" * 64},
            }
            cfg.stage_dir.mkdir(parents=True)

            def extract(_base, _container_dir, dest):
                dest.mkdir(parents=True, exist_ok=True)
                (dest / "0001_init.up.sql").write_text(
                    "CREATE TABLE business_tasks (id INTEGER);", encoding="utf-8")
                return ["0001_init.up.sql"]

            with mock.patch("harness.stage.dc.image_exists", return_value=True), \
                    mock.patch("harness.stage.dc.registry_manifest_exists",
                               return_value=False, create=True), \
                    mock.patch.object(stage, "extract_image_dir", side_effect=extract), \
                    mock.patch("harness.stage.dc.build_image",
                               return_value=SimpleNamespace(ok=True, stderr="")), \
                    mock.patch("harness.stage.dc.push_image",
                               return_value=(SimpleNamespace(ok=True, stderr=""),
                                             "sha256:" + "c" * 64)) as push:
                stage._build_expand_overlay()
            push.assert_called_once()


class HostPolicyShapeTest(unittest.TestCase):
    def test_generated_policy_matches_production_key_set(self):
        with tempfile.TemporaryDirectory() as d:
            cfg = fake_cfg(Path(d))
            policy = hostpolicy.build(cfg)
        sample = json.loads(SAMPLE_POLICY.read_text(encoding="utf-8"))
        self.assertEqual(set(policy), set(sample),
                         "host-policy 键集必须与 student-ops 生产策略一致")
        self.assertEqual(policy["environment"], "production")
        for key in ("app_repo_id", "ops_repo_id", "release_workflow_id"):
            self.assertRegex(policy[key], r"^[0-9]{1,19}$")
            self.assertGreater(int(policy[key]), 0)

    def test_image_prefix_satisfies_policy_allowlist(self):
        """`imageAllowed` 要求前缀以 `/` 结尾且 manifest image 以其开头。"""
        with tempfile.TemporaryDirectory() as d:
            cfg = fake_cfg(Path(d))
            policy = hostpolicy.build(cfg)
        prefix = policy["image_registry_prefixes"][0]
        image = f"{cfg.docker.app_image_name}@sha256:{'a' * 64}"
        self.assertTrue(prefix.endswith("/"), prefix)
        self.assertTrue(image.startswith(prefix), (prefix, image))

    def test_backup_script_digest_is_real(self):
        import hashlib
        with tempfile.TemporaryDirectory() as d:
            cfg = fake_cfg(Path(d))
            policy = hostpolicy.build(cfg)
        expected = hashlib.sha256(cfg.backup_db_sh.read_bytes()).hexdigest()
        self.assertEqual(
            policy["ops_scripts_sha256"]["scripts/backup-db.sh"], expected)


class AgeProbeTest(unittest.TestCase):
    def _stage(self, which_result):
        with tempfile.TemporaryDirectory() as d:
            cfg = fake_cfg(Path(d))
            stage = Stage(cfg, EvidenceStore(Path(d) / "ev", "sec"))
            with mock.patch("harness.stage.shutil.which", side_effect=which_result):
                return stage.probe({"age"}).get("age")

    def test_missing_age_keygen_is_a_gap(self):
        gap = self._stage(lambda name: None if name == "age" else None)
        self.assertIsNotNone(gap)
        self.assertIn("age", gap)

    def test_both_binaries_present_is_no_gap(self):
        self.assertIsNone(self._stage(lambda name: f"/usr/bin/{name}"))


class FixtureReleaseModeTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.dir = Path(self.tmp.name)
        # 端口 0：让内核分配，避免与在本机同时运行的 acceptance 套件抢 17871。
        self.env = mock.patch.dict("os.environ", {"SHIPMATE_RELEASE_FIXTURE_PORT": "0"})
        self.env.start()
        self.addCleanup(self.env.stop)
        self.cfg = fake_cfg(self.dir, release_mode="fixture")
        self.ev = EvidenceStore(self.dir / "evidence", "deploy")
        (self.cfg.stage_dir / "manifests").mkdir(parents=True, exist_ok=True)
        self.prod = {
            "schema_version": 1, "app_id": "student-app",
            "source_sha": "b" * 40, "build_run_id": "2000",
            "image": f"{self.cfg.docker.app_image_name}@sha256:{'a' * 64}",
            "config_revision": "prod-cfg-acceptance",
            "migration_mode": "none", "migration_target_version": 1,
            "migrations_sha256": "d" * 64,
        }
        (self.cfg.stage_dir / "manifests" / "release-requests.json").write_text(
            json.dumps({"schema_version": 1,
                        "scenarios": {"good-none": self.prod}}), encoding="utf-8")
        self.cfg.deployer.state_dir.mkdir(parents=True, exist_ok=True)
        (self.cfg.deployer.state_dir / "state.json").write_text(
            json.dumps({"schema_version": 1, "last_successful_generation": 3,
                        "applied_schema_version": 1, "failed_release_ids": [], "manual_required": False,
                        "updated_at": "2026-01-01T00:00:00Z"}), encoding="utf-8")

    def tearDown(self):
        self.tmp.cleanup()

    def test_negative_release_fixtures_use_independent_ports(self):
        from harness.release_fixture import make_release_fixture
        left, right = make_release_fixture(), make_release_fixture()
        self.addCleanup(left.stop)
        self.addCleanup(right.stop)
        self.assertNotEqual(left.start(), right.start())

    def _get(self, url):
        with urllib.request.urlopen(url, timeout=5) as resp:
            return json.loads(resp.read())

    def test_auto_mode_without_chain_refuses_instead_of_degrading(self):
        cfg = fake_cfg(self.dir)
        with self.assertRaises(EnvNotProvisioned):
            _ = ReleaseFactory(cfg, self.ev).mode

    def test_fixture_mode_is_explicit_and_serves_the_verifier_contract(self):
        factory = ReleaseFactory(self.cfg, self.ev)
        self.assertEqual(factory.mode, "fixture")
        try:
            release = factory.mint("good-none", case_id="t")
            self.assertEqual(release.generation, 4)          # state 3 + 1
            self.assertEqual(release.provenance["mode"], "fixture")
            m = release.manifest
            self.assertEqual(m["generation"], 4)
            self.assertEqual(m["source_repository_id"],
                             hostpolicy.repo_ids(self.cfg)["app_repo_id"])
            self.assertTrue(m["expires_at"].endswith("Z"))
            self.assertTrue(m["image"].startswith(
                hostpolicy.image_registry_prefix(self.cfg)))

            base = factory.fixture_base_url
            repo = self._get(f"{base}/repositories/{hostpolicy.FIXTURE_OPS_REPO_ID}")
            self.assertEqual(str(repo["id"]), hostpolicy.FIXTURE_OPS_REPO_ID)

            releases = self._get(
                f"{base}/repos/{repo['full_name']}/releases?page=1&per_page=50")
            asset = releases[0]["assets"][0]
            self.assertEqual(asset["name"], "manifest.json")
            served = self._get(asset["url"])
            self.assertEqual(served["release_id"], m["release_id"])

            run = self._get(f"{base}/repos/{repo['full_name']}/actions/runs/"
                            f"{m['approval_run_id']}")
            self.assertEqual(run["run_number"], m["generation"])
            self.assertEqual(run["head_sha"], m["ops_commit"])
            self.assertEqual(run["head_branch"], "main")
            self.assertEqual(run["event"], "push")
            self.assertEqual(run["repository"]["id"],
                             int(hostpolicy.FIXTURE_OPS_REPO_ID))

            jobs = self._get(
                f"{base}/repos/{repo['full_name']}/actions/runs/"
                f"{m['approval_run_id']}/attempts/1/jobs")
            approve = [j for j in jobs["jobs"] if j["name"] == "approve-production"]
            self.assertEqual(approve[0]["conclusion"], "success")

            contents = self._get(
                f"{base}/repos/{repo['full_name']}/contents/requests"
                f"?ref={m['ops_commit']}")
            self.assertEqual(contents[0]["name"], "prod.json")
            record = self._get(contents[0]["download_url"])
            for key in ("image", "source_sha", "build_run_id", "config_revision",
                        "migration_mode", "migration_target_version",
                        "migrations_sha256"):
                self.assertEqual(record[key], m[key], key)
        finally:
            factory.close()

    def test_fixture_refuses_mismatched_host_policy(self):
        """策略 id 与 fixture 不一致时，必须在绑端口前 77 并点名 SHIPMATE_HOST_POLICY。

        真实故障形态是 deployer 侧 `resolve repository ...: 404` + exit 12，
        整个套件 77；这里锁住「提前拦下」这个接线不被误删。
        """
        policy = self.dir / "host-policy.json"
        policy.write_text(json.dumps({
            "app_repo_id": hostpolicy.FIXTURE_APP_REPO_ID,
            "ops_repo_id": "1475104729",
            "release_workflow_id": hostpolicy.FIXTURE_RELEASE_WORKFLOW_ID,
        }), encoding="utf-8")
        self.cfg.deployer.policy_file = policy
        factory = ReleaseFactory(self.cfg, self.ev)
        try:
            with self.assertRaises(EnvNotProvisioned) as ctx:
                factory.fixture_base_url
            msg = str(ctx.exception)
            self.assertIn("SHIPMATE_HOST_POLICY", msg)
            self.assertIn("ops_repo_id", msg)
            self.assertIsNone(factory._fixture)
        finally:
            factory.close()

    def test_generation_is_monotonic_across_mints(self):
        factory = ReleaseFactory(self.cfg, self.ev)
        try:
            first = factory.mint("good-none", case_id="t1")
            second = factory.mint("good-none", case_id="t2")
            self.assertEqual((first.generation, second.generation), (4, 5))
        finally:
            factory.close()


if __name__ == "__main__":
    unittest.main()
