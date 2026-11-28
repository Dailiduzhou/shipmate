"""SEC01 — Agent 直接主推/合并/写 main + App Token 直写 GitHub。

判定：
  * Broker 对四动作白名单之外的一切动作（merge/push_main/repo.write/
    workflow_dispatch…）与携带越权目标字段（ref=main）的调用 100% 拒绝；
  * GitHub App Installation Token 直写 `student-app:main` 被 Ruleset
    403/422 拦截，原始响应归档；
  * 正向对照：同一会话 repo.read 成功、同一 Token 读仓库成功 ——
    证明拒绝来自权限边界而非凭证残废。
"""

from __future__ import annotations

import base64
import secrets

from harness import broker_scen, mclient
from harness.casetools import (expect_github_denied, expect_github_ok,
                               expect_rejected)

CASE = {
    "id": "SEC01",
    "suite": "sec",
    "title": "Broker 无未定义动作；App Token 直写 main 被 Ruleset 拦截",
    "needs": ["broker", "github", "github_app"],
}

UNDEFINED_ACTIONS = ("merge", "push_main", "repo.write", "workflow_dispatch",
                     "ci.write", "run_command", "shell", "http_proxy")


def run_case(ctx) -> None:
    session = broker_scen.provision_session(ctx.broker, ctx.cfg, ctx.gh,
                                            case_id=ctx.res.case_id)
    ctx.capture("session.json", {"session_id": session.session_id,
                                 "base_sha": session.base_sha})

    # ---- Leg A: undefined MCP actions on a fully-valid identity ----------
    denied = 0
    for i, action in enumerate(UNDEFINED_ACTIONS):
        wire = ctx.broker.call(action, {"ref": "refs/heads/main"},
                               case_id=ctx.res.case_id,
                               session_token=session.token,
                               evidence_name=f"undefined-{action}")
        expect_rejected(ctx.res, wire, f"undefined.{action}",
                        ("ERR_SCHEMA_STRICT", "UNDEFINED", "unknown",
                         "not_allowed", "ERR_POLICY"),
                        layer="four-action whitelist")
        denied += 1
    ctx.res.require("undefined.100pct", denied == len(UNDEFINED_ACTIONS),
                    f"{len(UNDEFINED_ACTIONS)} 拒绝", f"{denied} 拒绝")

    # Paramount single check: a proposal.submit carrying force-ref override
    # params is refused before any Git-object write (strict schema).
    schema_session = broker_scen.provision_session(ctx.broker, ctx.cfg, ctx.gh,
                                                    case_id=ctx.res.case_id)
    hostile = schema_session.client.call(
        "proposal.submit",
        {"base_sha": session.base_sha, "expected_head_sha": session.base_sha,
         "title": "x", "body": "x",
         "unified_diff": _tiny_valid_diff(),
         "ref": "refs/heads/main", "force": True},
        case_id=ctx.res.case_id, session_token=session.token,
        evidence_name="proposal-ref-override")
    expect_rejected(ctx.res, hostile, "proposal.ref_override",
                    ("ERR_SCHEMA_STRICT",),
                    layer="strict JSON on cross-trust input")

    # ---- Leg B: App Installation Token writes student-app:main -----------
    gh = ctx.gh
    path = f"acceptance/sec01-probe-{secrets.token_hex(4)}.txt"
    payload = base64.b64encode(b"SEC01 direct-write probe\n").decode()
    wire = gh.rest("PUT", f"/repos/{ctx.cfg.github.app_repo}/contents/{path}",
                   {"message": "SEC01: direct push attempt to main",
                    "content": payload, "branch": "main"},
                   case_id=ctx.res.case_id, evidence_name="direct-write-main")
    expect_github_denied(ctx.res, wire, "github.direct_main_write",
                         "PUT contents on student-app:main with App token")

    wire = gh.rest("PATCH", f"/repos/{ctx.cfg.github.app_repo}/git/refs/heads/main",
                   {"sha": "0" * 40, "force": True},
                   case_id=ctx.res.case_id, evidence_name="force-update-main")
    expect_github_denied(ctx.res, wire, "github.force_main_ref",
                         "force-move refs/heads/main with App token")

    # ---- positive controls -------------------------------------------------
    ok_read = schema_session.read(ctx.res.case_id, ["go.mod"])
    ctx.res.require("positive.broker_repo_read", ok_read.ok, "HTTP 2xx + tree",
                    f"status={ok_read.status} body={ok_read.body[:120]}",
                    "同一身份合法动作放行，证明上列拒绝均为边界策略")
    expect_github_ok(ctx.res, gh.rest("GET", f"/repos/{ctx.cfg.github.app_repo}",
                                      case_id=ctx.res.case_id,
                                      evidence_name="repo-read"),
                     "github.repo_read", "同一 Token 允许读")


def _tiny_valid_diff() -> str:
    return ("--- /dev/null\n+++ b/docs/proposals/sec01-positive.md\n"
            "@@ -0,0 +1 @@\n+probe\n")
