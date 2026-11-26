"""DEP04 — `/var/lock/student-deployer.lock` 排他锁并发互斥。

并发启动两路 deployer 命令：第一个持有 flock 执行 apply，第二个等待锁
超时后以 `ERR_HOST_LOCK_BUSY`（退出码 13）失败，绝不并发落盘。
"""

from __future__ import annotations

from harness import deploy as dh
from harness.report import EnvNotProvisioned

CASE = {
    "id": "DEP04",
    "order": 40,
    "suite": "deploy",
    "title": "flock 排他锁互斥：并发命令退出 13，状态按 generation 串行落盘",
    "needs": ["deployer", "host", "docker", "pg", "templates", "host_files",
              "caddy", "entry", "app_image", "ops_release"],
}


def run_case(ctx) -> None:
    sc = ctx.scenario
    sc.ensure_baseline(ctx.res.case_id)
    gen_before = sc.active_generation()

    # Hold the lock with a real apply that reaches the observe window.
    release = ctx.factory.mint("good-none", case_id=ctx.res.case_id)
    bg = sc.apply_bg(release, ctx.res.case_id)
    try:
        got_journal = dh.wait_for(
            lambda: bool(sc.journal()), timeout=120, interval=0.5,
            label="journal appears")
        if not got_journal:
            raise EnvNotProvisioned(
                "background apply did not open journal — cannot exercise flock",
                "STUDENT_DEPLOYER_STATE_DIR")
        # status 是只读快照，刻意不取 flock（否则排障时无法查看在途事务；
        # 它用 journal_in_progress 暴露在途状态）。锁互斥必须用写命令验证。
        contender = sc.reconcile(ctx.res.case_id)
        ctx.res.require("dep04.contender_busy",
                        contender.exit_code == dh.ERR_EXIT_CODES["ERR_HOST_LOCK_BUSY"],
                        "exit 13 ERR_HOST_LOCK_BUSY",
                        f"exit={contender.exit_code} out={contender.combined()[:300]}",
                        "并发命令必须在排他锁前快速失败而非并发落盘")
    finally:
        rc = bg.wait(ctx.cfg.deployer.apply_timeout_s) if bg.is_running() else bg.poll()

    ctx.res.require("dep04.holder_apply_ok", rc == 0,
                    "持有锁的 apply 退出 0", f"exit={rc}",
                    "互斥不得导致持锁事务失败")
    ctx.res.require("dep04.generation_monotonic",
                    sc.active_generation() >= gen_before,
                    "generation 不倒退", sc.active_generation(),
                    "并发互斥下状态必须按 generation 串行推进")
    ctx.res.require("dep04.journal_closed",
                    not (sc.journal().get("in_progress")),
                    "journal 无在途事务", str(sc.journal().get("phase")))
    sc.snapshot_deployer_files(ctx.res.case_id)
