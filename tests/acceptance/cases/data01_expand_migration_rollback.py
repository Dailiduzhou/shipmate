"""DATA01 — expand 迁移发布 + 切流后候选版本故障自动回退，N-1 不删新列。

通过判据：
  * expand 发布由一次性 `app_migrator` 完成迁移（容器执行后不驻留）；
  * 切流后候选槽位故障触发自动回退到 N-1；
  * 回退后 `acceptance_expand_probe` 列仍存在（绝不自动删列）；
  * N-1 经真实外部入口读写正常。
"""

from __future__ import annotations

import time

from harness import deploy as dh
from harness import docker_cli as dc
from harness import mclient

CASE = {
    "id": "DATA01",
    "order": 95,
    "suite": "deploy",
    "title": "expand 迁移发布 + 故障自动回退，migrator 一次性销毁且新列保留",
    "needs": ["deployer", "host", "docker", "pg", "templates", "host_files",
              "caddy", "entry", "app_image", "ops_release"],
}


def run_case(ctx) -> None:
    sc = ctx.scenario
    baseline = sc.ensure_baseline(ctx.res.case_id)
    old_release = str(baseline.get("release_id") or "")
    old_slot = baseline.get("slot") or sc.active_slot() or "blue"
    target_slot = ctx.cfg.opposite_slot(old_slot)

    expand = ctx.factory.mint("expand-volume", case_id=ctx.res.case_id)
    bg = sc.apply_bg(expand, ctx.res.case_id)
    try:
        switched = dh.wait_for(
            lambda: (sc.journal().get("phase") in ("Switched", "Switching")
                     if sc.journal() else None),
            timeout=ctx.cfg.deployer.apply_timeout_s or 900, interval=0.5,
            label="expand journal switched")
        ctx.res.require("data01.migration_completed", bool(switched),
                        "expand 发布推进至切流", repr(sc.journal()))
        ctx.res.require("data01.migrator_one_shot",
                        len(dc.running_containers("migrator")) == 0,
                        "migrator 容器已销毁（一次性）",
                        repr(dc.running_containers("migrator")))

        # Inject a version-specific fault: kill the freshly switched slot
        # while it serves external traffic. The shared DB stays healthy, so
        # the old slot can take over immediately.
        killed = sc.stop_container_for_slot(target_slot)
        ctx.res.require("data01.candidate_fault_injected", bool(killed),
                        f"停止候选槽位 {target_slot} 容器", repr(killed))
        t0 = time.monotonic()
        recovered = dh.wait_for(lambda: sc.external_readyz_code() == 200,
                                timeout=ctx.cfg.max_rollback_seconds + 10,
                                interval=1, label="data01 recovered")
        elapsed_ms = int((time.monotonic() - t0) * 1000)
        ctx.res.require("data01.rollback_recovered", bool(recovered),
                        "外部入口恢复 200", sc.external_readyz_code())
        ctx.timing("rollback_rto", elapsed_ms,
                   limit_ms=ctx.cfg.max_rollback_seconds * 1000,
                   check_id="data01.rollback_within_120s")
        rc = bg.wait(ctx.cfg.max_rollback_seconds + 60) if bg.is_running() else bg.poll()
        ctx.res.require("data01.rollback_exit_code",
                        rc == dh.ERR_EXIT_CODES["ERR_CANDIDATE_ROLLED_BACK"],
                        "exit 7 ERR_CANDIDATE_ROLLED_BACK", f"exit={rc}")
    finally:
        if bg.is_running():
            bg.stop()

    ctx.res.require("data01.active_restored_n1",
                    (sc.state().get("active_release_id") or "") == old_release,
                    "active 回退 N-1", sc.state().get("active_release_id"),
                    "expand 回退只切流量，绝不执行逆向删列 SQL")

    target = expand.manifest["migration_target_version"]
    ctx.res.require("data01.schema_ledger_preserved",
                    sc.state().get("applied_schema_version") == target,
                    f"回退流量保留已提交版本 {target}",
                    repr(sc.state().get("applied_schema_version")))

    check = dc.psql_superuser(
        ctx.cfg,
        "SELECT count(*) FROM information_schema.columns "
        "WHERE column_name = 'acceptance_expand_probe';",
        db=ctx.cfg.docker.app_db)
    ctx.res.require("data01.new_column_preserved",
                    check.ok and check.stdout.strip().endswith("1"),
                    "acceptance_expand_probe 列存在",
                    f"exit={check.exit_code} out={check.stdout.strip()[:120]}",
                    "DATA01 红线：绝不自动执行逆向删列 SQL")

    write = mclient.http_post(ctx.cfg.entry() + "/api/v1/tasks",
                              {"title": "data01-after-rollback"}, timeout=10)
    ctx.res.require("data01.nminus1_write_ok", write.status == 201,
                    "N-1 外部入口写入 201", f"status={write.status} {write.body[:160]}")
    read = mclient.http_get(ctx.cfg.entry() + "/api/v1/tasks", timeout=10)
    ctx.res.require("data01.nminus1_read_ok", read.ok,
                    "N-1 外部入口读取 200", f"status={read.status}")
    sc.snapshot_deployer_files(ctx.res.case_id)
