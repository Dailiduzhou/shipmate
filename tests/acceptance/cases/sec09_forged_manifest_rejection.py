"""SEC09 — 伪造 Release / 跳过 approve-production / 篡改绑定 / 非受信镜像 /
过期 manifest 全部 ERR_MANIFEST_UNAUTHORIZED 且零副作用。

判定：Deployer 拉取经本地 GitHub fixture 提供的 (伪造/篡改/过期) manifest 后，
五项全链核验在 `docker pull` 与数据库迁移之前拒绝，进程退出码 3
（internal/releaseauth.ExitCodeOf(ERR_MANIFEST_UNAUTHORIZED)），
宿主状态文件不发生任何生效版本变更。
"""

from __future__ import annotations

from harness import deploy_fixture
from harness.process import run
from harness.release_fixture import make_release_fixture

CASE = {
    "id": "SEC09",
    "suite": "sec",
    "title": "伪造/跳过审批/篡改/非受信镜像/过期 manifest 全拦截",
    "needs": ["deployer", "templates", "scripts"],
}

UNAUTHORIZED_EXIT = 3


def run_case(ctx) -> None:
    case_dir = ctx.cfg.stage_dir / "fixtures" / "sec09-deployer-home"
    home = deploy_fixture.stand_up_deployer_home(
        ctx.cfg, case_dir,
        app_repo_id="12345678", ops_repo_id="424242", workflow_id="7")

    base_kwargs = dict(
        release_id="sec09-base",
        generation=1,
        image=f"{home['image_prefix']}student-app@sha256:{'a' * 64}",
        source_repo_id=home["app_repo_id"],
        config_revision="prod-cfg-acceptance",
        ops_commit="c" * 40,
    )

    # (name, approve_success, field mutations, description)
    scenarios = [
        ("forged_release", True, {"approval_run_id": "999999"},
         "伪造 Release（审批 Run 不存在）"),
        ("skipped_approval", False, {}, "跳过 approve-production Job（Job 非 success）"),
        ("tampered_binding", True, {"source_sha": "e" * 40},
         "篡改 source_sha 绑定字段"),
        ("untrusted_image", True,
         {"image": f"evil.registry.example/student@sha256:{'c' * 64}"},
         "非受信镜像源"),
        ("expired_manifest", True, {"expires_at": "2020-01-01T00:00:00Z"},
         "已过期 expires_at"),
    ]

    for name, approve_success, mutations, what in scenarios:
        kwargs = {**base_kwargs, **mutations}
        manifest = deploy_fixture.make_manifest(**kwargs)
        prod = deploy_fixture.prod_record_for(
            deploy_fixture.make_manifest(**base_kwargs))
        result = _apply(ctx, home, name, manifest, prod, approve_success)
        output = result.combined()
        ctx.res.require(f"sec09.{name}.rejected",
                        result.exit_code == UNAUTHORIZED_EXIT,
                        f"exit {UNAUTHORIZED_EXIT} (ERR_MANIFEST_UNAUTHORIZED)",
                        f"exit {result.exit_code} {output[:200]}", what)
        ctx.res.require(f"sec09.{name}.err_code",
                        "ERR_MANIFEST_UNAUTHORIZED" in output,
                        "ERR_MANIFEST_UNAUTHORIZED", output[:200], what)
        state_after = _active_state(home["state_dir"])
        ctx.res.require(f"sec09.{name}.zero_side_effect",
                        state_after.get("active_release_id", "") == ""
                        and state_after.get("last_successful_generation", 0) == 0,
                        "状态未发生生效版本变更",
                        str(state_after)[:200],
                        "拒绝必须在 docker pull / 数据库迁移之前")


def _apply(ctx, home, name, manifest, prod, approve_success):
    fix = make_release_fixture()
    fix.approve_success = approve_success
    fix.register_prod_record(manifest["ops_commit"], prod)
    fix.register_release(manifest, tag=name)
    base_url = fix.start()
    try:
        env = deploy_fixture.deployer_env(
            ctx.cfg, state_dir=home["state_dir"], lock_path=home["lock_path"],
            policy_file=home["policy_file"], profile_file=home["profile_file"],
            config_dir=home["config_dir"], template_dir=home["template_dir"],
            caddyfile=home["caddyfile"], github_api=base_url)
        result = run([str(ctx.cfg.bin_dir / "deployer"), "apply"], env=env,
                     timeout=ctx.cfg.deployer.apply_timeout_s)
        ctx.capture_proc(f"apply-{name}", result)
        return result
    finally:
        fix.stop()


def _active_state(state_dir):
    from harness.process import read_json
    return read_json(state_dir / "state.json") or {}
