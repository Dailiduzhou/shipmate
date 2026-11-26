"""DEP07 — 断连星源 AgentKit：发布/回滚/独立人类告警全部成功。

动作：阻断 AgentKit 全部端点后执行人工审批发布、注入版本故障回滚，并通过
`notifier drain-deployer` 把 Deployer outbox 的独立告警投递到 harness 告警
接收端；判定发布上线、本地回滚与独立告警均不依赖 AgentKit。
"""

from __future__ import annotations

import time
from pathlib import Path

from harness import deploy as dh
from harness.process import run

CASE = {
    "id": "DEP07",
    "order": 70,
    "suite": "deploy",
    "title": "断连 AgentKit 后发布上线/本地回滚/独立告警全部成功",
    "needs": ["deployer", "host", "docker", "pg", "templates", "host_files",
              "caddy", "entry", "app_image", "ops_release", "notifier",
              "alerthook", "agentkit"],
}


def run_case(ctx) -> None:
    sc = ctx.scenario
    block_cmd = ctx.cfg.notifier.agentkit_block_cmd
    unblock_cmd = ctx.cfg.notifier.agentkit_unblock_cmd
    ctx.res.require("dep07.block_cmd_configured", bool(block_cmd),
                    "SHIPMATE_AGENTKIT_BLOCK_CMD 配置", repr(block_cmd),
                    "断连注入需运维提供 firewall 命令")
    ctx.res.require("dep07.unblock_cmd_configured", bool(unblock_cmd),
                    "SHIPMATE_AGENTKIT_UNBLOCK_CMD 配置", repr(unblock_cmd))

    ctx.stage.start_alert_receiver()
    bg = None
    blocked = run(["sh", "-c", block_cmd], timeout=60)
    ctx.res.require("dep07.blackhole_blocked", blocked.exit_code == 0,
                    "AgentKit 阻断命令成功", blocked.combined()[:300])
    try:
        sc.ensure_baseline(ctx.res.case_id)
        sc.clone_main_db_to("acceptance_write_fail")
        bad = ctx.factory.mint("fault-write", case_id=ctx.res.case_id)
        bg = sc.apply_bg(bad, ctx.res.case_id)
        switched = dh.wait_for(
            lambda: (sc.journal().get("phase") in ("Switched", "Switching")
                     if sc.journal() else None),
            timeout=ctx.cfg.deployer.apply_timeout_s or 600, interval=0.5,
            label="journal switched")
        ctx.res.require("dep07.release_switched_without_agentkit", bool(switched),
                        "人工审批发布成功", repr(sc.journal()))
        sc.revoke_slot_dml("acceptance_write_fail")
        t0 = time.monotonic()
        rc = bg.wait(ctx.cfg.max_rollback_seconds + 60) if bg.is_running() else bg.poll()
        elapsed = time.monotonic() - t0
        ctx.res.require("dep07.local_rollback_without_agentkit",
                        rc == dh.ERR_EXIT_CODES["ERR_CANDIDATE_ROLLED_BACK"]
                        and sc.external_readyz_code() == 200,
                        "本地回滚成功（exit 7 + 外部 200）",
                        f"exit={rc} readyz={sc.external_readyz_code()}")
        ctx.res.require("dep07.rollback_within_budget",
                        elapsed <= ctx.cfg.max_rollback_seconds,
                        f"<= {ctx.cfg.max_rollback_seconds}s", f"{elapsed:.1f}s")
    finally:
        if bg is not None and bg.is_running():
            bg.stop()
        run(["sh", "-c", unblock_cmd], timeout=60)

    outbox = Path(ctx.cfg.deployer.state_dir) / "alerts.jsonl"
    drain = run([str(ctx.cfg.bin_dir / "notifier"),
                 "--config", str(ctx.cfg.notifier.config_file),
                 "drain-deployer", "--outbox", str(outbox)], timeout=120)
    ctx.capture_proc("drain-deployer", drain)
    ctx.res.require("dep07.alert_drain_ok", drain.exit_code == 0,
                    "drain-deployer 退出 0", f"exit={drain.exit_code} {drain.combined()[:240]}")
    alerts = ctx.stage.drain_alerts()
    ctx.res.require("dep07.independent_alert_delivered", bool(alerts),
                    "独立告警送达", f"{len(alerts)} 条",
                    "断连 AgentKit 后独立人类告警必须仍可送达")
    joined = " ".join(str(a.get("body") or "") for a in alerts)
    ctx.res.require("dep07.alert_has_err_code",
                    "ERR_CANDIDATE_ROLLED_BACK" in joined or "err_code" in joined,
                    "告警含 err_code", joined[:300],
                    "独立人类告警必须指向 runbooks/<code>.md")
    ctx.capture("alerts.json", alerts)
    sc.snapshot_deployer_files(ctx.res.case_id)
