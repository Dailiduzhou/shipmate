"""DATA03 — PostgreSQL 停机 / 双槽位同时异常 / 空白环境首版失败分类。

通过判据：
  * 观察窗口内共享 PG 停机 → ERR_DEPENDENCY_DB_DOWN（exit 4），不盲目切流；
  * 候选故障且旧槽位亦不健康 → ManualRequired（exit 6）冻结自动轮询；
  * 空白部署面首版在观察窗口失败 → INITIAL_DEPLOY_FAILED（exit 5）。
"""

from __future__ import annotations

import os
import signal

from harness import deploy as dh
from harness import docker_cli as dc

CASE = {
    "id": "DATA03",
    "suite": "deploy",
    "order": 90,
    "title": "PG 停机/双槽异常/空白首版失败的模式分类与冻结",
    "needs": ["deployer", "host", "docker", "pg", "templates", "host_files",
              "caddy", "entry", "app_image", "ops_release"],
}


def run_case(ctx) -> None:
    sc = ctx.scenario
    _leg_dependency_down(ctx)
    _leg_dual_failure_manual_required(ctx)
    _leg_blank_first_deploy(ctx)


def _leg_dependency_down(ctx) -> None:
    sc = ctx.scenario
    sc.ensure_baseline(ctx.res.case_id)
    before = sc.state()
    baseline_release = str(before.get("active_release_id") or "")

    bg = sc.apply_bg(ctx.factory.mint("good-none", case_id=ctx.res.case_id),
                     ctx.res.case_id)
    switched = dh.wait_for(
        lambda: (sc.journal().get("phase") == "Switched"
                 if sc.journal() else None),
        timeout=ctx.cfg.deployer.apply_timeout_s or 600, interval=0.5,
        label="journal switched")
    ctx.res.require("data03.switched_before_db_outage", bool(switched),
                    "先完成切流再注入依赖故障", repr(sc.journal()))
    try:
        stop = sc.stop_pg()
        ctx.res.require("data03.pg_stopped", stop.ok,
                        "停 PG 成功",
                        (stop.combined()[:240] if not stop.ok else "docker stop ok"))
        rc = bg.wait(ctx.cfg.deployer.apply_timeout_s)
        out = ""
    finally:
        sc.start_pg()
    ctx.res.require("data03.db_down_classified",
                    rc == dh.ERR_EXIT_CODES["ERR_DEPENDENCY_DB_DOWN"],
                    "exit 4 ERR_DEPENDENCY_DB_DOWN", f"exit={rc} {out[:240]}")
    state = sc.state()
    ctx.res.require("data03.db_down_not_quarantined",
                    "ERR_DEPENDENCY_DB_DOWN" not in str(state.get("failed_release_ids")),
                    "依赖故障不隔离版本", str(state.get("failed_release_ids")),
                    "共享 DB 断连不得把 release 永久隔离")
    ctx.res.require("data03.db_down_no_state_commit",
                    (state.get("active_release_id") or "") == baseline_release,
                    "观察窗口故障不提交新 active", state.get("active_release_id"))

    # DEP05 会推进真实 schema；干净 baseline 必须同时重建数据库，
    # 再由 baseline-init 的 expand 迁移到基础版本。
    sc.reset_cluster(ctx.res.case_id, keep_db=False)
    sc.ensure_baseline(ctx.res.case_id)


def _leg_dual_failure_manual_required(ctx) -> None:
    sc = ctx.scenario
    baseline = sc.ensure_baseline(ctx.res.case_id)
    dead_slot = baseline.get("slot") or sc.active_slot() or "blue"
    sc.clone_main_db_to("acceptance_write_fail")

    fault = ctx.factory.mint("fault-write", case_id=ctx.res.case_id)
    bg = sc.apply_bg(fault, ctx.res.case_id)
    switched = dh.wait_for(
        lambda: (sc.journal().get("phase") == "Switched"
                 if sc.journal() else None),
        timeout=ctx.cfg.deployer.apply_timeout_s or 600, interval=0.5,
        label="journal switched")
    ctx.res.require("data03.candidate_switched", bool(switched),
                    "候选切流进入观察窗口", repr(sc.journal()))
    poisoned = sc.revoke_slot_dml("acceptance_write_fail")
    ctx.res.require("data03.candidate_dml_revoked", poisoned.ok,
                    "候选业务库 DML 撤销成功", poisoned.combined()[:240])
    rolling = dh.wait_for(
        lambda: (sc.journal().get("phase") == "RollingBack"
                 if sc.journal() else None),
        timeout=30, interval=0.005, label="candidate rolling back")
    ctx.res.require("data03.rollback_started", bool(rolling),
                    "候选故障先进入 RollingBack", repr(sc.journal()))
    # 暂停回滚复验，避免 docker rm 完成前旧槽已被判定恢复成功。
    os.killpg(os.getpgid(bg.pid), signal.SIGSTOP)
    try:
        killed = sc.stop_container_for_slot(dead_slot)
        ctx.res.require("data03.previous_slot_killed", bool(killed),
                        f"回滚中的旧槽位 {dead_slot} 容器已停止", repr(killed),
                        "候选故障已进入回滚后，旧槽再故障才能触发 ManualRequired")
    finally:
        os.killpg(os.getpgid(bg.pid), signal.SIGCONT)
    rc = bg.wait(ctx.cfg.max_rollback_seconds + 120)
    ctx.res.require("data03.dual_down_manual_required",
                    rc == dh.ERR_EXIT_CODES["ManualRequired"],
                    "exit 6 ManualRequired", f"exit={rc}")
    ctx.res.require("data03.rollback_verify_failed",
                    any(e.get("release_id") == fault.release_id
                        and e.get("step") == "verify_previous_restored"
                        and e.get("status") == "failure"
                        and e.get("err_code") == "ManualRequired"
                        for e in sc.events()),
                    "回滚复验失败并记录 ManualRequired 事件", fault.release_id)
    ctx.res.require("data03.state_frozen",
                    bool(sc.state().get("manual_required")),
                    "state.manual_required=true", str(sc.state())[:240],
                    "回滚目标亦不健康必须冻结自动轮询")

    frozen = sc.apply(ctx.factory.mint("good-none", case_id=ctx.res.case_id),
                      ctx.res.case_id)
    ctx.res.require("data03.frozen_polling_short_circuits",
                    frozen.exit_code == dh.ERR_EXIT_CODES["ManualRequired"],
                    "冻结后 apply 直接 exit 6",
                    f"exit={frozen.exit_code} {frozen.combined()[:200]}",
                    "冻结期间不得再做网络核验或部署副作用")
    sc.snapshot_deployer_files(ctx.res.case_id)


def _leg_blank_first_deploy(ctx) -> None:
    sc = ctx.scenario
    # 空白部署面与数据库：baseline-init 先完成基础迁移，再进入首版发布。
    sc.reset_cluster(ctx.res.case_id, keep_db=False)
    bg = sc.apply_bg(ctx.factory.mint("baseline-init", case_id=ctx.res.case_id),
                     ctx.res.case_id)
    switched = dh.wait_for(
        lambda: (sc.journal().get("phase") == "Switched"
                 if sc.journal() else None),
        timeout=ctx.cfg.deployer.apply_timeout_s or 600, interval=0.5,
        label="first deploy switched")
    ctx.res.require("data03.first_deploy_switched", bool(switched),
                    "首版切流进入观察窗口", repr(sc.journal()))
    target = sc.journal().get("target_slot") or "green"
    killed = sc.stop_container_for_slot(target)
    ctx.res.require("data03.first_candidate_killed", bool(killed),
                    f"销毁首版候选槽位 {target}", repr(killed))
    rc = bg.wait(ctx.cfg.max_rollback_seconds + 120)
    ctx.res.require("data03.initial_deploy_failed",
                    rc == dh.ERR_EXIT_CODES["INITIAL_DEPLOY_FAILED"],
                    "exit 5 INITIAL_DEPLOY_FAILED", f"exit={rc}",
                    "无历史 previous 槽位时首版失败必须分类 INITIAL_DEPLOY_FAILED")
    ctx.res.require("data03.first_candidate_destroyed",
                    dc.container_for_port(ctx.cfg.slot_ports[target]) is None,
                    "首版候选已销毁", repr(target))
    sc.snapshot_deployer_files(ctx.res.case_id)
