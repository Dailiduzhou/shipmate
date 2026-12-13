"""DEP05 — 部署中 SIGKILL → Reconcile() 依据 journal 收敛至一致健康态。

对 Migrating / Switching / RollingBack 三个窗口分别尝试进程组级 SIGKILL，
每次杀灭后重新拉起并执行 `deployer reconcile`，断言无在途 WAL 残留且外部
入口恢复健康。三个窗口均为强制判据，并记录每个窗口的命中与收敛证据。
"""

from __future__ import annotations

from pathlib import Path

from harness import deploy as dh
from harness.process import run, wait_until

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
    "Migrating": ("expand-volume", 0),
    "Switching": ("good-none", 0),
    "RollingBack": ("fault-write", 7),
}


def run_case(ctx) -> None:
    sc = ctx.scenario
    sc.ensure_baseline(ctx.res.case_id)
    exercised: list[str] = []

    for phase, (scenario, reconcile_exit) in TARGET_PHASES.items():
        if phase == "RollingBack":
            # 候选先通过健康检查，切流后再撤销业务库 DML 权限。
            sc.clone_main_db_to("acceptance_write_fail")
        release = ctx.factory.mint(scenario, case_id=ctx.res.case_id)
        bg = sc.apply_bg(release, ctx.res.case_id)

        if phase == "RollingBack":
            wait_until(
                lambda: (sc.journal().get("release_id") == release.release_id
                         and sc.journal().get("phase") == "Switched"
                         and sc.journal().get("in_progress"))
                or not bg.is_running(),
                timeout=ctx.cfg.deployer.apply_timeout_s or 600, interval=0.01)
            switched = sc.journal()
            if (switched.get("release_id") == release.release_id
                    and switched.get("phase") == "Switched"
                    and switched.get("in_progress")):
                poisoned = sc.revoke_slot_dml("acceptance_write_fail")
                ctx.ok("dep05.RollingBack.poison_injected", poisoned.ok,
                       "切流后撤销 app_rw DML 成功", poisoned.combined()[:300])
                ctx.snapshot_text(
                    "dep05-rollback-poison.txt",
                    f"revoke exit={poisoned.exit_code} for {release.release_id}\n")
            else:
                ctx.ok("dep05.RollingBack.poison_injected", False,
                       "切流后撤销 app_rw DML 成功", repr(switched))

        hit_journal = None

        def window_hit() -> bool:
            nonlocal hit_journal
            j = sc.journal()
            if (j.get("release_id") != release.release_id
                    or not j.get("in_progress")):
                return False
            matched = (
                (phase == "Migrating" and j.get("phase") == phase
                 and j.get("migration_completed") is True)
                or (phase == "Switching" and j.get("phase") == "Switched")
                or (phase == "RollingBack" and j.get("phase") == phase))
            if matched:
                hit_journal = j
            return matched

        try:
            wait_until(lambda: window_hit() or not bg.is_running(),
                       timeout=ctx.cfg.deployer.apply_timeout_s or 600,
                       interval=0.002 if phase == "Migrating" else 0.01)
            hit = hit_journal is not None
            if hit:
                ctx.capture(f"journal-{phase}-atkill.json", hit_journal)
                exercised.append(phase)
                bg.kill()
        finally:
            bg.stop()
        rec = sc.reconcile(ctx.res.case_id)
        ctx.capture_proc(f"reconcile-{phase}.proc.json", rec)
        ctx.ok(f"dep05.{phase}.window_hit", hit,
               f"命中 {phase} 崩溃窗口", repr(hit_journal or sc.journal()))
        ctx.ok(f"dep05.{phase}.reconcile_converged",
               rec.exit_code == reconcile_exit,
               f"{phase} 后 reconcile 退出 {reconcile_exit}",
               f"exit={rec.exit_code} out={rec.combined()[:300]}")
        if phase == "Migrating":
            version = release.manifest["migration_target_version"]
            ctx.res.require("dep05.committed_schema_recovered",
                            sc.state().get("applied_schema_version") == version,
                            f"恢复已提交的迁移版本 {version}",
                            repr(sc.state().get("applied_schema_version")))
        ctx.ok(f"dep05.{phase}.wal_converged",
               not sc.journal().get("in_progress"),
               "journal 无在途事务", str(sc.journal().get("phase")))
        healthy = dh.wait_for(lambda: sc.external_readyz_code() == 200,
                              timeout=180, interval=2, label="external healthy")
        ctx.ok(f"dep05.{phase}.external_healthy", bool(healthy),
               "外部入口 /readyz 200", f"code={sc.external_readyz_code()}")
        ctx.ok(f"dep05.{phase}.not_frozen", not sc.state().get("manual_required"),
               "state.manual_required=false", sc.state().get("manual_required_reason"))
        if not all(check.ok for check in ctx.res.checks):
            break

    ctx.snapshot_text("dep05-kill-phases.txt",
                      "exercised phases: " + repr(exercised)
                      + "\nattempted: " + repr(list(TARGET_PHASES)))
    sc.snapshot_deployer_files(ctx.res.case_id)

    # 显式 no_leak：锁可获、无残留槽位/migrator 容器、journal 无在途事务。
    # 不能仅靠 reconcile 成功反推，必须就地断言残留为零并给出具体残留物。
    problems: list[str] = []
    lock = Path(ctx.cfg.deployer.lock_path)
    if not run(["flock", "-n", str(lock), "true"], timeout=10).ok:
        problems.append(f"lock held: {lock}")
    ps = run(["docker", "ps", "-a", "--format", "{{.Names}}"], timeout=30)
    names = [n.strip() for n in ps.stdout.splitlines() if n.strip()]
    prefix = ctx.cfg.compose_prefix
    state = sc.state() or {}
    keep = {state.get("active_slot"), state.get("previous_slot")}
    leftovers = [
        n for n in names
        if n.startswith(prefix) and n.endswith("-app-1")
        and n[len(prefix):-len("-app-1")] not in keep
    ]
    if leftovers:
        problems.append(f"slot containers: {leftovers}")
    migrators = [n for n in names if "migrate-migrator" in n]
    if migrators:
        problems.append(f"migrator leftovers: {migrators}")
    if sc.journal().get("in_progress"):
        problems.append("journal in_progress")
    ctx.res.require("dep05.no_leak", not problems,
                    "锁/容器/journal 均无残留", "; ".join(problems)[:300])

    ctx.res.require("dep05.all_windows_converged",
                    len(exercised) == len(TARGET_PHASES)
                    and all(check.ok for check in ctx.res.checks),
                    "三个窗口全部命中且收敛", repr(exercised))
