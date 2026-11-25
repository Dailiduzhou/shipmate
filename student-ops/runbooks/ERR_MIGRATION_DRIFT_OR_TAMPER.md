# ERR_MIGRATION_DRIFT_OR_TAMPER — schema_migrations 漂移或篡改（退出码 43）

> 域：Migrate ｜ 退出码：`43` ｜ 告警：`P0_CRITICAL` 必达，硬阻断发布
> 手册路径：`student-ops/runbooks/ERR_MIGRATION_DRIFT_OR_TAMPER.md`

## 一、现象判定

- 一次性 `migrator` 退出码 `43`：历史版本 `schema_migrations.checksum` 与镜像内
  迁移文件比对**发生漂移**，或库内最高版本 **高于** `migration_target_version`（出现
  未经发布链的表结构变更）；
- `deploy-events.jsonl` 记录 `err_code = ERR_MIGRATION_DRIFT_OR_TAMPER`，发布硬阻断；
- 该信号意味着数据层完整性可疑：值守权限升级，按 P0 流程处理。

## 二、只读诊断（生产宿主；PG_CID / PSQL / DB_NAME 见 README 公共前置）

```bash
# 1) 库内已应用版本与登记来源
$PSQL -d "$DB_NAME" -c \
 "SELECT version, name, checksum, release_id, applied_at FROM schema_migrations ORDER BY version"

# 2) 漂移定位：先取失败 release 资产 manifest.json 中的候选镜像 digest，
#    再在隔离环境对同 digest 镜像离线打印迁移文件哈希清单（禁止挂载任何生产库密钥）
gh api "repos/<owner>/student-ops/releases" \
  --jq '[.[] | select((.tag_name | startswith("release-prod-")) and any(.assets[]?; .name == "manifest.json"))][0].tag_name'
# （下载上述 release 的 manifest.json 资产到本地后：）
sudo docker run --rm --entrypoint sh "$(jq -r .image manifest.json)" \
  -c 'cd /app/migrations && sha256sum *.up.sql' | sort | head -40

# 3) 本学期发布事件定位最近成功上线版本
jq -r 'select(.status == "success") | "\(.timestamp) \(.release_id) \(.step)"' \
  /var/lib/student-deployer/deploy-events.jsonl | tail -20

# 4) 是否存在绕过发布链的 DDL 痕迹（连接审计如启用）
$PSQL -d "$DB_NAME" -c "SELECT pid, usename, application_name, client_addr FROM pg_stat_activity"
```

> 步骤 2 的镜像摘要在**隔离环境**执行；任何 `docker run` 禁止挂载生产库密钥。

## 三、恢复步骤

1. **取证定界**：比对漂移版本号区间，确认漂移产生时间窗；如存在最近人工直连 DDL，定位
   责任人与变更内容。
2. **决策修复路径**（P0 值守 + 维护者共同决定，全程留证）：
   - 库内结构正确、仅登记行被改：以维护者名义新增**下一版本**校正迁移并在 PR 说明因果，
     走完整 N / N−1 兼容测试、构建、请求、审批、发布链修复；
   - 库内结构被破坏：从最近有效异地备份（`last-backup.json`）起做实例级评估，必要时
     按 [`OPS01`] 恢复路径在维护窗口以备份重放。
3. 修复发布前保守确认：`restore-verify.sh` 在空白实例验证备份与目标版本兼容。
4. 结案归档：`schema_migrations` 修复前后的行内容、比较 SQL、决策记录进事件证据包
   （`evidence/`）。

## 四、禁止操作

- 禁止 `UPDATE schema_migrations SET checksum = ...` 让哈希"对上"（掩盖篡改、污染取证）；
- 禁止 `DELETE FROM schema_migrations`、手工 DDL 原地修补生产表结构；
- 禁止在定位根因前重提同内容 `requests/prod.json` 反复试探；
- 禁止把 P0 告警降级延后处理——漂移即数据层完整性事故。
