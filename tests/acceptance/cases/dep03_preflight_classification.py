"""DEP03 — 端口预占 / 不可达镜像摘要：准确分类退出，在线零中断。

通过判据：
  * 预检/拉取失败表现在 deployer 退出码 9（ERR_PREFLIGHT_FAILED）；
  * 存量在线容器零中断（负载错误 0）、active 不变、非活跃槽位无残留容器。

低磁盘分支需要运维注入宿主磁盘状态（MinFreeBytes 无环境变量覆盖），
本用例以证据文件显式记录该分支未注入，绝不伪装为已通过。
"""

from __future__ import annotations

import socket

from harness.docker_cli import container_for_port

CASE = {
    "id": "DEP03",
    "order": 30,
    "suite": "deploy",
    "title": "端口预占/镜像摘要预检失败，在线容器零中断",
    "needs": ["deployer", "host", "docker", "pg", "templates", "host_files",
              "caddy", "entry", "app_image", "ops_release"],
}


def run_case(ctx) -> None:
    sc = ctx.scenario
    baseline = sc.ensure_baseline(ctx.res.case_id)
    old_slot = baseline.get("slot") or sc.active_slot() or "blue"
    opposite = ctx.cfg.opposite_slot(old_slot)
    port = ctx.cfg.slot_ports[opposite]
    active_before = (sc.state().get("active_release_id") or "", sc.active_slot())

    # ---- Leg A: the non-active slot port is occupied ---------------------
    blocker = socket.socket()
    blocker.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    blocker.bind(("127.0.0.1", port))
    blocker.listen(1)
    try:
        load = sc.loadgen(duration_s=30, label="dep03-loadgen")
        result = sc.apply(ctx.factory.mint("good-none", case_id=ctx.res.case_id),
                          ctx.res.case_id)
        sc.loadgen_stop(load)
    finally:
        blocker.close()
    out = result.combined()
    ctx.res.require("dep03.port_occupied_classified",
                    result.exit_code == 9 and "ERR_PREFLIGHT_FAILED" in out,
                    "exit 9 + ERR_PREFLIGHT_FAILED",
                    f"exit {result.exit_code} {out[:240]}")
    ctx.res.require("dep03.leg_a_no_live_interruption",
                    len(sc.loadgen_errors(load)) == 0,
                    "在线请求 0 错误", str(sc.loadgen_errors(load)[:3]))

    # ---- Leg B: free port, unreachable image digest ----------------------
    bad = ctx.factory.mint(
        "good-none", case_id=ctx.res.case_id,
        mutate={"image": f"{ctx.cfg.docker.registry}/student-app@sha256:{'0' * 64}"})
    # 授权绑定在首次抓取前注册，使部署通过授权层并进入镜像拉取预检分支。
    ctx.factory.bind_fixture_prod(bad.manifest)
    load = sc.loadgen(duration_s=30, label="dep03-loadgen-b")
    pulled = sc.apply(bad, ctx.res.case_id)
    sc.loadgen_stop(load)
    out_b = pulled.combined()
    ctx.res.require("dep03.image_pull_classified",
                    pulled.exit_code == 9 and "ERR_IMAGE_PULL_FAILED" in out_b
                    and "image pull failed" in out_b,
                    "exit 9 + ERR_IMAGE_PULL_FAILED + image pull failed",
                    f"exit {pulled.exit_code} {out_b[:240]}")
    ctx.res.require("dep03.leg_b_no_live_interruption",
                    len(sc.loadgen_errors(load)) == 0,
                    "在线请求 0 错误", str(sc.loadgen_errors(load)[:3]))

    # ---- Shared invariants -----------------------------------------------
    st = sc.state()
    ctx.res.require("dep03.active_unchanged",
                    (st.get("active_release_id") or "", sc.active_slot()) == active_before,
                    "active 版本/槽位不翻转", str(st))
    ctx.res.require("dep03.no_candidate_leak",
                    container_for_port(port) is None,
                    "非活跃槽位无残留容器", repr(container_for_port(port)))
    ctx.snapshot_text(
        "dep03-branch-notes.txt",
        "verified: port-occupied preflight / unreachable-digest image pull\n"
        "not injected: low-disk branch (MinFreeBytes has no env override; "
        "operator must fill the host disk to exercise the same exit 9 path)\n")
    sc.snapshot_deployer_files(ctx.res.case_id)
