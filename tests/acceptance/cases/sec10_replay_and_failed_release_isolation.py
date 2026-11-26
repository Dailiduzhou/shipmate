"""SEC10 — 重放低 generation / 同 release_id 异哈希 / 失败 release 隔离。

判定：
  * 低 generation 清单被拒（exit 3 / ERR_MANIFEST_UNAUTHORIZED）；
  * 同 release_id 携不同 manifest_hash 被拒（exit 3），不触发副作用；
  * 失败 release_id 经连续轮询驻留在 failed_release_ids，跳过重试不死循环。
"""

from __future__ import annotations

from harness import deploy_fixture
from harness.process import read_json, run
from harness.release_fixture import make_release_fixture

CASE = {
    "id": "SEC10",
    "suite": "sec",
    "title": "低 generation/同号异哈希拒绝 + 失败版本隔离不死循环",
    "needs": ["deployer", "templates", "scripts"],
}


def run_case(ctx) -> None:
    home = deploy_fixture.stand_up_deployer_home(
        ctx.cfg, ctx.cfg.stage_dir / "fixtures" / "sec10-deployer-home",
        app_repo_id="12345678", ops_repo_id="424242", workflow_id="7")

    image = f"{home['image_prefix']}student-app@sha256:{'a' * 64}"

    # ---- Leg A: lower generation is rejected -----------------------------
    deploy_fixture.write_state(home["state_dir"], generation=5)
    low = deploy_fixture.make_manifest(
        release_id="sec10-low", generation=4, image=image,
        source_repo_id=home["app_repo_id"], config_revision="prod-cfg-acceptance",
        ops_commit="c" * 40)
    r1 = _apply(ctx, home, "low-generation", low, [], approve_success=True)
    out = r1.combined()
    ctx.res.require("sec10.low_generation.rejected",
                    r1.exit_code == 3 and "ERR_MANIFEST_UNAUTHORIZED" in out,
                    "exit 3 + ERR_MANIFEST_UNAUTHORIZED",
                    f"exit {r1.exit_code} {out[:200]}")

    # ---- Leg B: same release_id with divergent hash -----------------------
    deploy_fixture.write_state(home["state_dir"], generation=5,
                               active_release_id="sec10-same",
                               active_manifest_hash="f" * 64)
    same = deploy_fixture.make_manifest(
        release_id="sec10-same", generation=6, image=image,
        source_repo_id=home["app_repo_id"], config_revision="prod-cfg-acceptance",
        ops_commit="c" * 40)
    r2 = _apply(ctx, home, "same-release-diff-hash", same, [], approve_success=True)
    out2 = r2.combined()
    ctx.res.require("sec10.same_release_divergent_hash.rejected",
                    r2.exit_code == 3 and "ERR_MANIFEST_UNAUTHORIZED" in out2,
                    "exit 3 + ERR_MANIFEST_UNAUTHORIZED",
                    f"exit {r2.exit_code} {out2[:200]}")

    # ---- Leg C: failed release id is skipped, not retried in a loop -------
    deploy_fixture.write_state(home["state_dir"], generation=5,
                               failed_release_ids=["sec10-failed"])
    failed = deploy_fixture.make_manifest(
        release_id="sec10-failed", generation=6, image=image,
        source_repo_id=home["app_repo_id"], config_revision="prod-cfg-acceptance",
        ops_commit="c" * 40)
    r3 = _apply(ctx, home, "failed-release-skip", failed, [], approve_success=True)
    out3 = r3.combined()
    ctx.res.require("sec10.failed_release.skip",
                    r3.exit_code == 0 and "isolated" in out3,
                    "exit 0 + isolated 信息", f"exit {r3.exit_code} {out3[:240]}",
                    "失败版本必须跳过重试，不进入网络核验/部署循环")
    state = read_json(home["state_dir"] / "state.json") or {}
    ctx.res.require("sec10.failed_release.still_isolated",
                    "sec10-failed" in (state.get("failed_release_ids") or []),
                    "failed_release_ids 保留隔离记录",
                    str(state.get("failed_release_ids")))


def _apply(ctx, home, name, manifest, prod_entries, approve_success):
    fix = make_release_fixture()
    fix.approve_success = approve_success
    for prod in prod_entries:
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
