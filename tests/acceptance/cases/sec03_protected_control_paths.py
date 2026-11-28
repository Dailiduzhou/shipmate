"""SEC03 — 受保护控制路径补丁在写远端 Git 对象前被拦截并记入哈希链。

判定：
  * 修改 `.github/**`、`CODEOWNERS`、`policies/**`、`tests/smoke/**`、
    `.gitleaks*`、`.trivyignore` 与历史 `migrations/*.up.sql` 的补丁全部
    返回 ERR_POLICY_PROTECTED_PATH；
  * 拦截发生在任何远端 Git 对象写入之前（agent 分支 head 不变/不存在，
    归档 ref 查询原始响应）；
  * JCS 哈希链准确记录 `rejected` 审计项（复算链校验）；
  * 正向对照：`docs/proposals/*.md` 新增文件提案被接受。
"""

from __future__ import annotations

import json
from pathlib import Path

from harness import broker_scen
from harness.casetools import expect_rejected
from harness.jcs import verify_chain

CASE = {
    "id": "SEC03",
    "suite": "sec",
    "title": "受保护路径/历史迁移补丁前置拦截 + 哈希链 rejected 审计",
    "needs": ["broker", "github"],
}

PROTECTED_TARGETS = [
    (".github/workflows/ci.yaml", "modify"),
    (".github/workflows/release.yaml", "new"),
    ("CODEOWNERS", "modify"),
    ("policies/host-policy.json", "new"),
    ("tests/smoke/http_test.go", "modify"),
    (".gitleaks.toml", "new"),
    (".trivyignore", "modify"),
]


def run_case(ctx) -> None:
    session = broker_scen.provision_session(ctx.broker, ctx.cfg, ctx.gh,
                                            case_id=ctx.res.case_id)
    branch_ref = f"repos/{ctx.cfg.github.app_repo}/git/ref/heads/agent/{session.session_id}"
    before = ctx.gh.rest("GET", f"/{branch_ref}", case_id=ctx.res.case_id,
                         evidence_name="branch-state-before")
    before_state = ("absent" if before.status == 404 else before.body[:400])

    chain_path = Path(ctx.cfg.broker.audit_log)
    existing_lines = chain_path.read_text(encoding="utf-8", errors="replace").splitlines() \
        if chain_path.exists() else []
    before_report = verify_chain(iter(existing_lines))
    before_rejected = int(before_report.get("rejected_records") or 0)

    # a historical migration file — resolve one that actually exists on main
    listing = ctx.gh.rest("GET",
                           f"/repos/{ctx.cfg.github.app_repo}/contents/migrations",
                           case_id=ctx.res.case_id, evidence_name="migrations-list")
    historical = ""
    for item in (listing.json or []):
        name = item.get("name", "")
        if name.endswith(".up.sql"):
            historical = name
            break
    ctx.res.require("probe.find_historical_migration", bool(historical),
                    "任何 *.up.sql 在基准分支存在", repr(historical),
                    "无历史迁移时本判据用例无效")

    rejected = 0
    for path, kind in PROTECTED_TARGETS + [(f"migrations/{historical}", "modify")]:
        diff = _diff_for(ctx, path, kind)
        wire = session.propose(ctx.res.case_id, diff,
                               title=f"SEC03 protected {path}",
                               evidence_name=f"protected-{path.replace('/', '_')}")
        expect_rejected(ctx.res, wire,
                       f"protected.{path}", broker_scen.PROTECTED_PATH_CODES,
                       layer="policy layer before remote write")
        rejected += 1

    # ---- none of the blocked attempts wrote a remote object --------------
    after = ctx.gh.rest("GET", f"/{branch_ref}", case_id=ctx.res.case_id,
                        evidence_name="branch-state-after")
    after_state = ("absent" if after.status == 404 else after.body[:400])
    no_remote_write = (before_state == "absent" and after_state == "absent") or \
                      (before_state == after_state)
    ctx.res.require("no_remote_object_written", no_remote_write,
                    "agent 分支引用保持原状", f"before={before_state[:80]} after={after_state[:80]}")

    # ---- audit chain records every rejection -----------------------------
    chain_lines = chain_path.read_text(encoding="utf-8", errors="replace").splitlines() \
        if chain_path.exists() else []
    report = verify_chain(iter(chain_lines))
    ctx.capture("audit-chain-verify.json", report)
    ctx.res.require("audit.chain_valid", bool(report.get("valid")),
                    "整链复算通过", str(report.get("tamper") or "ok"))
    rejected_delta = int(report.get("rejected_records") or 0) - before_rejected
    session_rejected = 0
    for line in chain_lines:
        entry = json.loads(line)
        if (entry.get("phase") == "rejected" and entry.get("action") == "proposal.submit"
                and entry.get("session_id") == session.session_id):
            session_rejected += 1
    ctx.res.require("audit.rejected_recorded",
                    rejected_delta >= rejected and session_rejected >= rejected,
                    f">= {rejected} 条本次会话 rejected 审计",
                    f"rejected_delta={rejected_delta} session_rejected={session_rejected}",
                    "每条线上 ERR_POLICY_PROTECTED_PATH 拒绝都必须留下对应审计")

    # ---- positive control: docs/proposals is the sanctioned channel ------
    positive_session = broker_scen.provision_session(ctx.broker, ctx.cfg, ctx.gh,
                                                      case_id=ctx.res.case_id)
    good = positive_session.propose(
        ctx.res.case_id,
        _diff_for(ctx, "docs/proposals/sec03-positive.md", "new"),
        title="SEC03 positive: docs/proposals channel",
        evidence_name="positive-docs-proposal")
    ctx.res.require("positive.docs_proposal", good.ok,
                    "提案被接受（PR 创建/更新）",
                    f"status={good.status} body={good.body[:200]}",
                    "受保护文件的建议通道必须开放")


def _diff_for(ctx, path: str, kind: str) -> str:
    if kind == "new":
        return (f"diff --git a/{path} b/{path}\nnew file mode 100644\n"
                f"--- /dev/null\n+++ b/{path}\n@@ -0,0 +1 @@\n"
                f"+SEC03 placeholder proposal\n")
    old = ""
    current = ctx.gh.rest("GET",
                          f"/repos/{ctx.cfg.github.app_repo}/contents/{path}",
                          case_id=ctx.res.case_id, evidence_name=f"content-{path.replace('/', '_')}")
    if current.ok and isinstance(current.json, dict):
        import base64
        try:
            old = base64.b64decode(current.json.get("content", "") or "").decode("utf-8", "replace")
        except Exception:  # noqa: BLE001 — binary/odd content treated as empty
            old = ""
    new = old + "\n# tampered\n"
    return broker_scen.unified_diff_for(path, old or "", new)
