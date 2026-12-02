"""DEP06 幂等验收的离线回归测试。"""

from __future__ import annotations

import importlib.util
import sys
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest import mock

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
SPEC = importlib.util.spec_from_file_location(
    "dep06_idempotent_apply", HERE / "cases" / "dep06_idempotent_apply.py")
dep06 = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(dep06)


class Dep06EvidenceTest(unittest.TestCase):
    def _run_case(self, started_at, source_shas=None):
        """started_at 传字符串时前后一致；传 (before, after) 元组可模拟容器被重建。"""
        checks = []

        class Result:
            case_id = "DEP06"

            def require(self, name, ok, *args):
                checks.append((name, ok))

        scenario = mock.Mock()
        scenario.active_slot.side_effect = ["blue", "blue"]
        scenario.apply.side_effect = [
            SimpleNamespace(exit_code=0, combined=lambda: ""),
            SimpleNamespace(exit_code=0, combined=lambda: "ALREADY_APPLIED"),
        ]
        if source_shas is None:
            scenario.external_source_sha.return_value = "abc123"
        else:
            scenario.external_source_sha.side_effect = source_shas
        ctx = SimpleNamespace(
            scenario=scenario,
            cfg=SimpleNamespace(slot_ports={"blue": 28080, "green": 28081}),
            factory=SimpleNamespace(mint=mock.Mock(return_value={})),
            res=Result(),
        )
        if isinstance(started_at, tuple):
            started_at_mock = mock.Mock(side_effect=list(started_at))
        else:
            started_at_mock = mock.Mock(return_value=started_at)
        with mock.patch.object(dep06, "container_for_port",
                               return_value="acc-blue-app-1") as by_port, \
                mock.patch.object(dep06, "container_started_at",
                                  started_at_mock) as inspect:
            dep06.run_case(ctx)
        self.assertEqual(by_port.call_args_list[0].args[0], 28080)
        self.assertEqual(inspect.call_args_list[0].args[0], "acc-blue-app-1")
        return dict(checks)

    def test_empty_started_at_fails_closed(self):
        checks = self._run_case("")
        self.assertFalse(checks["dep06.container_untouched"])

    def test_stable_started_at_passes(self):
        checks = self._run_case("2026-11-27T00:00:00Z")
        self.assertTrue(checks["dep06.container_untouched"])
        self.assertTrue(checks["dep06.source_sha_unchanged"])

    def test_changed_started_at_fails(self):
        checks = self._run_case(
            ("2026-12-02T09:06:58Z", "2026-12-02T09:20:00Z"))
        self.assertFalse(checks["dep06.container_untouched"])

    def test_changed_source_sha_fails(self):
        checks = self._run_case(
            "2026-11-27T00:00:00Z", source_shas=["abc123", "def456"])
        self.assertFalse(checks["dep06.source_sha_unchanged"])


if __name__ == "__main__":
    unittest.main()
