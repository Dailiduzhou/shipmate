"""Black-box checks for the offline migration policy CLI."""

import json
from pathlib import Path
import subprocess
import sys
from tempfile import TemporaryDirectory
import unittest


ROOT = Path(__file__).resolve().parents[2]
LINT = ROOT / "scripts" / "migration-lint.py"
APP_LINT = ROOT / "student-app" / "scripts" / "migration-lint.py"
INIT = "CREATE TABLE tasks (id bigint PRIMARY KEY);\n"


class MigrationLintAcceptance(unittest.TestCase):
    def setUp(self):
        temp = TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.base = Path(temp.name) / "base"
        self.candidate = Path(temp.name) / "candidate"
        for directory in (self.base, self.candidate):
            directory.mkdir()
            (directory / "0001_init.up.sql").write_text(INIT, encoding="utf-8")

    def run_gate(self, *args, script=LINT):
        return subprocess.run(
            [sys.executable, "-B", str(script), *map(str, args)],
            capture_output=True, text=True, timeout=10, check=False,
        )

    def test_append_only_expansion(self):
        sql = "ALTER TABLE tasks ADD COLUMN priority integer NOT NULL DEFAULT 0;"
        (self.candidate / "0002_priority.up.sql").write_text(sql, encoding="utf-8")
        result = self.run_gate(self.base, self.candidate)
        self.assertEqual(result.returncode, 0, result.stderr)
        evidence = json.loads(result.stdout)
        self.assertIs(evidence["ok"], True)
        self.assertEqual(evidence["violations"], [])

    def test_destructive_migration_rejected(self):
        sql = "ALTER TABLE tasks DROP COLUMN id;"
        (self.candidate / "0002_drop_id.up.sql").write_text(sql, encoding="utf-8")
        result = self.run_gate("--base", self.base, "--head", self.candidate)
        self.assertEqual(result.returncode, 1, result.stderr)
        evidence = json.loads(result.stdout)
        self.assertIs(evidence["ok"], False)
        self.assertIn("sql_destructive:drop", {row["rule"] for row in evidence["violations"]})

    def test_drop_action_agrees_across_repositories(self):
        new_migration = self.candidate / "0002_expand.up.sql"
        for sql, code in (
            ('ALTER TABLE IF EXISTS ONLY "public"."tasks" ADD COLUMN note text, DROP id;', 1),
            ('ALTER TABLE tasks ADD COLUMN note text DEFAULT \'DROP COLUMN id\';', 0),
        ):
            with self.subTest(sql=sql):
                new_migration.write_text(sql, encoding="utf-8")
                core = self.run_gate(self.base, self.candidate)
                app = self.run_gate("--baseline", self.base, "--candidate", self.candidate, script=APP_LINT)
                self.assertEqual(core.returncode, code, core.stdout + core.stderr)
                self.assertEqual(app.returncode, code, app.stdout + app.stderr)
                if code:
                    self.assertIn("sql_destructive:drop", core.stdout)
                    self.assertIn("ERR_SQL_DROP", app.stderr)

    def test_changed_history_rejected(self):
        (self.candidate / "0001_init.up.sql").write_text(INIT + "-- Changed\n", encoding="utf-8")
        result = self.run_gate(self.base, self.candidate)
        self.assertEqual(result.returncode, 1, result.stderr)
        evidence = json.loads(result.stdout)
        self.assertIn("history_immutable", {row["rule"] for row in evidence["violations"]})

    def test_argument_error_is_distinct_from_policy_rejection(self):
        result = self.run_gate(self.base, "--head", self.candidate)
        self.assertEqual(result.returncode, 2, result.stderr)
        self.assertEqual(result.stdout, "")


if __name__ == "__main__":
    unittest.main()
