"""Offline inventory gate for the acceptance case catalogue.

Locks three things that previously drifted silently:
  * every suite's case IDs and their execution order (DATA01 must run after the
    none-mode cases because it changes the live schema version);
  * every ``CASE['needs']`` token is one the stage actually probes — a typo
    would otherwise be ignored and the case would run without its prerequisite;
  * the promoted catalogue covers the PRD acceptance matrix.
"""

from __future__ import annotations

import unittest

import run

EXPECTED = {
    "sec": {f"SEC{i:02d}" for i in range(1, 11)},
    "deploy": {f"DEP{i:02d}" for i in range(1, 8)}
    | {f"DATA{i:02d}" for i in range(1, 4)},
    "dr": {"OPS01", "OPS02"},
}

# stage.Stage.probe() knows these; `host` is handled by run.runtime_gaps.
KNOWN_NEEDS = {
    "go", "docker", "compose", "openssl", "registry", "pg", "broker",
    "buildexecd", "deployer", "notifier", "templates", "host_files",
    "app_image", "student_app", "github", "github_app", "ops_release",
    "caddy", "entry", "alerthook", "agentkit", "gitleaks", "age", "scripts",
    "agent_source", "root", "host",
}


class CaseInventoryTest(unittest.TestCase):
    def test_suites_cover_the_matrix(self):
        for suite, expected in EXPECTED.items():
            got = {m.CASE["id"] for m in run.discover(suite)}
            self.assertEqual(got, expected, f"{suite} catalogue drifted")

    def test_execution_order_is_explicit_and_data01_is_last(self):
        deploy = [m.CASE["id"] for m in run.discover("deploy")]
        self.assertEqual(deploy[-1], "DATA01",
                         "DATA01 changes applied_schema_version; it must run last")
        orders = [m.CASE.get("order", 1000) for m in run.discover("deploy")]
        self.assertEqual(orders, sorted(orders))

    def test_every_need_token_is_probed(self):
        for suite in EXPECTED:
            for module in run.discover(suite):
                unknown = set(module.CASE.get("needs", [])) - KNOWN_NEEDS
                self.assertFalse(
                    unknown,
                    f"{module.CASE['id']} declares unprobed needs {sorted(unknown)}")


if __name__ == "__main__":
    unittest.main()
