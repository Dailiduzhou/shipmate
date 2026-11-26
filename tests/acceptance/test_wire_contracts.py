"""Offline contract tests for the acceptance client and the release handoff."""
from __future__ import annotations

import json
import re
import shutil
import socketserver
import subprocess
import tempfile
import threading
import unittest
from http.server import BaseHTTPRequestHandler
from pathlib import Path
from types import SimpleNamespace
from unittest import mock

import run
from harness.buildexec_client import BuildexecdClient
from harness.report import CaseFailure

ROOT = Path(__file__).resolve().parents[2]


class BuildexecdWireTest(unittest.TestCase):
    def test_unix_http_and_nested_job_result(self):
        seen = []

        class Handler(BaseHTTPRequestHandler):
            def do_GET(self):
                seen.append((self.path, self.headers.get("Authorization")))
                raw = b'{"job":{"status":"failed"},"result":{"err_code":"ERR_BUILD_FAILED"}}'
                self.send_response(200)
                self.send_header("Content-Length", str(len(raw)))
                self.end_headers()
                self.wfile.write(raw)

            def log_message(self, *_):
                pass

        with tempfile.TemporaryDirectory() as d:
            path = str(Path(d) / "bx.sock")
            with socketserver.UnixStreamServer(path, Handler) as server:
                server.timeout = 5
                t = threading.Thread(target=server.handle_request)
                t.start()
                try:
                    cfg = SimpleNamespace(buildexecd=SimpleNamespace(socket_path=path, session_id="fixture"))
                    client = BuildexecdClient(cfg, token="test-only")
                    result = client.wait_job("fixture-job", case_id="sample", timeout=5)
                    self.assertEqual(result.json["result"]["err_code"], "ERR_BUILD_FAILED")
                finally:
                    t.join(timeout=6)
        self.assertEqual(seen, [("/v1/builds/fixture-job", "Bearer test-only")])

    def test_legacy_flat_job_is_a_failure_not_an_env_skip(self):
        cfg = SimpleNamespace(buildexecd=SimpleNamespace(session_id="fixture"))
        client = BuildexecdClient(cfg, token="test-only")
        with mock.patch.object(client, "job_status", return_value=SimpleNamespace(status=200, json={"state": "failed"}, error="")):
            with self.assertRaisesRegex(CaseFailure, "job.status"):
                client.wait_job("fixture-job", case_id="sample", timeout=5)

    def test_duplicate_case_ids_refuse_discovery(self):
        with tempfile.TemporaryDirectory() as d:
            root = Path(d)
            cases = root / "cases"
            cases.mkdir()
            for name in ("one.py", "two.py"):
                (cases / name).touch()
            module = SimpleNamespace(CASE={"suite": "sec", "id": "SEC91"}, run_case=lambda _: None)
            with mock.patch.object(run, "HERE", root), mock.patch.object(run.importlib, "import_module", return_value=module):
                with self.assertRaisesRegex(SystemExit, "duplicate case ID SEC91"):
                    run.discover("sec")


class ReleaseWireTest(unittest.TestCase):
    def setUp(self):
        self.app = (ROOT / "student-app/.github/workflows/image-publish.yaml").read_text()
        self.ops = (ROOT / "student-ops/.github/workflows/release.yaml").read_text()

    def test_producer_consumer_bind_the_same_workflow_artifact_and_job(self):
        artifact = re.search(r"^ +name: (\S+)\n +path: candidate\.json$", self.app, re.MULTILINE)[1]
        self.assertIn(f'.name == "{artifact}"', self.ops)
        self.assertIn('".github/workflows/image-publish.yaml"', self.ops)
        self.assertIn('artifact-ids: ${{ needs.main-verify-build.outputs.artifact_id }}', self.app)
        self.assertIn('merge-multiple: true\n          path: .', self.app)
        self.assertRegex(self.ops, r"approve-production:\n +name: approve-production\n")
        self.assertRegex(self.ops, r"permissions:\n +actions: read\n +contents: write\n")

    @unittest.skipUnless(shutil.which("jq"), "jq used by the GitHub runner is unavailable")
    def test_candidate_jq_reads_build_metadata(self):
        m = re.search(r"^ +jq ([^\n]*?)--arg image \"\$image\" '(.*?)' meta\.json > candidate\.json", self.app, re.DOTALL | re.MULTILINE)
        self.assertIsNotNone(m)
        args, expr = m.groups()
        src = dict(source_repository_id="17", source_sha="a" * 40,
                   build_run_id="21", migrations_sha256="b" * 64,
                   highest_migration_version=2)
        image = "ghcr.io/example/student-app@sha256:" + "c" * 64
        with tempfile.TemporaryDirectory() as d:
            path = Path(d) / "meta.json"
            path.write_text(json.dumps(src))
            body = subprocess.check_output(["jq", *args.split(), "--arg", "image", image, expr, path], text=True)
        candidate = json.loads(body)
        self.assertEqual(candidate["image"], image)
        for name, value in src.items():
            self.assertEqual(candidate[name], value)
