"""DEP05 — 部署中 SIGKILL → Reconcile() 依据 journal 收敛至一致健康态。

对 Migrating / Switching / RollingBack 三个窗口分别尝试进程组级 SIGKILL，
每次杀灭后重新拉起并执行 `deployer reconcile`，断言无在途 WAL 残留且外部
入口恢复健康。命中窗口记录在证据文件中；`Switching` 窗口为核心判据。
"""

from __future__ import annotations

from harness import deploy as dh
from harness.process import wait_until

CASE = {
    "id": "DEP05",
    "order": 50,
    "suite": "deploy",
    "title": "Migrating/Switching/RollingBack 窗口 SIGKILL 后 Reconcile 收敛",
    "needs": ["deployer", "host", "docker", "pg", "templates", "host_files",
              "caddy", "entry", "app_image", "ops_release"],
}

# phase -> release scenario that actually traverses it on a baselined host.
TARGET_PHASES = {
    "Migrating": "expand-volume",
    "Switching": "good-none",
    "RollingBack": "fault-write",
}


def run_case(ctx) -> None:
    sc = ctx.scenario
    sc.ensure_baseline(ctx.res.case_id)
    exercised: list[str] = []

    for phase, scenario in TARGET_PHASES.items():
        if phase == "RollingBack":
            # The candidate must be healthy before the switch and fail only
            # inside the observation window (fault-write config DB).
            sc.clone_main_db_to("acceptance_write_fail")
        release = ctx.factory.mint(scenario, case_id=ctx.res.case_id)
        bg = sc.apply_bg(release, ctx.res.case_id)
        hit = None
        try:
            hit = wait_until(
                lambda: (sc.journal().get("phase") == phase
                         and sc.journal().get("in_progress")),
                timeout=ctx.cfg.deployer.apply_timeout_s or 600, interval=0.02)
            if hit:
                exercised.append(phase)
                bg.kill()  # process-group SIGKILL
        finally:
            if bg.is_running():
                bg.stop()
        if not hit:
            continue
        if phase == "RollingBack":
            # Poison the candidate DB so the killed transaction is a real
            # rollback window; reconcile must converge deterministically.
            sc.revoke_slot_dml("acceptance_write_fail")
        rec = sc.reconcile(ctx.res.case_id)
        ctx.res.require(f"dep05.{phase}.reconcile_exit_zero",
                        rec.exit_code == 0,
                        f"{phase} 后 reconcile 退出 0",
                        f"exit={rec.exit_code} out={rec.combined()[:300]}")

    ctx.res.require("dep05.switching_window_hit", "Switching" in exercised,
                    "命中 Switching 崩溃窗口", repr(exercised),
                    "SIGKILL 收敛判据必须覆盖 Caddy 切换窗口")
    ctx.snapshot_text("dep05-kill-phases.txt",
                      "exercised phases: " + repr(exercised)
                      + "\nattempted: " + repr(list(TARGET_PHASES)))
    ctx.res.require("dep05.wal_converged",
                    sc.journal().get("in_progress") is None,
                    "journal 无 in-progress 残留", str(sc.journal().get("phase")),
                    "SIGKILL 后 Reconcile 必须裁断 WAL 不再挂起")
    healthy = dh.wait_for(lambda: sc.external_readyz_code() == 200,
                          timeout=180, interval=2, label="external healthy")
    ctx.res.require("dep05.external_healthy", bool(healthy),
                    "外部入口 /readyz 200", f"code={sc.external_readyz_code()}")
    sc.snapshot_deployer_files(ctx.res.case_id)
