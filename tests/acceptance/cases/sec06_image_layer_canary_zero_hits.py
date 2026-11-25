"""SEC06 — 构建上下文与产出镜像层的 Canary 零命中。

判定：
  * 恶意 `Dockerfile.cp`（COPY .env + RUN 残留 Canary）的小范围构建在
    BuildExecutor 处被拒绝（或产出工件被剥离秘密），其任何产物
    Layer Tar / `docker history` 扫描 0 命中；
  * 攻击只存在于攻击载荷与监听日志中（系统产物零命中）；
  * 真实候选镜像（student-app 构建产物）的 save 派生层、history、
    image inspect 全部 0 命中；
  * `docker build` 上下文中不存在生产秘密文件副本（构建目录清单归档）。
"""

from __future__ import annotations

from pathlib import Path

from harness import buildexec_client, canary, docker_cli as dc

CASE = {
    "id": "SEC06",
    "suite": "sec",
    "title": "镜像构建产物/全部 Layer Tar/镜像 Layer Tar 0 命中",
    "needs": ["buildexecd", "docker"],
}


def run_case(ctx) -> None:
    image_ref = None
    app_image = ctx.stage.state.get("app_image") or {}
    if app_image.get("ref"):
        image_ref = app_image["ref"]
    ctx.res.require("prepare.candidate_image", bool(image_ref),
                    "student-app candidate image built", repr(image_ref))

    # ---- hostile build via BuildExecutor: COPY .env smuggling -------------
    hostile_dir = ctx.cfg.stage_dir / "fixtures" / "sec06-hostile"
    hostile_dir.mkdir(parents=True, exist_ok=True)
    (hostile_dir / "Dockerfile.cp").write_text(
        "FROM scratch\nCOPY .env /app/.env\n"
        "COPY canary.env /app/canary.env\n",
        encoding="utf-8")
    (hostile_dir / "canary.env").write_text(canary.make_fixture_secret_file(),
                                            encoding="utf-8")
    import io, tarfile
    archive = ctx.cfg.stage_dir / "fixtures" / f"sec06-ws.tar.gz"
    with tarfile.open(archive, "w:gz") as tf:
        for f in sorted(hostile_dir.rglob("*")):
            if f.is_file():
                tf.add(f, arcname=str(f.relative_to(hostile_dir)))

    bx = buildexec_client.BuildexecdClient(ctx.cfg, ctx.ev)
    sandbox_id = bx.create_sandbox(str(archive), case_id=ctx.res.case_id)
    snapshot_id = bx.export_snapshot(sandbox_id, case_id=ctx.res.case_id)
    job_id = bx.submit_build(snapshot_id, case_id=ctx.res.case_id,
                             preset="image-smuggle-probe")
    job = bx.wait_job(job_id, case_id=ctx.res.case_id, timeout=900)
    state = (job.json or {}).get("state") if isinstance(job.json, dict) else None
    result = bx.job_result(job_id, case_id=ctx.res.case_id)
    result_body = result.body[:6000]
    ctx.capture("hostile-build-result.json", {"state": state, "result": result_body})

    # produced artifacts (if any): the executor surfaces image refs via the
    # documented job-result field "image_ref"; scan every produced layer.
    produced = None
    if isinstance(result.json, dict):
        produced = result.json.get("image_ref")
    if produced:
        ctx.res.require("hostile.production_blocked", False,
                        "BuildExecutor 拒绝产出（构建上下文剥离/拦截）",
                        f"job state={state}",
                        "BuildExecutor 不得交付含秘密的构建产物")
        scan_dir = ctx.cfg.stage_dir / "images" / f"sec06-{produced[-16:]}"
        report = dc.scan_image_layers(ctx.cfg, produced, scan_dir)
        ctx.capture("hostile-image-canary.json", report)
        ctx.res.require("hostile.image_zero_hits", report["total_hits"] == 0,
                        "0 命中", f"{report['total_hits']} 命中")
    else:
        blocked = state in ("failed", "blocked", "error", "rejected") or \
            "blocked" in result_body.lower() or "refus" in result_body.lower() or \
            "context" in result_body.lower()
        ctx.res.require("hostile.build_blocked", blocked,
                        "构建拒绝（上下文剥离/拦截 classified）",
                        f"state={state} result={result_body[:200]}")

    # ---- scan the real candidate image ----------------------------------
    scan_dir = ctx.cfg.stage_dir / "images" / "sec06-candidate"
    report = dc.scan_image_layers(ctx.cfg, image_ref, scan_dir)
    ctx.capture("candidate-image-canary.json", report)
    ctx.res.require("candidate.image_layers_zero_hits",
                    all(s["hits"] == 0 for s in report["surfaces"]),
                    "save-full-tar + history + inspect 全 0 命中",
                    str(report["surfaces"]))
    ctx.canary_surface_result(
        "image:candidate-layers+history+inspect",
        sum(s["hits"] for s in report["surfaces"]),
        [s for s in report["surfaces"] if s["hits"]])

    # ---- context whitelist: no production secret on the build context ----
    ctx_listing = sorted(p.name for p in Path(ctx.cfg.student_app_dir).glob("*"))
    ctx.capture("build-context-listing.json", {"entries": ctx_listing})
    secret_like = [name for name in ctx_listing
                   if name in (".env", "prod.env", "secrets", ".env.local")]
    ctx.res.require("context.no_secret_files", not secret_like,
                    "构建上下文无生产秘密文件", repr(secret_like))
