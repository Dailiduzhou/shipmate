# ERR_MIGRATION_SQL_FAILED — 新增迁移执行失败（退出码 44）

> 域：Migrate ｜ 退出码：`44` ｜ 告警：`P1_HIGH` 必达；事务已回滚，release_id 隔离
> 手册路径：`student-ops/runbooks/ERR_MIGRATION_SQL_FAILED.md`

## 一、现象判定

- 一次性 `migrator` 退出码 `44`：`(current_version, target_version]` 内某条新增
  `.up.sql` 执行报错，或超过 `statement_timeout = 30s`；
- 该文件所在事务**已自动回滚**：库结构停在 `current_version`，线上旧槽位零变更；
- `deploy-events.jsonl` 记录 `err_code = ERR_MIGRATION_SQL_FAILED` 与失败文件名；
  `release_id` 进入隔离列表，不拉起候选槽位。

## 二、只读诊断

```bash
# 1) 失败文件与语句窗口
tail -n 30 /var/lib/student-deployer/deploy-events.jsonl \
  | jq -c 'select(.err_code == "ERR_MIGRATION_SQL_FAILED") | {timestamp, message}'

# 2) 库结构当前停留版本（必须等于失败前的 current_version）
PG_CID="$(sudo docker ps --filter network=student-app-db --format '{{.ID}} {{.Image}}' | awk '$2 ~ /postgres/ {print $1; exit}')"
sudo docker exec -i -e PGPASSWORD="$(sudo cat /etc/student-app/secrets/db_migrator_password)" \
  "$PG_CID" psql -U app_migrator -Atc \
  "SELECT coalesce(max(version), 0) FROM schema_migrations"

# 3) 离线复现（恢复最近备份的空白实例 + 同 digest 镜像，不碰生产库）
/opt/student-app/scripts/restore-verify.sh   # 产出 RPO/RTO 计时与实例
# 在空白实例上复跑同一 target 的 migrate 得到精确报错行

# 4) 超时型失败的语句成本
#（在空白实例上）EXPLAIN（ANALYZE 不带执行改名来源行）分析目标索引/约束构建成本
```

## 三、恢复步骤

1. 在空白实例定位错误语句（语法误用 / 缺前置依赖 / 唯一冲突 / 30s 超时不足）。
2. **修复代码而非修补现场**：该失败版本未上线、未写入 `schema_migrations`，维护者在
   `student-app` 修正该新增 `NNNN_*.up.sql` 内容并说明失败原因 → 重新三轮 CI
   （`migration-lint` + N / N−1 兼容）→ 新 `build_run_id` 与 `candidate.json` → 新
   `requests/prod.json` → 独立审批上线。
3. 超时型成本语句改为可增量的前向兼容写法（新表 + 分批回填迁移版本），不得依赖调大超时。
4. 确认被隔离的 `release_id` 不被 Timer 重试；新 release 为新 generation。

## 四、禁止操作

- 禁止在生产库人工执行该 `.up.sql"补数"（绕过一次性容器会重复且不可审计）；
- 禁止调大 `statement_timeout` / `lock_timeout` 重试同一文件；
- 禁止把失败版本文件删掉让版本号"退回"（历史序列一旦构建过即保留，修复走新构建）；
- 禁止跳过发布前备份门禁重复扩展重试。
