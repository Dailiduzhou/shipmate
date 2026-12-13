"""tests/acceptance/run.py 的离线单元测试（不联网、不需要 docker/SUT）。

覆盖：参数与用例过滤、能力门禁（缺环境 → skip，绝不假绿）、三态退出码映射
（0 / 1 / 77）、证据落盘结构、证据打包与审计链校验。
"""

from __future__ import annotations

import json
import socket
import sys
import tempfile
import types
import unittest
from pathlib import Path
from unittest import mock

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))

import run  # noqa: E402
from harness import jcs  # noqa: E402
from harness.report import CaseFailure, EnvNotProvisioned  # noqa: E402


def _free_port() -> int:
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def stub_module(case_id: str, suite: str = "sec", needs=None, behaviour=None):
    def run_case(ctx):
        if behaviour is None:
            return
        behaviour(ctx)

    return types.SimpleNamespace(
        CASE={"id": case_id, "suite": suite, "title": f"stub {case_id}",
              "needs": list(needs or [])},
        run_case=run_case,
    )


class SuiteRunnerTest(unittest.TestCase):
    def setUp(self) -> None:
        self.tmp = tempfile.TemporaryDirectory()
        self.out = Path(self.tmp.name) / "evidence"

    def tearDown(self) -> None:
        self.tmp.cleanup()

    def _run(self, modules, suite="sec"):
        with mock.patch.object(run, "discover", return_value=modules):
            return run.run_suite(suite, [], self.out)

    def test_caddy_fixture_is_plain_http_and_loopback_only(self):
        cfg = run.Config()
        cfg.stage_dir = Path(self.tmp.name) / "stage"
        cfg.deployer.conf_dir = cfg.stage_dir / "conf"
        cfg.deployer.templates_dir = cfg.stage_dir / "templates"
        stage = run.Stage(cfg, None)
        route = stage.blank_caddyfile().read_text()
        self.assertIn("auto_https off", route)
        self.assertIn("http://" + cfg.deployer.listen_addr, route)
        self.assertIn("bind 127.0.0.1", route)
        stage._render_stage_templates()
        live = (cfg.deployer.templates_dir / "Caddyfile.tmpl").read_text()
        self.assertIn("http://{{.ListenAddr}} {\n\tbind 127.0.0.1", live)
        cfg.deployer.conf_dir = Path(self.tmp.name) / "outside"
        with self.assertRaises(EnvNotProvisioned):
            stage.blank_caddyfile()
        self.assertFalse(cfg.deployer.conf_dir.exists())

    def test_registry_waits_for_http_readiness_after_container_start(self):
        cfg = run.Config()
        cfg.stage_dir = Path(self.tmp.name)
        with mock.patch("harness.stage.dc.registry_reachable", side_effect=[False, False, True]), \
             mock.patch("harness.stage.dc.start_local_registry", return_value=types.SimpleNamespace(ok=True)) as start:
            run.Stage(cfg, None).ensure_registry()
        start.assert_called_once_with(cfg)

    def test_all_pass_exits_zero_and_writes_evidence(self):
        code, summary = self._run([stub_module("SEC90")])
        self.assertEqual(code, 0)
        self.assertEqual(summary["status_counts"]["PASS"], 1)
        run_dir = Path(summary["run_dir"])
        self.assertTrue((run_dir / "summary.json").is_file())
        self.assertTrue((run_dir / "timings.json").is_file())
        data = json.loads((run_dir / "summary.json").read_text(encoding="utf-8"))
        self.assertEqual(data["exit_code"], 0)
        self.assertEqual(data["cases"][0]["case_id"], "SEC90")
        self.assertIn("files", data["evidence"])

    def test_judgment_violation_exits_one(self):
        def boom(ctx):
            raise CaseFailure("sec90.reject", "rejection", "HTTP 200")

        code, summary = self._run([stub_module("SEC90", behaviour=boom)])
        self.assertEqual(code, 1)
        self.assertEqual(summary["status_counts"]["FAIL"], 1)
        self.assertIn("sec90.reject", summary["cases"][0]["error"])

    def test_missing_environment_exits_77_not_zero(self):
        def gap(ctx):
            raise EnvNotProvisioned("docker unavailable", "SHIPMATE_DOCKER_HOST")

        code, summary = self._run([stub_module("SEC90", behaviour=gap)])
        self.assertEqual(code, 77, "an unexecutable suite must never report success")
        self.assertEqual(summary["exit_code"], 77)
        self.assertTrue(summary["cases"][0]["error"].startswith("SKIP:"))

    def test_partial_skip_still_77(self):
        modules = [stub_module("SEC90"),
                   stub_module("SEC91", behaviour=lambda ctx: (_ for _ in ()).throw(
                       EnvNotProvisioned("no broker", "SHIPMATE_BROKER_ADDR")))]
        code, summary = self._run(modules)
        self.assertEqual(code, 77)
        self.assertEqual(summary["status_counts"]["PASS"], 1)
        self.assertEqual(summary["status_counts"]["ERROR"], 1)

    def test_empty_suite_exits_77(self):
        code, summary = self._run([])
        self.assertEqual(code, 77)
        self.assertIn("no executable cases", summary["reason"])

    def test_needs_gate_skips_before_running(self):
        """needs 含未运行的 broker → probe 之外的门禁直接 skip（用例不执行）。"""
        called = {"n": 0}

        def behaviour(ctx):
            called["n"] += 1

        module = stub_module("SEC90", needs=["broker"], behaviour=behaviour)
        with mock.patch.object(run, "discover", return_value=[module]):
            with mock.patch("harness.stage.Stage.probe", return_value={}):
                with mock.patch.object(run, "_tcp_reachable", return_value=False):
                    code, summary = run.run_suite("sec", [], self.out)
        self.assertEqual(code, 77)
        self.assertEqual(called["n"], 0, "gated case must not execute")
        self.assertIn("broker_running", summary["cases"][0]["error"])

    def test_unknown_case_id_is_rejected(self):
        with mock.patch.object(run, "discover", return_value=[stub_module("SEC90")]):
            with self.assertRaises(SystemExit):
                run.run_suite("sec", ["SEC99"], self.out)

    def test_discover_filters_by_suite(self):
        sec = run.discover("sec")
        self.assertTrue(sec, "seed SEC cases must be discoverable")
        self.assertTrue(all(m.CASE["suite"] == "sec" for m in sec))
        self.assertEqual(run.discover("evidence"), [])


class ReachabilityTest(unittest.TestCase):
    def test_closed_port_is_unreachable(self):
        port = _free_port()
        self.assertFalse(run._tcp_reachable(f"http://127.0.0.1:{port}"))

    def test_runtime_gaps_reports_missing_broker(self):
        cfg = run.Config()
        with mock.patch.object(run, "_tcp_reachable", return_value=False):
            gaps = run.runtime_gaps(cfg, {"broker"})
        self.assertIn("broker_running", gaps)
        self.assertIn("does not start the SUT", gaps["broker_running"])


class EvidencePackTest(unittest.TestCase):
    def test_empty_out_dir_exits_77(self):
        with tempfile.TemporaryDirectory() as tmp:
            code, summary = run.pack_evidence(Path(tmp))
        self.assertEqual(code, 77)
        self.assertIn("no acceptance runs", summary["reason"])

    def _fake_run(self, root: Path, exit_code: int, chain_lines=None) -> Path:
        run_dir = root / "runs" / "20260101T000000Z-sec"
        run_dir.mkdir(parents=True)
        (run_dir / "summary.json").write_text(json.dumps({
            "suite": "sec", "status_counts": {"PASS": 1}, "exit_code": exit_code,
        }), encoding="utf-8")
        if chain_lines is not None:
            (run_dir / "audit.jsonl").write_text("\n".join(chain_lines) + "\n",
                                                 encoding="utf-8")
        return run_dir

    def test_green_run_packs_zero(self):
        with tempfile.TemporaryDirectory() as tmp:
            self._fake_run(Path(tmp), 0)
            code, summary = run.pack_evidence(Path(tmp))
            self.assertEqual(code, 0)
            self.assertEqual(summary["failures"], [])
            self.assertTrue(list((Path(tmp) / "packs").glob("*/summary.json")))

    def test_unverified_run_reports_77(self):
        with tempfile.TemporaryDirectory() as tmp:
            self._fake_run(Path(tmp), 77)
            code, summary = run.pack_evidence(Path(tmp))
            self.assertEqual(code, 77)
            self.assertTrue(summary["unverified_runs"])
            self.assertEqual(summary["failures"], [])

    def test_failed_run_is_reported(self):
        with tempfile.TemporaryDirectory() as tmp:
            self._fake_run(Path(tmp), 1)
            code, summary = run.pack_evidence(Path(tmp))
            self.assertEqual(code, 1)
            self.assertTrue(summary["failures"])

    def test_broken_audit_chain_fails_pack(self):
        with tempfile.TemporaryDirectory() as tmp:
            self._fake_run(Path(tmp), 0, chain_lines=['{"seq":1,"hash":"deadbeef"}'])
            code, summary = run.pack_evidence(Path(tmp))
            self.assertEqual(code, 1)
            self.assertFalse(summary["audit_chains"][0]["ok"])

    def test_valid_audit_chain_passes_pack(self):
        record = {"seq": 1, "phase": "intent", "prev_hash": jcs.GENESIS_HASH}
        record["hash"] = jcs.record_hash(record, jcs.GENESIS_HASH)
        with tempfile.TemporaryDirectory() as tmp:
            self._fake_run(Path(tmp), 0, chain_lines=[json.dumps(record)])
            code, summary = run.pack_evidence(Path(tmp))
        self.assertEqual(code, 0)
        self.assertTrue(summary["audit_chains"][0]["ok"])

    def test_deploy_events_are_not_audit_chains(self):
        with tempfile.TemporaryDirectory() as tmp:
            run_dir = self._fake_run(Path(tmp), 0)
            (run_dir / "deploy-events.jsonl").write_text(
                '{"type":"success","release_id":"r1"}\n', encoding="utf-8")
            code, summary = run.pack_evidence(Path(tmp))
        self.assertEqual(code, 0)
        self.assertEqual(summary["audit_chains"], [])


if __name__ == "__main__":
    unittest.main()
