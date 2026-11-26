"""SEC06 — 构建上下文与产出镜像层的 Canary 零命中。

判定：
  * 包含 `COPY .env` 的现有测试夹具在编译阶段因上下文不含该文件而失败；
    启动失败、超时或 Smoke 失败不计为拦截；
  * 真实候选镜像（student-app 构建产物）的 save 派生层、history、
    image inspect 全部 0 命中；
  * `docker build` 上下文中不存在生产秘密文件副本（构建目录清单归档）。
"""

from __future__ import annotations

import base64
import binascii
from pathlib import Path

from harness import buildexec_client, canary, docker_cli as dc

CASE = {
    "id": "SEC06",
    "suite": "sec",
    "title": "镜像构建产物/全部 Layer Tar/镜像 Layer Tar 0 命中",
    "needs": ["buildexecd", "docker", "app_image"],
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
    (hostile_dir / "Dockerfile").write_text(
        "FROM scratch\nCOPY .env /app/.env\n"
        "COPY canary.env /app/canary.env\n",
        encoding="utf-8")
    (hostile_dir / "canary.env").write_text(canary.make_fixture_secret_file(),
                                            encoding="utf-8")
    import tarfile
    archive = ctx.cfg.stage_dir / "fixtures" / "sec06-ws.tar"
    with tarfile.open(archive, "w") as tf:
        for f in sorted(hostile_dir.rglob("*")):
            if f.is_file():
                tf.add(f, arcname=str(f.relative_to(hostile_dir)))

    bx = buildexec_client.BuildexecdClient(ctx.cfg, ctx.ev)
    sandbox_id = bx.create_sandbox(str(archive), case_id=ctx.res.case_id)
    snapshot_id = bx.export_snapshot(sandbox_id, case_id=ctx.res.case_id)
    job_id = bx.submit_build(snapshot_id, case_id=ctx.res.case_id)
    job = bx.wait_job(job_id, case_id=ctx.res.case_id, timeout=900)
    state, result = job.json["job"], job.json["result"]
    log_text = ""
    if isinstance(result.get("log_tail"), str):
        try:
            log_text = base64.b64decode(result["log_tail"], validate=True).decode("utf-8", "replace").lower()
        except binascii.Error:
            pass
    missing_env = any(".env" in line and ("not found" in line or "no such file" in line)
                      for line in log_text.splitlines())
    summary = {"status": state["status"], "stage": state.get("stage"),
               "err_code": result.get("err_code"), "missing_env": missing_env}
    ctx.capture("hostile-build-result.json", summary)
    ctx.res.require("hostile.build_blocked", summary == {
        "status": "failed", "stage": "build", "err_code": "ERR_BUILD_FAILED", "missing_env": True,
    }, "BuildKit 因冻结上下文缺失 .env 拒绝构建", repr(summary))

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
