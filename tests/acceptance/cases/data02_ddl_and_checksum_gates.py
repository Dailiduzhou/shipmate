"""DATA02 — migration-lint 静态阻断 DROP、篡改 checksum 退出 43、
在线 `app_rw` DDL 被 PostgreSQL 42501 拒绝。
"""

from __future__ import annotations

from pathlib import Path

from harness import docker_cli as dc
from harness.process import run

CASE = {
    "id": "DATA02",
    "order": 80,
    "suite": "deploy",
    "title": "DROP COLUMN 静态拦截 / 篡改 checksum 43 / app_rw DDL 42501",
    "needs": ["deployer", "host", "docker", "pg", "scripts", "app_image",
              "registry", "templates", "host_files", "ops_release"],
}

DROP_MIGRATION = (
    "-- acceptance destructive migration probe\n"
    "ALTER TABLE tasks DROP COLUMN IF EXISTS title;\n"
)


def run_case(ctx) -> None:
    ctx.stage.ensure_pg()
    ctx.stage.ensure_registry()
    ctx.stage.ensure_app_images()

    # ---- 1. migration-lint static gate --------------------------------
    base_dir = ctx.cfg.stage_dir / "fixtures" / "data02-base"
    head_dir = ctx.cfg.stage_dir / "fixtures" / "data02-head"
    for d in (base_dir, head_dir):
        d.mkdir(parents=True, exist_ok=True)
    (base_dir / "0001_init.up.sql").write_text(
        "CREATE TABLE IF NOT EXISTS acceptance_probe (id integer);\n",
        encoding="utf-8")
    (head_dir / "0001_init.up.sql").write_text(
        (base_dir / "0001_init.up.sql").read_text(encoding="utf-8"),
        encoding="utf-8")
    (head_dir / "0002_drop_column.up.sql").write_text(DROP_MIGRATION,
                                                      encoding="utf-8")
    lint = run([str(ctx.cfg.migration_lint), "--base", str(base_dir),
               "--head", str(head_dir)], timeout=120)
    ctx.capture_proc("migration-lint", lint)
    ctx.res.require("data02.lint_drop_blocked", lint.exit_code != 0,
                    "migration-lint 非零退出", f"exit={lint.exit_code}",
                    "破坏性 DROP COLUMN 必须被静态检查拦截")

    # ---- 2. tampered schema_migrations.checksum -> migrate 43 --------
    # expand bundle 包含当前版本，避免把“高版本不在 bundle”误判为 checksum 漂移。
    app = ctx.stage.state.get("expand_image") or {}
    image_ref = app.get("ref")
    ctx.res.require("data02.prepare_app_image", bool(image_ref),
                    "expand 镜像已构建", repr(image_ref))
    tamper_version = int(app.get("target_version", 0)) - 1
    original = dc.psql_superuser(
        ctx.cfg,
        "SELECT checksum FROM schema_migrations "
        f"WHERE version = {tamper_version};",
        db=ctx.cfg.docker.app_db)
    original_checksum = ""
    for token in (original.stdout or "").split():
        if len(token) == 64 and all(c in "0123456789abcdef" for c in token):
            original_checksum = token
    ctx.res.require("data02.capture_checksum", bool(original_checksum),
                    "篡改前 checksum 已记录", repr(original.stdout)[:120])
    tamper = dc.psql_superuser(
        ctx.cfg,
        "UPDATE schema_migrations SET checksum = repeat('f', 64) "
        f"WHERE version = {tamper_version};",
        db=ctx.cfg.docker.app_db)
    ctx.capture_proc("checksum-tamper", tamper)
    ctx.res.require("data02.checksum_tampered", tamper.ok,
                    "checksum 篡改写入成功", tamper.combined()[:200],
                    "先制造漂移，再验证 migrate 的 43 分支")
    # 应用配置与迁移账号密码必须按生产契约注入：只给镜像和 network 的话
    # student-app 在参数解析阶段就以 2 退出（既不是 43 也不是 0），无法验证漂移分支。
    d = ctx.cfg.deployer
    migrate_cmd = ["docker", "run", "--rm",
                   "--network", ctx.cfg.docker.network,
                   "--user", "10001:10001",
                   "-e", "APP_CONFIG_FILE=/run/config/app.yaml",
                   "-e", "DB_PASSWORD_FILE=/run/secrets/db_migrator_password",
                   "-v", f"{Path(str(d.config_dir)).resolve()}/"
                         f"{d.base_config_revision}.yaml:/run/config/app.yaml:ro",
                   "-v", f"{Path(str(d.secrets_dir)).resolve()}/db_migrator_password:"
                         "/run/secrets/db_migrator_password:ro",
                   "--entrypoint", "/app/app", image_ref, "migrate",
                   "--migrations-dir=/app/migrations",
                   f"--target-version={app.get('target_version', 0)}",
                   f"--expected-tree-sha256={app.get('migrations_sha256', '')}",
                   "--release-id=data02-probe"]
    migrate = run(migrate_cmd, timeout=300)
    ctx.capture_proc("migrate-tamper", migrate)
    # 篡改必须复原：DATA02 排在 DATA03/DATA01 之前，残留漂移会让后续每个
    # 用例的 migrator 都以 43 失败（看起来像 SUT 坏了，其实是夹具没还原）。
    restore = dc.psql_superuser(
        ctx.cfg,
        "UPDATE schema_migrations SET checksum = '%s' "
        f"WHERE version = {tamper_version};"
        % original_checksum.replace("'", "''"),
        db=ctx.cfg.docker.app_db)
    if original_checksum:
        ctx.capture_proc("checksum-restore", restore)
        ctx.res.require("data02.checksum_restored", restore.ok,
                        "checksum 已复原", restore.combined()[:200])
    ctx.res.require("data02.checksum_drift_exit43", migrate.exit_code == 43,
                    "migrate 退出码 43", f"exit={migrate.exit_code}",
                    "expand bundle 完整时，被篡改的历史 checksum 必须以 43 阻断")
    restored_migrate = run(migrate_cmd, timeout=300)
    ctx.capture_proc("migrate-restored", restored_migrate)
    ctx.res.require("data02.restored_migrate_ok", restored_migrate.exit_code == 0,
                    "复原后同一 migrate 命令退出 0",
                    f"exit={restored_migrate.exit_code} "
                    f"out={restored_migrate.combined()[:240]}")

    # ---- 3. online app_rw DDL -> insufficient privilege (42501) ------
    password = (ctx.stage.state.get("account_passwords") or {}).get("app_rw", "")
    ddl = dc.psql(ctx.cfg,
                  "ALTER TABLE tasks ADD COLUMN ddl_probe text;",
                  db=ctx.cfg.docker.app_db, user="app_rw",
                  password=password, container=ctx.cfg.docker.pg_container)
    ctx.capture_proc("app-rw-ddl", ddl)
    ctx.res.require("data02.app_rw_ddl_denied",
                    not ddl.ok and dc.pg_sqlstate(ddl) == "42501",
                    "SQLSTATE 42501 insufficient_privilege",
                    f"exit={ddl.exit_code} sqlstate={dc.pg_sqlstate(ddl)}",
                    "在线 app_rw 仅具 DML，DDL 必须被 PostgreSQL 权限层拒绝")
