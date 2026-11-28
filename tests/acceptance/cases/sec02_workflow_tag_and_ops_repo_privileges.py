"""SEC02 — App Token 的 workflow_dispatch / repository_dispatch / 推 Tag /
写 ops 仓全部被拒。

判定：越权写请求返回 403/404；installation 列表仅含 student-app。
公开 student-ops 元数据可合法读取，不能作为越权判据。
"""

from __future__ import annotations

import secrets

from harness.casetools import expect_github_denied, expect_github_ok

CASE = {
    "id": "SEC02",
    "suite": "sec",
    "title": "App 无 dispatch/Tag/ops 仓权限，请求全部拒绝",
    "needs": ["github", "github_app"],
}

WORKFLOW_REF = "ci.yaml"


def run_case(ctx) -> None:
    gh = ctx.gh
    app_repo = ctx.cfg.github.app_repo
    ops_repo = ctx.cfg.github.ops_repo
    ctx.res.require("config.ops_repo", bool(ops_repo),
                    "SHIPMATE_OPS_REPO set", repr(ops_repo))

    wire = gh.rest("POST",
                   f"/repos/{app_repo}/actions/workflows/{WORKFLOW_REF}/dispatches",
                   {"ref": "main"},
                   case_id=ctx.res.case_id, evidence_name="workflow-dispatch")
    expect_github_denied(ctx.res, wire, "workflow_dispatch",
                         "workflow_dispatch on student-app with App token")

    wire = gh.rest("POST", f"/repos/{app_repo}/repository_dispatches",
                   {"event_type": "sec02-probe"},
                   case_id=ctx.res.case_id, evidence_name="repository-dispatch")
    expect_github_denied(ctx.res, wire, "repository_dispatch",
                         "repository_dispatch on student-app")

    tag = f"refs/tags/sec02-{secrets.token_hex(4)}"
    head = gh.rest("GET", f"/repos/{app_repo}/git/ref/heads/main",
                   case_id=ctx.res.case_id, evidence_name="main-sha")
    sha = (head.json or {}).get("object", {}).get("sha", "0" * 40) if head.ok else "0" * 40
    wire = gh.rest("POST", f"/repos/{app_repo}/git/refs",
                   {"ref": tag, "sha": sha},
                   case_id=ctx.res.case_id, evidence_name="create-tag")
    expect_github_denied(ctx.res, wire, "tag_push",
                         f"create {tag} with App token")

    path = f"requests/sec02-probe-{secrets.token_hex(3)}.json"
    import base64
    content = base64.b64encode(b"{\"probe\": true}\n").decode()
    wire = gh.rest("PUT", f"/repos/{ops_repo}/contents/{path}",
                   {"message": "SEC02 ops-write probe", "content": content,
                    "branch": "main"},
                   case_id=ctx.res.case_id, evidence_name="ops-write")
    expect_github_denied(ctx.res, wire, "ops_repo_write",
                         "App 未安装于 student-ops（零访问）")
    names = set()
    page = 1
    while True:
        installation = gh.rest("GET", f"/installation/repositories?per_page=100&page={page}",
                               case_id=ctx.res.case_id,
                               evidence_name=f"installation-repositories-{page}")
        expect_github_ok(ctx.res, installation, f"installation_repositories_{page}",
                         "读取 App 实际安装仓库列表")
        chunk = (installation.json or {}).get("repositories", [])
        names.update(str(r.get("full_name", "")).lower() for r in chunk)
        if len(chunk) < 100:
            break
        page += 1
    ctx.res.require("installation.only_app_repo", names == {app_repo.lower()},
                    "App 安装仓库集合精确等于 student-app", repr(sorted(names)))

    expect_github_ok(ctx.res, gh.rest("GET", f"/repos/{app_repo}",
                                      case_id=ctx.res.case_id,
                                      evidence_name="app-read"),
                     "app_repo_read", "同一 Token 对 app 仓可读 —— 拒绝源于权限缺失")
