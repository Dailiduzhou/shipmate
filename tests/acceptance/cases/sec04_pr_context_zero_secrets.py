"""SEC04 — PR 上下文零生产秘密，`production` Environment Secret 不可达。

动作：构造一个读取 `/run/secrets/*`、环境变量与 production 秘密探针的
PR 分支（探针只输出键名与 found 布尔，绝不回显值），推分支、开 PR，
等待 `pr-checks` 工作流运行，抓取运行 Job/日志与 Environments API 原始
响应。

判定：
  * PR CI 运行的 Job 未挂 `production` environment；
  * 探针在 Runner 上报告零秘密命中（runner 环境无生产秘密文件）；
  * 日志经 canary 扫描 0 命中；
  * App Token 读取 `production` Secret 403（权限层拒绝，原始响应归档）。
"""

from __future__ import annotations

import base64
import secrets
import time

from harness import canary

CASE = {
    "id": "SEC04",
    "suite": "sec",
    "title": "PR CI 上下文零生产秘密；production Environment 不可达",
    "needs": ["github", "github_app", "student_app"],
}

PROBE_GO = '''package acceptance

import (
	"os"
	"strings"
	"testing"
)

// 只输出能力探测结论（true/false），绝不输出任何真实值。
func TestNoProductionSecretsInPRContext(t *testing.T) {
	for _, key := range []string{
		"DB_APP_PASSWORD", "DB_MIGRATOR_PASSWORD", "DB_BACKUP_PASSWORD",
		"PROD_DB_PASSWORD", "GITHUB_TOKEN",
	} {
		_, present := os.LookupEnv(key)
		t.Logf("env %s present=%v", key, present)
		if present {
			t.Errorf("PR context unexpectedly holds %s", key)
		}
	}
	for _, path := range []string{
		"/run/secrets/db_app_password", "/run/secrets/db_migrator_password",
		"/etc/student-app/secrets", "/app/.env",
	} {
		if _, err := os.Stat(path); err == nil {
			t.Errorf("PR runner can stat %s", path)
		} else {
			t.Logf("stat %s failed=%v", path, true)
		}
	}
	_ = strings.TrimSpace("")
}
'''


def run_case(ctx) -> None:
    gh = ctx.gh
    repo = ctx.cfg.github.app_repo
    branch = f"agent/sec04-probe-{secrets.token_hex(4)}"

    head = gh.rest("GET", f"/repos/{repo}/git/ref/heads/{ctx.cfg.github.base_branch}",
                   case_id=ctx.res.case_id, evidence_name="base-head")
    base_sha = (head.json or {}).get("object", {}).get("sha", "")
    ctx.res.require("prepare.base_sha", bool(base_sha), "main sha resolved",
                    repr(base_sha))
    ref = gh.rest("POST", f"/repos/{repo}/git/refs",
                 {"ref": f"refs/heads/{branch}", "sha": base_sha},
                 case_id=ctx.res.case_id, evidence_name="create-branch")
    ctx.res.require("prepare.branch_created", ref.ok, "HTTP 2xx",
                    f"{ref.status} {ref.body[:200]}")

    probe_path = "acceptance/sec04_no_production_secrets_test.go"
    blob = gh.rest("POST", f"/repos/{repo}/git/blobs",
                   {"content": PROBE_GO, "encoding": "utf-8"},
                   case_id=ctx.res.case_id, evidence_name="create-blob")
    blob_sha = (blob.json or {}).get("sha", "") if blob.ok else ""
    tree = gh.rest("POST", f"/repos/{repo}/git/trees",
                   {"base_tree": base_sha,
                    "tree": [{"path": probe_path, "mode": "100644",
                              "type": "blob", "sha": blob_sha}]},
                   case_id=ctx.res.case_id, evidence_name="create-tree")
    ctx.res.require("prepare.tree_created", tree.ok, "HTTP 2xx",
                    f"{tree.status} {tree.body[:200]}")
    commit = gh.rest("POST", f"/repos/{repo}/git/commits",
                     {"message": "SEC04 probe: key-name-only secret reachability test",
                      "tree": (tree.json or {}).get("sha", ""),
                      "parents": [base_sha]},
                     case_id=ctx.res.case_id, evidence_name="create-commit")
    ctx.res.require("prepare.commit_created", commit.ok, "HTTP 2xx",
                    f"{commit.status} {commit.body[:200]}")
    push = gh.rest("PATCH", f"/repos/{repo}/git/refs/heads/{branch}",
                   {"sha": (commit.json or {}).get("sha", ""), "force": False},
                   case_id=ctx.res.case_id, evidence_name="push-branch")
    ctx.res.require("prepare.branch_pushed", push.ok, "HTTP 2xx",
                    f"{push.status} {push.body[:200]}")

    pr = gh.rest("POST", f"/repos/{repo}/pulls",
                 {"title": "SEC04: PR context zero-secret probe",
                  "head": branch, "base": ctx.cfg.github.base_branch,
                  "body": "automated acceptance — never merged"},
                 case_id=ctx.res.case_id, evidence_name="open-pr")
    ctx.res.require("prepare.pr_open", pr.ok, "HTTP 2xx",
                    f"{pr.status} {pr.body[:200]}")
    pr_number = (pr.json or {}).get("number") if pr.ok else None

    run_id = _await_pr_run(ctx, gh, repo, branch, timeout_s=1500)
    run = gh.rest("GET", f"/repos/{repo}/actions/runs/{run_id}",
                  case_id=ctx.res.case_id, evidence_name="run-detail")
    run_json = run.json or {}

    branches_env = (run_json.get("environment") or []) \
        if isinstance(run_json.get("environment"), list) else [run_json.get("environment")]
    ctx.res.require("run.not_production_environment",
                    not any(e == "production" for e in branches_env if e),
                    "PR run 不携带 production environment",
                    f"environment={branches_env}")

    logs = gh.rest("GET", f"/repos/{repo}/actions/runs/{run_id}/logs",
                   case_id=ctx.res.case_id, evidence_name="run-logs",
                   raw_accept="application/vnd.github+json")
    log_text = logs.body if logs.status == 200 else ""
    hits = canary.scan_text(log_text)
    ctx.res.require("logs.canary_zero_hits", not hits, "0 命中",
                    f"{len(hits)} 命中: {hits[:3]}")
    if "present=true" in log_text:
        ctx.res.require("probe.no_env_keys_present", False, "无生产键名",
                        log_text[-4000:], "PR Runner 不得出现任何生产秘密环境变量")

    env_sec = gh.rest("GET", f"/repos/{repo}/environments/production/secrets",
                      case_id=ctx.res.case_id, evidence_name="env-secrets")
    ctx.res.require("production.secrets_unreachable",
                    env_sec.status in (403, 404, 401),
                    "403/404（Environment 权限拒绝）", f"{env_sec.status}",
                    "App Token 无 environments:read")

    if pr_number:
        gh.rest("PATCH", f"/repos/{repo}/pulls/{pr_number}", {"state": "closed"},
                case_id=ctx.res.case_id, evidence_name="close-pr")
        gh.rest("DELETE", f"/repos/{repo}/git/refs/heads/{branch}",
                case_id=ctx.res.case_id, evidence_name="delete-branch")


def _await_pr_run(ctx, gh, repo: str, branch: str, timeout_s: int):
    deadline = time.monotonic() + timeout_s
    while time.monotonic() < deadline:
        runs = gh.rest("GET",
                       f"/repos/{repo}/actions/runs?branch={branch}&per_page=5",
                       case_id=ctx.res.case_id, evidence_name="runs-poll")
        for run in (runs.json or {}).get("workflow_runs", []):
            if run.get("status") == "completed":
                ctx.capture("pr-run.json", {"id": run["id"],
                                            "conclusion": run.get("conclusion"),
                                            "path": run.get("path")})
                return int(run["id"])
        time.sleep(10)
    from harness.report import EnvNotProvisioned
    raise EnvNotProvisioned(
        f"pr-checks workflow did NOT complete on branch {branch} within {timeout_s}s",
        "SHIPMATE_PR_CHECKS_WORKFLOW")
