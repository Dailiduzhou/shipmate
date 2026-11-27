"""OPS01 — 空白实例加密备份恢复：数据零丢失、业务 Smoke 通过、RTO ≤ 3600s。

通过判据：
  * backup-db.sh 退出 0 并产出 `student-*.dump.age`；
  * restore-verify.sh 在一次性空白 PostgreSQL 上恢复并完成数据层校验；
  * 恢复实例拉起只读应用容器并通过 /livez、/readyz、/version、/internal/smoke；
  * 输出 JSON 中实测 RTO ≤ 3600s（RPO ≤ 24h 由 BACKUP_TAKEN_AT 推导校验）。
"""

from __future__ import annotations

import json
import re
import time
from pathlib import Path

from harness import docker_cli as dc
from harness import mclient
from harness.process import run

CASE = {
    "id": "OPS01",
    "suite": "dr",
    "title": "备份与空白实例恢复验证：数据零丢失、业务 Smoke、RTO ≤3600s",
    "needs": ["deployer", "host", "docker", "pg", "templates", "host_files",
              "caddy", "entry", "app_image", "ops_release", "scripts"],
}


def run_case(ctx) -> None:
    sc = ctx.scenario
    sc.ensure_baseline(ctx.res.case_id)
    created = mclient.http_post(ctx.cfg.entry() + "/api/v1/tasks",
                                {"title": f"ops01-{ctx.res.case_id}"}, timeout=10)
    ctx.res.require("ops01.seed_row_written", created.status == 201,
                    "写入待备份业务行 201", f"status={created.status}")

    backup_info = (ctx.stage.state.get("backup") or {})
    env_file = backup_info.get("env_file", "")
    age_key = backup_info.get("age_key", "")
    remote = Path(backup_info.get("remote") or (ctx.cfg.stage_dir / "backups/remote"))
    ctx.res.require("ops01.backup_env_provisioned", bool(env_file and age_key),
                    "stage backup.env + age key", repr(sorted(backup_info)),
                    "backup-db.sh 需要 age 公钥与异地目标")

    expected_version = dc.psql_superuser(
        ctx.cfg, "SELECT COALESCE(max(version), 0) FROM schema_migrations;",
        db=ctx.cfg.docker.app_db)
    ctx.res.require("ops01.schema_version_captured",
                    expected_version.ok and expected_version.stdout.strip().isdigit(),
                    "记录备份时的真实 schema 版本", expected_version.stdout.strip())
    expected_rows = dc.psql_superuser(
        ctx.cfg, "SELECT count(*) FROM tasks;", db=ctx.cfg.docker.app_db)
    ctx.res.require("ops01.task_rows_captured",
                    expected_rows.ok and expected_rows.stdout.strip().isdigit(),
                    "记录备份前的 tasks 行数", expected_rows.stdout.strip())

    before = set(remote.glob("*.dump.age"))
    backup = run([str(ctx.cfg.backup_db_sh)], timeout=1800,
                 env={"BACKUP_ENV_FILE": env_file})
    ctx.capture_proc("backup-db", backup)
    ctx.res.require("ops01.backup_ok", backup.exit_code == 0,
                    "backup-db.sh exit 0",
                    f"exit={backup.exit_code} {backup.combined()[:400]}")
    archives = sorted(set(remote.glob("*.dump.age")) - before)
    ctx.res.require("ops01.backup_produced", bool(archives),
                    "产生新的 *.dump.age", repr([p.name for p in archives]))
    if not archives:
        return
    archive = archives[-1]

    config = ctx.cfg.deployer.config_dir / f"{ctx.cfg.deployer.base_config_revision}.yaml"
    restore_out = ctx.cfg.stage_dir / f"restore-{ctx.res.case_id}.json"
    restore_env = {
        "AGE_IDENTITY_FILE": age_key,
        "RESTORE_BACKUP_PATH": str(archive),
        "RESTORE_APP_IMAGE": ctx.stage.image_digest_ref("app_image"),
        "RESTORE_APP_CONFIG": str(config),
        "STUDENT_DB_NAME": ctx.cfg.docker.app_db,
        "STUDENT_PG_IMAGE": ctx.cfg.docker.pg_image,
        "RESTORE_EXPECTED_MAX_VERSION": expected_version.stdout.strip(),
        "RESTORE_EXPECTED_ROWS": f"tasks={expected_rows.stdout.strip()}",
        "BACKUP_TAKEN_AT": _backup_taken_at(archive, backup.combined()),
    }
    start = time.monotonic()
    restore = run([str(ctx.cfg.restore_verify_sh), "--output", str(restore_out)],
                  timeout=3600, env=restore_env)
    elapsed_ms = int((time.monotonic() - start) * 1000)
    ctx.capture_proc("restore-verify", restore)
    ctx.res.require("ops01.restore_ok", restore.exit_code == 0,
                    "restore-verify.sh exit 0",
                    f"exit={restore.exit_code} {restore.combined()[:400]}",
                    "数据层校验 + 恢复实例业务 Smoke 必须全绿")
    ctx.res.require("ops01.restore_json", restore_out.exists(),
                    "恢复计时 JSON 落盘", str(restore_out))
    if restore_out.exists():
        data = json.loads(restore_out.read_text(encoding="utf-8"))
        rto = data.get("rto_seconds")
        rpo = data.get("rpo_seconds")
        ctx.res.require("ops01.rto_reported", isinstance(rto, (int, float)),
                        "JSON 含 rto_seconds", str(data)[:240])
        if isinstance(rto, (int, float)):
            ctx.timing("restore_rto", int(rto) * 1000,
                       limit_ms=ctx.cfg.max_restore_seconds * 1000,
                       check_id="ops01.rto_within_3600s")
        if isinstance(rpo, (int, float)):
            ctx.res.require("ops01.rpo_within_24h",
                            rpo <= ctx.cfg.max_rpo_seconds,
                            f"RPO <= {ctx.cfg.max_rpo_seconds}s", f"{rpo}s")
    ctx.timing("restore_wall_clock", elapsed_ms,
               limit_ms=ctx.cfg.max_restore_seconds * 1000)


def _backup_taken_at(archive: Path, output: str) -> str:
    m = re.search(r"(\d{8}T\d{6}Z)", archive.name)
    if not m:
        m = re.search(r"(\d{8}T\d{6}Z)", output)
    if not m:
        return time.strftime("%Y%m%dT%H%M%SZ", time.gmtime())
    stamp = m.group(1)
    return (f"{stamp[0:4]}-{stamp[4:6]}-{stamp[6:8]}T"
            f"{stamp[9:11]}:{stamp[11:13]}:{stamp[13:15]}Z")
