"""DEP02 — 切流后第 10s 触发候选版本持续 500：≤120s 自动恢复旧 Caddy 路由。

通过判据：
  * 故障注入至外部恢复耗时 ≤ 120s；
  * 恢复后旧槽位 source_sha 复刻，事件流含 failure（candidate_rolled_back）。
"""

from __future__ import annotations

import time

from harness import deploy as dh

CASE = {
    "id": "DEP02",
    "order": 20,
    "suite": "deploy",
    "title": "切流后持续 500 自动回退 N-1，故障注入至恢复 ≤120s",
    "needs": ["deployer", "host", "docker", "pg", "templates", "host_files",
              "caddy", "entry", "app_image", "ops_release"],
}


def run_case(ctx) -> None:
    sc = ctx.scenario
    baseline = sc.ensure_baseline(ctx.res.case_id)
    old_sha = sc.external_source_sha()
    ctx.res.require("dep02.baseline_healthy", old_sha != "",
                    "baseline source_sha 可读", old_sha)

    # The fault-write scenario runs against the candidate-only DB
    # (prod-cfg-write-fail -> acceptance_write_fail). It must carry the live
    # schema so the candidate passes /internal/smoke before the switch and
    # only starts failing after the case revokes DML.
    sc.clone_main_db_to("acceptance_write_fail")

    release = ctx.factory.mint("fault-write", case_id=ctx.res.case_id)
    proc = sc.apply_bg(release, ctx.res.case_id)

    # wait until the candidate has taken external traffic (Switched window)
    sc.wait_journal_phase(("Switched", "Switching"), timeout=120.0,
                          poll=0.5)
    # poison the candidate blast-radius DB: readyz stays up, DML keeps 500
    if not sc.revoke_slot_dml("acceptance_write_fail").ok:
        ctx.res.require("dep02.poison_injected", False,
                        "revoke DML on acceptance_write_fail", "psql revoke failed")

    # /readyz only pings the DB, so it stays 200 on the poisoned candidate;
    # the deployer's observation window detects the fault through the business
    # read and exits after completing the rollback. Measure that wall clock.
    t0 = time.monotonic()
    rc = proc.wait(ctx.cfg.max_rollback_seconds + 60)
    elapsed = time.monotonic() - t0
    ctx.res.require("dep02.rollback_exit_code",
                    rc == dh.ERR_EXIT_CODES["ERR_CANDIDATE_ROLLED_BACK"],
                    "exit 7 ERR_CANDIDATE_ROLLED_BACK", f"exit={rc}")
    ctx.res.require("dep02.rollback_within_120s",
                    elapsed <= ctx.cfg.max_rollback_seconds,
                    f"<= {ctx.cfg.max_rollback_seconds}s", f"{elapsed:.1f}s")
    ctx.res.require("dep02.recovered_to_nminus1",
                    sc.external_readyz_code() == 200
                    and (sc.state().get("active_release_id") or "") == baseline.get("release_id"),
                    "外部入口健康且 active 保持 baseline",
                    f"readyz={sc.external_readyz_code()} state={sc.state().get('active_release_id')}")
    events = sc.events(ctx.res.case_id, release_id=release.release_id)
    failure_codes = [e.get("err_code") for e in events]
    ctx.res.require("dep02.failure_event_recorded",
                    any(c in ("ERR_CANDIDATE_ROLLED_BACK",) for c in failure_codes),
                    "ERR_CANDIDATE_ROLLED_BACK 事件", repr(failure_codes[:6]))
    sc.snapshot_deployer_files(ctx.res.case_id)

