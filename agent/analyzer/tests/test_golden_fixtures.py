"""夹具回归套件（unittest 等价入口，确保 ``make self-check`` 与单测体系判定一致）。"""

from __future__ import annotations

import os
import unittest

from agent.analyzer.selfcheck import list_fixtures, run_fixture
from agent.analyzer import analyze
from agent.analyzer.repoview import DirRepoView

FIXTURES = os.path.join(os.path.dirname(__file__), "..", "fixtures")


class GoldenFixtureTest(unittest.TestCase):
    def test_at_least_11_multilanguage_fixtures(self):
        fixtures = list_fixtures()
        self.assertGreaterEqual(len(fixtures), 11, "回归夹具不少于 11 组")
        language_seen = {
            analyze(DirRepoView(os.path.join(FIXTURES, name, "repo")))["language_stack"][0]
            for name in fixtures
        }
        self.assertLessEqual({"go", "nodejs", "python", "java", "rust", "dotnet"} - language_seen,
                             set(), "六大语言栈均应有代表性夹具")

    def test_every_fixture_matches_golden(self):
        fixtures = list_fixtures()
        self.assertTrue(fixtures, "夹具目录为空")
        failures = []
        for name in fixtures:
            ok, message = run_fixture(name)
            if not ok:
                failures.append(message)
        self.assertEqual(failures, [], "\n".join(failures))

    def test_existing_dockerfile_is_kept_and_hardened_not_replaced(self):
        analysis = analyze(DirRepoView(os.path.join(FIXTURES, "go-chi-automigrate", "repo")))
        dockerfile = analysis["existing_containers"]["dockerfile"]
        self.assertTrue(dockerfile["present"])
        self.assertTrue(dockerfile["keep"], "已有 Dockerfile 必须标记为保留")
        self.assertIn("runs_as_root", dockerfile["hardening_findings"])
        # 缺席补齐但不覆盖：package/cgo 语言文件存在时可接力提示，而非改写既有容器定义
        self.assertIn("dockerfile_runs_as_root", analysis["contract_gaps"])

    def test_contract_gap_code_universe_is_closed(self):
        allowed = {
            "missing_livez", "missing_readyz", "missing_version_endpoint",
            "missing_sigterm_handler", "dockerfile_runs_as_root",
            "missing_dockerignore", "auto_ddl_in_serve",
        }
        for name in list_fixtures():
            gaps = analyze(DirRepoView(os.path.join(FIXTURES, name, "repo")))["contract_gaps"]
            self.assertTrue(set(gaps) <= allowed, f"{name}: 未登记的 gap 代码 {set(gaps) - allowed}")


if __name__ == "__main__":
    unittest.main()
