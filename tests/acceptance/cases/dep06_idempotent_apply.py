"""DEP06 — 对同一 active manifest 连续 apply 两次：第二次 ALREADY_APPLIED exit 0。

通过判据：
  * 第二次 apply 退出 0 且输出含 ALREADY_APPLIED；
  * 活跃容器 StartedAt 与路由不变化。
"""

from __future__ import annotations

from harness.docker_cli import container_for_port, container_started_at

CASE = {
    "id": "DEP06",
    "order": 60,
    "suite": "deploy",
    "title": "同一 release 幂等 apply：ALREADY_APPLIED + 零变化",
    "needs": ["deployer", "host", "docker", "pg", "templates", "host_files",
              "caddy", "entry", "app_image", "ops_release"],
}


def run_case(ctx) -> None:
    sc = ctx.scenario
    sc.ensure_baseline(ctx.res.case_id)

    release = ctx.factory.mint("good-none", case_id=ctx.res.case_id)
    first = sc.apply(release, ctx.res.case_id)
    ctx.res.require("dep06.first_apply_ok",
                    first.exit_code == 0,
                    "第一次 apply exit 0", f"exit {first.exit_code} {first.combined()[:200]}")

    active = sc.active_slot()
    # 按验收侧槽位端口反查容器：不能写死生产工程名，否则隔离改造后断言会指向生产容器（假绿）。
    container = container_for_port(ctx.cfg.slot_ports[active]) if active else ""
    started_before = container_started_at(container) if container else ""
    source_before = sc.external_source_sha()
    second = sc.apply(release, ctx.res.case_id)
    out = second.combined()
    ctx.res.require("dep06.second_already_applied",
                    second.exit_code == 0 and "ALREADY_APPLIED" in out,
                    "exit 0 + ALREADY_APPLIED", f"exit {second.exit_code} {out[:200]}")
    active_after = sc.active_slot()
    started_after = container_started_at(container) if container else ""
    ctx.res.require("dep06.container_untouched",
                    bool(started_before) and active == active_after
                    and started_before == started_after,
                    "活跃槽位及非空容器 StartedAt 不变",
                    f"slot_before={active} slot_after={active_after} "
                    f"before={started_before} after={started_after}")
    source_after = sc.external_source_sha()
    ctx.res.require("dep06.source_sha_unchanged",
                    bool(source_before) and source_before == source_after,
                    "外部入口 source_sha 非空且不变",
                    f"before={source_before} after={source_after}")
    sc.snapshot_deployer_files(ctx.res.case_id)
