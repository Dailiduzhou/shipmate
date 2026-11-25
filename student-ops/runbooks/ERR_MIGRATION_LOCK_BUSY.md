# ERR_MIGRATION_LOCK_BUSY — 数据库咨询锁等待超时（退出码 42）

> 域：Migrate ｜ 退出码：`42` ｜ 告警：`P1_HIGH` 必达；本 release_id 隔离，不拉起新槽位
> 手册路径：`student-ops/runbooks/ERR_MIGRATION_LOCK_BUSY.md`

## 一、现象判定

- 一次性 `migrator` 退出码 `42`：`pg_try_advisory_lock(78291045)` 轮询等待超过 **5s**
  未获得数据库级互斥锁；
- `deploy-events.jsonl` 记录 `err_code = ERR_MIGRATION_LOCK_BUSY`；
- 线上槽位与新版本零变更（迁移被锁前置挡下，候选容器未启动）。

## 二、只读诊断（生产宿主；PG_CID / PSQL / DB_NAME 见 README 公共前置）

```bash
# 1) 事件时间线
tail -n 30 /var/lib/student-deployer/deploy-events.jsonl | jq -c 'select(.err_code == "ERR_MIGRATION_LOCK_BUSY")'

# 2) 谁持有了咨询锁 / 长事务
$PSQL -d "$DB_NAME" -c \
 "SELECT l.pid, a.application_name, a.state, now() - a.xact_start AS xact_age, left(a.query, 120)
    FROM pg_locks l JOIN pg_stat_activity a ON a.pid = l.pid
   WHERE l.locktype = 'advisory' AND l.objid = 78291045;"

# 3) 是否存在残留一次性 migrator 容器（run --rm 语义被外部打断时可能残留）
sudo docker ps -a --filter name=migrator --format '{{.ID}} {{.Status}} {{.Names}}'

# 4) Deployer 是否持有 flock（值守不应在 Deployer 事务窗口内做任何写操作）
sudo fuser -v /var/lock/student-deployer.lock 2>/dev/null || echo "flock idle"
```

## 三、恢复步骤

1. **残留 migrator 容器**：确认 Deployer `flock` 空闲后
   `sudo docker rm -f <残留容器ID>`；随后 `deployer reconcile` 收敛 journal 并把
   release 记入失败隔离（或由 Timer 自动完成同样的收敛）。
2. **在线长事务 / 人工迁移会话**：等待其自然结束（业务事务受 30s 单语句超时约束）；
   确系人为误开的迁移会话由 DB 值守请求其退出。之后提交**新的** `requests/prod.json`
   （原 release_id 已隔离，不可重试）。
3. **双 Deployer 争抢**（曾出现两个运维同时触发）：确认 flock 释放后按 DEP04 串行语义
   重放新请求即可。
4. 恢复后确认 `deployer status` 显示活跃槽位健康、`failed_release_ids` 含本 release_id。

## 四、禁止操作

- 禁止用 `pg_advisory_unlock` 解他人会话的锁（会破坏迁移互斥语义）；
- 禁止 `kill` 生产查询"腾锁"；
- 禁止把 5s 锁等待上限或 30s 单语句超时调大来"挤过去"；
- 禁止在未获锁情况下由人工直接执行 `.up.sql`（绕开一次 migrator 的校验与审计）。
