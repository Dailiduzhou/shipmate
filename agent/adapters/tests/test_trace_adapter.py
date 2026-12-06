"""agent.adapters.trace_adapter 单元测试：规范 JSON Lines、脱敏、确定性与私有文件权限。"""

from __future__ import annotations

import json
import stat
import tempfile
import unittest
from pathlib import Path

from agent.adapters.redact import Redactor
from agent.adapters.trace_adapter import TraceAdapter


class TraceAdapterTest(unittest.TestCase):
    def setUp(self):
        self._dir = tempfile.TemporaryDirectory()
        self.addCleanup(self._dir.cleanup)
        self.root = Path(self._dir.name)

    def _open(self, name="trace.jsonl", **options):
        adapter = TraceAdapter(self.root / name, **options)
        self.addCleanup(adapter.close)
        return adapter

    def test_writes_canonical_json_lines_without_timestamps(self):
        adapter = self._open()

        adapter({"node": "propose", "snapshot_id": "b" * 64, "diff_bytes": 7})
        adapter({"node": "analyze", "nested": {"b": 1, "a": [1, 2]}})
        adapter({"node": "finalize", "sandbox_destroyed": False, "detail": None})

        lines = adapter.path.read_text(encoding="utf-8").splitlines()
        self.assertEqual(lines[0],
                         '{"diff_bytes":7,"node":"propose","snapshot_id":"' + "b" * 64 + '"}')
        self.assertEqual(lines[1], '{"nested":{"a":[1,2],"b":1},"node":"analyze"}')
        self.assertEqual(lines[2], '{"detail":null,"node":"finalize","sandbox_destroyed":false}')
        self.assertEqual(adapter.events, 3)

    def test_redacts_credential_shapes_and_registered_canaries(self):
        adapter = self._open(canary_samples=("CANARY-9f3a2b1c",))

        adapter({"node": "ci_read", "diagnostics": "AKIAABCDEFGHIJKLMNOP CANARY-9f3a2b1c"})
        adapter({"node": "sandbox_build", "summary": "\x1b[31mred\x1b[0m"})
        adapter({"node": "tool", "body": {"inner": ["postgres://app_rw:s3cr3tpass@db:5432/app"]}})

        text = adapter.path.read_text(encoding="utf-8")
        self.assertNotIn("CANARY-9f3a2b1c", text)
        self.assertNotIn("AKIAABCDEFGHIJKLMNOP", text)
        self.assertNotIn("s3cr3tpass", text)
        self.assertNotIn("\x1b", text)
        self.assertIn("<redacted:canary>", text)
        self.assertIn("<redacted:aws-ak>", text)
        self.assertIn("<redacted:dsn>", text)
        self.assertEqual(Redactor(("CANARY-9f3a2b1c",)).scan_hits(text), [])

    def test_same_events_produce_identical_bytes_in_separate_files(self):
        events = [{"node": "finalize", "termination": "success"},
                  {"node": "a", "v": "中文"}, {"n": 3.5, "flag": True, "none": None}]
        first = self._open("first.jsonl")
        second = self._open("second.jsonl", canary_samples=("unrelated-canary",))
        for event in events:
            first(dict(event))
            second(dict(event))

        self.assertEqual(first.path.read_bytes(), second.path.read_bytes())
        self.assertEqual(len(second.path.read_bytes().splitlines()), 3)

    def test_file_is_private_and_appends_across_instances(self):
        path = self.root / "deep" / "dir" / "trace.jsonl"
        first = TraceAdapter(path)
        first({"node": "one"})
        first.close()
        second = TraceAdapter(path)
        second({"node": "two"})
        second.close()

        self.assertEqual([json.loads(line)["node"] for line in path.read_text().splitlines()],
                         ["one", "two"])
        self.assertEqual(stat.S_IMODE(path.stat().st_mode), 0o600)


if __name__ == "__main__":
    unittest.main()
