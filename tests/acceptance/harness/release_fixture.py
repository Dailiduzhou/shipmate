"""Minimal GitHub Releases / Actions fixture for SEC09/SEC10 negative flows.

The Deployer's manifest source and verifier are wired to GitHub
(`STUDENT_DEPLOYER_GITHUB_API`). SEC09/SEC10 must be able to feed forged or
replayed manifests *through the real pull path* without touching the real
student-ops repo. This in-process HTTP fixture implements exactly the
endpoints `internal/releaseauth` consumes:

    GET /repositories/{id}                        -> {"id", "full_name"}
    GET /repos/{owner}/{repo}/actions/runs/{id}   -> WorkflowRun
    GET /repos/{owner}/{repo}/actions/runs/{id}/attempts/{n}/jobs -> Jobs
    GET /repos/{owner}/{repo}/contents/{dir}?ref=... -> [{name, download_url}]
    GET /repos/{owner}/{repo}/releases?page=&per_page= -> [Release]
    GET <asset url> (optionally If-None-Match)    -> manifest bytes / 304

The fixture is stage-owned test material only; it never carries real tokens.
"""

from __future__ import annotations

import functools
import hashlib
import json
import threading
import time
from http.server import BaseHTTPRequestHandler, HTTPServer
from typing import Optional
from urllib.parse import parse_qs, urlparse


class ReleaseFixture:
    def __init__(self, owner: str = "shipmate-fixture", repo: str = "student-ops",
                 ops_repo_id: int = 424242, workflow_id: int = 7,
                 attempt: int = 1, head_branch: str = "main", port: int = 17871):
        self.owner = owner
        self.repo = repo
        self.ops_repo_id = ops_repo_id
        self.workflow_id = workflow_id
        self.attempt = attempt
        self.head_branch = head_branch
        self.valid_run_ids: set[int] = {1001}   # approval runs the fixture will vouch for
        self.runs: dict[int, dict] = {}         # run_id -> WorkflowRun payload (fixture mode)
        self.approve_success: bool = True       # conclusion of approve-production job
        self.releases: list[dict] = []          # oldest -> newest
        self.assets: dict[str, tuple[bytes, str]] = {}  # url -> (body, etag)
        self.prod_records: dict[str, dict] = {}  # ref -> prod record dict
        self.ops_commit: str = "f" * 40
        self.port = port          # 0 = 由内核分配（离线单测避免与在跑的套件抢端口）
        self._bound_port: Optional[int] = None
        self._server: Optional[HTTPServer] = None
        self._lock = threading.Lock()

    # ------------------------------------------------------------------
    def register_release(self, manifest: dict, *, tag: str = "") -> None:
        body = json.dumps(manifest).encode("utf-8")
        asset_id = 1000 + len(self.releases)
        with self._lock:
            release = {
                "id": 5000 + len(self.releases),
                "name": tag or f"fixture-release-{manifest.get('release_id')}",
                "assets": [{
                    "id": asset_id,
                    "name": "manifest.json",
                    "url": self._asset_url(asset_id),
                    "browser_download_url": self._asset_url(asset_id),
                }],
            }
            self.releases.append(release)
            self.assets[self._asset_path(asset_id)] = (
                body, hashlib.sha256(body).hexdigest())

    def register_run(self, run_id: int, *, run_number: int, head_sha: str,
                     attempt: int = 1, workflow_id: Optional[int] = None,
                     event: str = "push", head_branch: str = "main",
                     status: str = "completed", conclusion: str = "success") -> None:
        """Publish one Workflow Run.

        `internal/releaseauth.Verifier.verifyApprovalChain` requires the run
        number to equal `manifest.generation`, the run's `head_sha` to equal
        `manifest.ops_commit`, and the owning repository/workflow to match the
        host policy — so every fixture-mode release registers its own run here
        instead of relying on the single legacy 1001/run_number=1 shape.
        """
        with self._lock:
            self.valid_run_ids.add(int(run_id))
            self.runs[int(run_id)] = {
                "id": int(run_id),
                "status": status,
                "conclusion": conclusion,
                "head_sha": head_sha,
                "head_branch": head_branch,
                "workflow_id": int(workflow_id if workflow_id is not None
                                   else self.workflow_id),
                "run_attempt": attempt,
                "run_number": int(run_number),
                "event": event,
                "repository": {"id": self.ops_repo_id},
            }

    def register_prod_record(self, ref: str, prod: dict) -> None:
        with self._lock:
            self.prod_records[ref] = prod
            self.ops_commit = ref[0:40] if len(ref) >= 40 else self.ops_commit

    def _asset_path(self, asset_id: int) -> str:
        return f"/fixture-assets/{asset_id}/manifest.json"

    def _asset_url(self, asset_id: int) -> str:
        # internal/releaseauth.DownloadReleaseAsset requires the REST API asset
        # URL to share the configured API origin; a relative URL would make
        # http.NewRequest fail with "missing protocol scheme" and turn every
        # fixture verdict into a transport rejection instead of a policy one.
        return self.base_url() + self._asset_path(asset_id)

    # ------------------------------------------------------------------
    def start(self) -> str:
        if self._server is not None:
            return self.base_url()
        self._server = _ReusableHTTPServer(
            ("127.0.0.1", self.port),
            functools.partial(_fixture_handler, self))
        self._bound_port = int(self._server.server_address[1])
        threading.Thread(target=self._server.serve_forever, daemon=True).start()
        return self.base_url()

    def stop(self) -> None:
        if self._server is not None:
            self._server.shutdown()
            self._server.server_close()
            self._server = None
            self._bound_port = None

    def base_url(self) -> str:
        """资产 URL 在注册时就要固化，因此 `base_url()` 会按需启动服务：
        port=0 时端口由内核分配，只有真正 listen 之后才能确定。"""
        if self._bound_port is None:
            self.start()
        return f"http://127.0.0.1:{self._bound_port}"


class _ReusableHTTPServer(HTTPServer):
    allow_reuse_address = True


class _fixture_handler(BaseHTTPRequestHandler):
    fixture: "ReleaseFixture"

    def __init__(self, fixture: "ReleaseFixture", *args, **kwargs):
        self.fixture = fixture
        super().__init__(*args, **kwargs)

    def log_message(self, *args) -> None:
        pass

    def _send(self, status: int, payload, headers: Optional[dict] = None,
              raw: Optional[bytes] = None):
        headers = headers or {}
        self.send_response(status)
        if raw is not None:
            self.send_header("Content-Type", "application/octet-stream")
        elif status != 304:
            self.send_header("Content-Type", "application/json")
        for k, v in headers.items():
            if k != "Content-Type":
                self.send_header(k, v)
        self.end_headers()
        if status == 304:
            return
        if raw is not None:
            self.wfile.write(raw)
        else:
            self.wfile.write(json.dumps(payload).encode("utf-8"))

    def do_GET(self) -> None:  # noqa: N802 - http.server contract
        f = self.fixture
        parsed = urlparse(self.path)
        path = parsed.path
        query = parse_qs(parsed.query)
        try:
            if path.startswith("/fixture-assets/"):
                self._serve_asset(path)
                return
            if path == f"/repositories/{f.ops_repo_id}":
                self._send(200, {"id": f.ops_repo_id,
                                 "full_name": f"{f.owner}/{f.repo}",
                                 "name": f.repo})
                return
            seg = path.strip("/").split("/")
            if (len(seg) >= 3 and seg[0] == "repos" and seg[1] == f.owner
                    and seg[2] == f.repo):
                self._serve_repo(seg, query)
                return
            self._send(404, {"message": "fixture: not found", "path": path})
        except BrokenPipeError:
            pass

    def _serve_asset(self, path: str) -> None:
        f = self.fixture
        body, etag = f.assets.get(path, (None, ""))
        if body is None:
            self._send(404, {"message": "asset not found"})
            return
        if self.headers.get("If-None-Match") == etag:
            self._send(304, None, headers={"ETag": etag})
            return
        self._send(200, None, headers={"ETag": etag}, raw=body)

    def _serve_repo(self, seg: list[str], query: dict) -> None:
        f = self.fixture
        # /repos/{owner}/{repo}/actions/runs/{id}
        if len(seg) >= 5 and seg[3] == "actions" and seg[4] == "runs":
            run_id = int(seg[5])
            if len(seg) >= 9 and seg[6] == "attempts" and seg[8] == "jobs":
                approve = "success" if f.approve_success else "failure"
                self._send(200, {"total_count": 2, "jobs": [{
                    "name": "approve-production", "status": "completed",
                    "conclusion": approve, "run_attempt": f.attempt,
                }, {"name": "ci", "status": "completed",
                    "conclusion": "success", "run_attempt": f.attempt}]})
                return
            if run_id not in f.valid_run_ids:
                self._send(404, {"message": "Not Found"})
                return
            recorded = f.runs.get(run_id)
            if recorded is not None:
                self._send(200, recorded)
                return
            self._send(200, {
                "id": run_id,
                "status": "completed",
                "conclusion": "success",
                "head_sha": f.ops_commit,
                "head_branch": f.head_branch,
                "workflow_id": f.workflow_id,
                "run_attempt": f.attempt,
                "run_number": 1,
                "event": "push",
                "repository": {"id": f.ops_repo_id},
            })
            return
        # /repos/{owner}/{repo}/contents/{dir}?ref=...
        if len(seg) >= 5 and seg[3] == "contents":
            ref = query.get("ref", [None])[0]
            prod = f.prod_records.get(ref)
            if prod is None and f.prod_records:
                prod = next(iter(f.prod_records.values()))
            entries = []
            if prod is not None:
                entries.append({
                    "type": "file", "name": "prod.json", "path": "requests/prod.json",
                    "sha": "e" * 40, "size": len(json.dumps(prod)),
                    "url": f.base_url() + "/repos/fixture/contents/requests/prod.json",
                    "download_url": f.base_url() + f"/fixture-assets/prod/{ref or 'x'}.json",
                })
                f.assets.setdefault(f"/fixture-assets/prod/{ref or 'x'}.json",
                                    (json.dumps(prod).encode(), "prod-etag"))
            self._send(200, entries)
            return
        # /repos/{owner}/{repo}/releases?page=&per_page=
        if len(seg) >= 4 and seg[3] == "releases":
            page = max(1, int(query.get("page", ["1"])[0]))
            per_page = max(1, int(query.get("per_page", ["50"])[0]))
            rels = list(reversed(f.releases))  # newest first
            start = (page - 1) * per_page
            chosen = rels[start:start + per_page]
            self._send(200, chosen)
            return
        self._send(404, {"message": "fixture: unknown repo path", "path": "/".join(seg)})


def make_release_fixture(ops_repo_id: int = 424242, workflow_id: int = 7,
                         port: int = 17871) -> ReleaseFixture:
    return ReleaseFixture(ops_repo_id=ops_repo_id, workflow_id=workflow_id, port=port)
