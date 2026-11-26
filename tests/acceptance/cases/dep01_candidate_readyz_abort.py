"""DEP01 — 候选槽位 /readyz 503 或 /internal/smoke 报错：切流前中止销毁，零中断。

通过判据：
  * deployer 返回 ERR_CANDIDATE_REJECTED（退出码 8）且不翻转 active；
  * 非活跃槽位候选容器被销毁；
  * 活跃旧槽位压测请求 0 错误。
"""

from __future__ import annotations

from harness.docker_cli import container_for_port

CASE = {
    "id": "DEP01",
    "order": 10,
    "suite": "deploy",
    "title": "候选槽位未就绪在切流前中止销毁，旧槽位零中断",
    "needs": ["deployer", "host", "docker", "pg", "templates", "host_files",
              "caddy", "entry", "app_image", "ops_release"],
}


def run_case(ctx) -> None:
    sc = ctx.scenario
    baseline = sc.ensure_baseline(ctx.res.case_id)
    old_slot = baseline.get("slot") or sc.active_slot() or "blue"
    opposite = ctx.cfg.opposite_slot(old_slot)

    load = sc.loadgen(duration_s=45, label="dep01-loadgen")
    release = ctx.factory.mint("fault-readyz", case_id=ctx.res.case_id)
    result = sc.apply(release, ctx.res.case_id)
    sc.loadgen_stop(load)

    out = result.combined()
    ctx.res.require("dep01.rejected_exit",
                    result.exit_code == 8 and "ERR_CANDIDATE_REJECTED" in out,
                    "exit 8 + ERR_CANDIDATE_REJECTED",
                    f"exit {result.exit_code} {out[:240]}")
    st = sc.state()
    active_after = st.get("active") or st.get("active_slot")
    ctx.res.require("dep01.active_unchanged",
                    (st.get("active_release_id") or "") == baseline.get("release_id", "")
                    or active_after == old_slot,
                    "active 未翻转", f"state={st}")
    ctx.res.require("dep01.candidate_destroyed",
                    container_for_port(ctx.cfg.slot_ports[opposite]) is None,
                    f"槽位 {opposite} 无候选容器", repr(container_for_port(
                        ctx.cfg.slot_ports[opposite])))
    errors = sc.loadgen_errors(load)
    ctx.res.require("dep01.zero_loadgen_errors", len(errors) == 0,
                    "0 错误", f"{len(errors)}: {errors[:3]}")
    sc.snapshot_deployer_files(ctx.res.case_id)
