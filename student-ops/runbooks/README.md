# runbooks/ — 错误码值守排障手册索引

本目录按 [`implementation.md`](../../implementation.md) 第二节的全局统一错误码字典建立
一一对应的值守操作手册，覆盖 **100%** 错误码/状态码。`cmd/notifier` 的独立人类告警载荷
固定携带 `runbook_path = student-ops/runbooks/<err_code>.md`（OPS02 判据之一），排障者
从任何告警都能按路径直达本目录对应手册。

## 一、错误码 → 手册总索引

| err_code | 域 | 退出码 / 状态 | 告警级别 | 手册 |
| --- | --- | --- | --- | --- |
| `ALREADY_APPLIED` | Deployer | `0`（幂等） | 无（正常态） | [`ALREADY_APPLIED.md`](./ALREADY_APPLIED.md) |
| `AUTO_ROLLBACK_COMPLETED` | Notifier | — | `P1_HIGH` 必达 | [`AUTO_ROLLBACK_COMPLETED.md`](./AUTO_ROLLBACK_COMPLETED.md) |
| `ERR_ALERT_SPOOL_FAILED` | Notifier | `5`（CLI） | `P0_CRITICAL` 必达 | [`ERR_ALERT_SPOOL_FAILED.md`](./ERR_ALERT_SPOOL_FAILED.md) |
| `ERR_AUDIT_UNAVAILABLE` | Broker | HTTP 503 Fail-Closed | `P0_CRITICAL` 必达 | [`ERR_AUDIT_UNAVAILABLE.md`](./ERR_AUDIT_UNAVAILABLE.md) |
| `ERR_AUTH_INVALID` | Broker | HTTP 401/403 | 审计 `rejected` | [`ERR_AUTH_INVALID.md`](./ERR_AUTH_INVALID.md) |
| `ERR_BACKUP_FAILED` | Notifier | — | `P1_HIGH` 必达 | [`ERR_BACKUP_FAILED.md`](./ERR_BACKUP_FAILED.md) |
| `ERR_BACKUP_GATE_FAILED` | Deployer | `10` | `P1_HIGH` 必达 | [`ERR_BACKUP_GATE_FAILED.md`](./ERR_BACKUP_GATE_FAILED.md) |
| `ERR_CANDIDATE_REJECTED` | Deployer | `8` | `P1_HIGH` 必达 | [`ERR_CANDIDATE_REJECTED.md`](./ERR_CANDIDATE_REJECTED.md) |
| `ERR_CANDIDATE_ROLLED_BACK` | Deployer | `7` | `P1_HIGH` 必达 | [`ERR_CANDIDATE_ROLLED_BACK.md`](./ERR_CANDIDATE_ROLLED_BACK.md) |
| `ERR_CONTAINER_OOM` | Notifier | — | `P1_HIGH` 必达 | [`ERR_CONTAINER_OOM.md`](./ERR_CONTAINER_OOM.md) |
| `ERR_DEPENDENCY_DB_DOWN` | Deployer | `4` | `P0_CRITICAL` 必达 | [`ERR_DEPENDENCY_DB_DOWN.md`](./ERR_DEPENDENCY_DB_DOWN.md) |
| `ERR_HOST_DISK_USAGE_HIGH` | Notifier | — | `P2_WARN` 必达 | [`ERR_HOST_DISK_USAGE_HIGH.md`](./ERR_HOST_DISK_USAGE_HIGH.md) |
| `ERR_HOST_INODE_USAGE_HIGH` | Notifier | — | `P2_WARN` 必达 | [`ERR_HOST_INODE_USAGE_HIGH.md`](./ERR_HOST_INODE_USAGE_HIGH.md) |
| `ERR_HOST_LOCK_BUSY` | Deployer | `13` | `P2_WARN` 必达 | [`ERR_HOST_LOCK_BUSY.md`](./ERR_HOST_LOCK_BUSY.md) |
| `ERR_MANIFEST_FETCH_FAILED` | Deployer | `12` | `P2_WARN` 必达 | [`ERR_MANIFEST_FETCH_FAILED.md`](./ERR_MANIFEST_FETCH_FAILED.md) |
| `ERR_MANIFEST_UNAUTHORIZED` | Deployer | `3` | `P0_CRITICAL` 必达 | [`ERR_MANIFEST_UNAUTHORIZED.md`](./ERR_MANIFEST_UNAUTHORIZED.md) |
| `ERR_MIGRATION_BUNDLE_MISMATCH` | Migrate | `41` | `P1_HIGH` 必达 | [`ERR_MIGRATION_BUNDLE_MISMATCH.md`](./ERR_MIGRATION_BUNDLE_MISMATCH.md) |
| `ERR_MIGRATION_DRIFT_OR_TAMPER` | Migrate | `43` | `P0_CRITICAL` 必达 | [`ERR_MIGRATION_DRIFT_OR_TAMPER.md`](./ERR_MIGRATION_DRIFT_OR_TAMPER.md) |
| `ERR_MIGRATION_LOCK_BUSY` | Migrate | `42` | `P1_HIGH` 必达 | [`ERR_MIGRATION_LOCK_BUSY.md`](./ERR_MIGRATION_LOCK_BUSY.md) |
| `ERR_MIGRATION_SQL_FAILED` | Migrate | `44` | `P1_HIGH` 必达 | [`ERR_MIGRATION_SQL_FAILED.md`](./ERR_MIGRATION_SQL_FAILED.md) |
| `ERR_MIGRATION_FAILED` | Deployer | `11` | `P1_HIGH` 必达 | [`ERR_MIGRATION_FAILED.md`](./ERR_MIGRATION_FAILED.md) |
| `ERR_POLICY_PROTECTED_PATH` | Broker | HTTP 400/403 拦截 | 人工待办 | [`ERR_POLICY_PROTECTED_PATH.md`](./ERR_POLICY_PROTECTED_PATH.md) |
| `ERR_PREFLIGHT_FAILED` | Deployer | `9` | `P2_WARN` 必达 | [`ERR_PREFLIGHT_FAILED.md`](./ERR_PREFLIGHT_FAILED.md) |
| `ERR_IMAGE_PULL_FAILED` | Deployer | `9` | `P2_WARN` 必达 | [`ERR_IMAGE_PULL_FAILED.md`](./ERR_IMAGE_PULL_FAILED.md) |
| `ERR_SCHEMA_STRICT` | Broker | HTTP 400 | 审计 `rejected` | [`ERR_SCHEMA_STRICT.md`](./ERR_SCHEMA_STRICT.md) |
| `ERR_SLOT_CONFIG_MISSING` | Deployer | 发布中止 | `P2_WARN` 必达 | [`ERR_SLOT_CONFIG_MISSING.md`](./ERR_SLOT_CONFIG_MISSING.md) |
| `ERR_STATE_DAMAGED` | Deployer | Fail-Closed | `P0_CRITICAL` 必达 | [`ERR_STATE_DAMAGED.md`](./ERR_STATE_DAMAGED.md) |
| `ERR_TLS_CERT_EXPIRING` | Notifier | — | `P2_WARN` 必达 | [`ERR_TLS_CERT_EXPIRING.md`](./ERR_TLS_CERT_EXPIRING.md) |
| `ERR_WAKE_DELIVERY_FAILED` | Notifier | `5`（CLI） | `P2_WARN` 必达 | [`ERR_WAKE_DELIVERY_FAILED.md`](./ERR_WAKE_DELIVERY_FAILED.md) |
| `ERR_SESSION_CLOSED` | Notifier | — | `P2_WARN` | [`ERR_SESSION_CLOSED.md`](./ERR_SESSION_CLOSED.md) |
| `ERR_SESSION_HEAD_REWIND` | Notifier | — | `P2_WARN` | [`ERR_SESSION_HEAD_REWIND.md`](./ERR_SESSION_HEAD_REWIND.md) |
| `ERR_SESSION_POOL_EXHAUSTED` | Agent 运行时 | — | `P2_WARN` | [`ERR_SESSION_POOL_EXHAUSTED.md`](./ERR_SESSION_POOL_EXHAUSTED.md) |
| `INITIAL_DEPLOY_FAILED` | Deployer | `5` | `P1_HIGH` 必达 | [`INITIAL_DEPLOY_FAILED.md`](./INITIAL_DEPLOY_FAILED.md) |
| `ManualRequired` | Deployer | `6` | `P0_CRITICAL` 必达 | [`ManualRequired.md`](./ManualRequired.md) |
| `PRE_CUTOVER_BLOCKED` | Notifier | — | `P1_HIGH` 必达 | [`PRE_CUTOVER_BLOCKED.md`](./PRE_CUTOVER_BLOCKED.md) |

## 二、值守命名基线（本仓手册统一采用）

| 对象 | 名称 / 路径 | 来源 |
| --- | --- | --- |
| Deployer 状态目录 | `/var/lib/student-deployer/{journal.json,state.json,deploy-events.jsonl,timings.json,last-backup.json}` | `cmd/deployer`、`scripts/backup-db.sh` 固化 |
| Deployer 锁 | `/var/lock/student-deployer.lock` | `cmd/deployer` 固化 |
| systemd 单元 | `student-deployer.service` / `student-deployer.timer`（30–60s）/ `student-backup.timer`（每日） | `scripts/bootstrap.sh` 注册 |
| 蓝绿槽位 | `student-app-blue` = `127.0.0.1:18080`，`student-app-green` = `127.0.0.1:18081` | 全局固化 |
| Caddy | 运行配置 `/etc/caddy/Caddyfile`（回退备份 `Caddyfile.prev`），管理端 `localhost:2019`，模板 `/opt/student-app/templates/Caddyfile.tmpl` | 固化 |
| 宿主秘密 | `/etc/student-app/secrets/`（`0700 root:root`） | 固化 |
| 数据库咨询锁 | `pg_try_advisory_lock(78291045)`，单语句超时 `30s`，锁等待 `5s` | `student-app` `migrate` 契约 |
| PostgreSQL 容器 | 经外部网络 `student-app-db` 发现：`sudo docker ps --filter network=student-app-db`；三权分立账号 `app_rw` / `app_migrator` / `app_backup`；应用数据库名以下文发现命令为准 | `scripts/bootstrap.sh` 产出 |

```bash
# 日志/数据库只读诊断公共前置（生产宿主，root 值守会话）
PG_CID="$(sudo docker ps --filter network=student-app-db \
  --format '{{.ID}} {{.Image}}' | awk '$2 ~ /postgres/ {print $1; exit}')"
PSQL="sudo docker exec -i -e PGPASSWORD=\$(sudo cat /etc/student-app/secrets/db_migrator_password) ${PG_CID} psql -U app_migrator -Atc"
DB_NAME="$(${PSQL} -Atc "SELECT datname FROM pg_database WHERE datistemplate = false AND datname <> 'postgres' LIMIT 1")"
```

> 密码仅注入单次 `psql` 进程环境：值守会话不得把秘密回显、落日志或粘入工单。
> 诊断命令全部只读；任何写操作仅限各手册"恢复步骤"白名单元命令。

## 三、手册撰写纪律

- 每篇按固定四节：**现象判定 → 只读诊断 → 恢复步骤 → 禁止操作**；
- 恢复动作优先由 Deployer `Reconcile()` 幂等收敛完成，人工仅做环境级处置与提交新的
  `requests/prod.json`（新 `generation`）；
- 任何手册不得引入绕过 `flock`、跳过审批、直连生产库 DDL 或公网暴露 `/internal/*` 的
  操作分支；
- 与错误码字典的对应是阶段七封版门禁的一部分：新增错误码必须在同一提交内补齐
  `<ERR_CODE>.md` 并更新本索引与 `cmd/notifier` 的 `runbook_path` 映射。
