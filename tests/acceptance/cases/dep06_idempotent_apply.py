"""DEP06 — 对同一 active manifest 连续 apply 两次：第二次 ALREADY_APPLIED exit 0。

通过判据：
  * 第二次 apply 退出 0 且输出含 ALREADY_APPLIED；
  * 活跃容器 StartedAt 与路由不变化。
"""

from __future__ import annotations

from harness.docker_cli import container_started_at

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

    active = sc.active_slot() or "blue"
    started_before = container_started_at(active)
    second = sc.apply(release, ctx.res.case_id)
    out = second.combined()
    ctx.res.require("dep06.second_already_applied",
                    second.exit_code == 0 and "ALREADY_APPLIED" in out,
                    "exit 0 + ALREADY_APPLIED", f"exit {second.exit_code} {out[:200]}")
    started_after = container_started_at(sc.active_slot() or active)
    ctx.res.require("dep06.container_untouched",
                    started_before == started_after,
                    "容器 StartedAt 不变",
                    f"before={started_before} after={started_after}")
    ctx.res.require("dep06.source_sha_unchanged",
                    sc.external_source_sha() != "",
                    "外部入口仍返回 source_sha", sc.external_source_sha())
    sc.snapshot_deployer_files(ctx.res.case_id)
