"""真实 GitHub release harness 的离线回归（本地 HTTP fixture，不访问 GitHub）。"""

from __future__ import annotations

import importlib.util
import json
import sys
import tempfile
import threading
import unittest
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path
from unittest import mock

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))

from harness import mclient  # noqa: E402
from harness.config import Config  # noqa: E402
from harness.gh import GithubClient  # noqa: E402
from harness.release import ReleaseFactory  # noqa: E402
from harness.report import CaseFailure, EnvNotProvisioned  # noqa: E402
from cases.sec04_pr_context_zero_secrets import _await_pr_run  # noqa: E402


def wire(payload):
    return mclient.Wire(ok=True, status=200, body=json.dumps(payload), json=payload)


class FakeGH:
    def __init__(self, responses):
        self.responses = list(responses)
        self.calls = []

    def rest(self, method, path, body=None, token=None, raw_accept=None, **kwargs):
        self.calls.append({"method": method, "path": path, "body": body,
                           "token": token, "raw_accept": raw_accept})
        return wire(self.responses.pop(0))


def factory_for(fake):
    cfg = Config()
    cfg.github.ops_repo = "acme/ops"
    cfg.github.base_branch = "main"
    cfg.github.release_workflow_id = "7"
    cfg.github.ops_token = "ops-token"
    cfg.github.approver_token = "approver-token"
    factory = ReleaseFactory.__new__(ReleaseFactory)
    factory.cfg = cfg
    factory.gh = fake
    return factory


class ReleaseGithubTest(unittest.TestCase):
    def test_sec04_run_requires_exact_successful_probe_run(self):
        ctx = mock.Mock()
        ctx.res.case_id = "SEC04"
        ctx.cfg = Config()
        failed = FakeGH([{"workflow_runs": [
            {"id": 1, "head_sha": "other", "event": "pull_request",
             "path": ".github/workflows/ci.yaml", "status": "completed", "conclusion": "success"},
            {"id": 2, "head_sha": "probe", "event": "pull_request",
             "path": ".github/workflows/ci.yaml", "status": "completed", "conclusion": "failure"},
        ]}])
        with self.assertRaises(CaseFailure):
            _await_pr_run(ctx, failed, "acme/app", "branch", "probe", timeout_s=1)
        succeeded = FakeGH([{"workflow_runs": [
            {"id": 3, "head_sha": "probe", "event": "pull_request",
             "path": ".github/workflows/ci.yaml", "status": "completed", "conclusion": "success"},
        ]}])
        self.assertEqual(_await_pr_run(ctx, succeeded, "acme/app", "branch", "probe", timeout_s=1), 3)

    def test_none_fixture_tracks_committed_schema_across_traffic_rollback(self):
        with tempfile.TemporaryDirectory() as tmp:
            factory = factory_for(FakeGH([]))
            cfg = factory.cfg
            cfg.github.release_mode = "fixture"
            cfg.stage_dir = cfg.deployer.state_dir = Path(tmp)
            registry = cfg.stage_dir / "manifests" / "release-requests.json"
            registry.parent.mkdir()
            base = {"migration_mode": "none", "migration_target_version": 2,
                    "image": "base", "migrations_sha256": "old", "config_revision": "fault"}
            expanded = {"migration_mode": "expand", "migration_target_version": 3,
                        "image": "next", "migrations_sha256": "new", "config_revision": "normal"}
            registry.write_text(json.dumps({"scenarios": {
                "fault-write": base, "expand-volume": expanded}}))
            ledger = cfg.stage_dir / "state.json"
            ledger.write_text('{"applied_schema_version": 2}')
            self.assertEqual(factory._prod_for("fault-write"), base)
            ledger.write_text('{"applied_schema_version": 3}')
            self.assertEqual(factory._prod_for("fault-write"),
                             {**expanded, "migration_mode": "none", "config_revision": "fault"})
            ledger.write_text('{"applied_schema_version": 4}')
            with self.assertRaises(EnvNotProvisioned):
                factory._prod_for("fault-write")

    def test_github_mode_uses_real_candidate_and_rejects_unknown_expand(self):
        candidate = {
            "app_id": "student-app", "source_sha": "a" * 40, "build_run_id": "123",
            "image": "ghcr.io/shipmatedev/student-app@sha256:" + "b" * 64,
            "migrations_sha256": "c" * 64, "highest_migration_version": 2,
        }
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "candidate.json"
            path.write_text(json.dumps(candidate))
            factory = factory_for(FakeGH([]))
            factory._seed = None
            factory.cfg.github.release_mode = "github"
            factory.cfg.github.app_repo = "acme/app"
            factory.cfg.github.app_token = "app-token"
            factory.cfg.github.candidate_file = path
            request = factory._prod_for("baseline-init")
            self.assertEqual(request["source_sha"], candidate["source_sha"])
            self.assertEqual(request["build_run_id"], "123")
            self.assertEqual(request["image"], candidate["image"])
            self.assertEqual(request["migration_mode"], "expand")
            spec = importlib.util.spec_from_file_location(
                "validate_prod", HERE.parents[1] / "student-ops/policies/validate-prod-request.py")
            validator = importlib.util.module_from_spec(spec)
            spec.loader.exec_module(validator)
            policy = json.loads((HERE.parents[1] / "student-ops/policies/host-policy.json").read_text())
            self.assertEqual(validator.validate(request, policy), [])
            with self.assertRaises(EnvNotProvisioned):
                factory._prod_for("expand-volume")

    def test_commit_prod_writes_blob_tree_commit_and_branch_with_ops_token(self):
        fake = FakeGH([
            {"object": {"sha": "base"}}, {"tree": {"sha": "base-tree"}},
            {"sha": "blob"}, {"sha": "tree"}, {"sha": "commit"}, {"ref": "refs/heads/b"},
        ])
        factory = factory_for(fake)
        result = factory._commit_prod("b", {"app_id": "student-app"})

        self.assertEqual(result["head_sha"], "commit")
        self.assertEqual([c["path"] for c in fake.calls], [
            "/repos/acme/ops/git/ref/heads/main",
            "/repos/acme/ops/git/commits/base",
            "/repos/acme/ops/git/blobs",
            "/repos/acme/ops/git/trees",
            "/repos/acme/ops/git/commits",
            "/repos/acme/ops/git/refs",
        ])
        self.assertEqual(json.loads(fake.calls[2]["body"]["content"]),
                         {"app_id": "student-app"})
        self.assertEqual(fake.calls[3]["body"]["base_tree"], "base-tree")
        self.assertEqual(fake.calls[3]["body"]["tree"][0]["path"], "requests/prod.json")
        self.assertTrue(all(c["token"] == "ops-token" for c in fake.calls))

    def test_pr_requires_independent_review_and_returns_merge_response_sha(self):
        fake = FakeGH([
            {"number": 3}, {"id": 9}, {"merged": True, "sha": "squash"},
        ])
        factory = factory_for(fake)
        result = factory._open_merge_pr("acceptance/x", {})

        self.assertEqual(result["merge_commit_sha"], "squash")
        self.assertEqual(fake.calls[1]["path"], "/repos/acme/ops/pulls/3/reviews")
        self.assertEqual(fake.calls[1]["body"]["event"], "APPROVE")
        self.assertEqual(fake.calls[1]["token"], "approver-token")
        self.assertEqual(fake.calls[2]["token"], "ops-token")
        self.assertEqual(fake.calls[2]["method"], "PUT")

    def test_github_mode_requires_approver_before_remote_writes(self):
        fake = FakeGH([])
        factory = factory_for(fake)
        factory.cfg.github.release_mode = "github"
        factory.cfg.github.app_repo = "acme/app"
        factory.cfg.github.app_token = "app-token"
        factory.cfg.github.approver_token = ""
        with self.assertRaises(EnvNotProvisioned):
            _ = factory.mode
        self.assertEqual(fake.calls, [])

    def test_waiting_run_uses_pending_deployment_approval(self):
        run_waiting = {"workflow_runs": [{"id": 11, "workflow_id": 7,
                                          "head_sha": "merge", "status": "waiting"}]}
        run_success = {"workflow_runs": [{"id": 11, "workflow_id": 7,
                                          "head_sha": "merge", "status": "completed",
                                          "conclusion": "success"}]}
        fake = FakeGH([run_waiting, [{"environment": {"id": 5}}], [], run_success])
        factory = factory_for(fake)
        with mock.patch("harness.release.time.sleep", return_value=None):
            run_id = factory._await_release_run("merge", timeout=1)

        self.assertEqual(run_id, "11")
        approval = fake.calls[2]
        self.assertEqual(approval["path"], "/repos/acme/ops/actions/runs/11/pending_deployments")
        self.assertEqual(approval["body"]["environment_ids"], [5])
        self.assertEqual(approval["body"]["state"], "approved")
        self.assertEqual(approval["token"], "approver-token")

    def test_broker_archive_uses_evidence_payload_keyword(self):
        ev = mock.Mock()
        client = mclient.BrokerClient(Config(), ev)
        client._archive("SEC01", "probe", mclient.Wire(ok=True, status=200, body="{}", json={}))
        self.assertNotIn("request", ev.capture_raw_wire.call_args.kwargs)
        self.assertIn("payload", ev.capture_raw_wire.call_args.kwargs)

    def test_rest_uses_evidence_payload_keyword(self):
        cfg = Config()
        cfg.github.app_token = "fixture-token"
        ev = mock.Mock()
        client = GithubClient(cfg, ev)
        response = mclient.Wire(ok=True, status=200, body="{}", json={})
        with mock.patch("harness.gh._http_json", return_value=response):
            client.rest("GET", "/repos/acme/app", case_id="SEC02", evidence_name="repo")
        self.assertNotIn("request", ev.capture_raw_wire.call_args.kwargs)
        self.assertIn("payload", ev.capture_raw_wire.call_args.kwargs)

    def test_installation_token_request_has_github_headers(self):
        cfg = Config()
        cfg.github.app_id = "1"
        cfg.github.app_key_path = Path("unused.pem")
        cfg.github.installation_id = "2"
        client = GithubClient(cfg)
        response = mclient.Wire(ok=True, status=201,
                                body=json.dumps({"token": "t", "expires_at": "2099-01-01T00:00:00Z"}),
                                json={"token": "t", "expires_at": "2099-01-01T00:00:00Z"})
        with mock.patch("harness.gh._mint_app_jwt", return_value="jwt"), \
                mock.patch("harness.gh.mclient.http_post", return_value=response) as post:
            self.assertEqual(client.app_installation_token(), "t")
        headers = post.call_args.kwargs["headers"]
        self.assertEqual(headers["User-Agent"], "shipmate-acceptance")
        self.assertEqual(headers["X-GitHub-Api-Version"], "2022-11-28")

    def test_http_client_preserves_query_and_strips_redirect_authorization(self):
        seen = []

        class Handler(BaseHTTPRequestHandler):
            def do_GET(self):
                seen.append((self.path, self.headers.get("Authorization")))
                if self.path.startswith("/asset"):
                    self.send_response(302)
                    self.send_header("Location", f"http://localhost:{self.server.server_port}/download")
                    self.end_headers()
                    return
                payload = json.dumps({"path": self.path}).encode()
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(payload)))
                self.end_headers()
                self.wfile.write(payload)

            def log_message(self, *args):
                pass

        server = HTTPServer(("127.0.0.1", 0), Handler)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            cfg = Config()
            cfg.github.api_url = f"http://127.0.0.1:{server.server_port}"
            cfg.github.app_token = "fixture-token"
            client = GithubClient(cfg)
            queried = client.rest("GET", "/repos/acme/ops/actions/runs?head_sha=abc")
            downloaded = client.rest("GET", f"{cfg.github.api_url}/asset")
        finally:
            server.shutdown()
            server.server_close()
            thread.join(timeout=5)

        self.assertTrue(queried.ok)
        self.assertEqual(queried.json["path"], "/repos/acme/ops/actions/runs?head_sha=abc")
        self.assertTrue(downloaded.ok)
        self.assertEqual(seen[0][1], "Bearer fixture-token")
        self.assertEqual(seen[1][1], "Bearer fixture-token")
        self.assertIsNone(seen[2][1])


if __name__ == "__main__":
    unittest.main()
