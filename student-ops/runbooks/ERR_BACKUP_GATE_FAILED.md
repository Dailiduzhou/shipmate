# ERR_BACKUP_GATE_FAILED — 发布前备份门禁失败

> 域：Deployer ｜ 级别：P1_HIGH ｜ 退出码 `10`；`expand` 迁移被硬阻断
> 手册路径：`student-ops/runbooks/ERR_BACKUP_GATE_FAILED.md`

## 一、现象判定

- 发布前快速备份失败，或备份脚本 SHA256 与 `host-policy.ops_scripts_sha256["scripts/backup-db.sh"]` 不符
- Deployer 硬阻断发布，不执行迁移与切流
- 线上旧槽位零变更

## 二、只读诊断

```bash
# 事件流与告警队列（只读）
sudo tail -n 40 /var/lib/student-deployer/deploy-events.jsonl | jq -c 'select(.err_code == "ERR_BACKUP_GATE_FAILED")'
sudo tail -n 20 /var/lib/student-deployer/alerts.jsonl | jq -c 'select(.err_code == "ERR_BACKUP_GATE_FAILED")'
sudo sha256sum /opt/student-app/scripts/backup-db.sh
sudo jq -r '.ops_scripts_sha256["scripts/backup-db.sh"]' /etc/student-app/host-policy.json
sudo cat /etc/student-app/backup.env
sudo ls -lt /var/lib/student-backup/last | head -5
```

## 三、恢复步骤

1. 先修备份本身：`backup.env`（远端 / `age` 公钥）、`app_backup` 账号、磁盘余量、远端可达性，手工跑到退出 0
2. 若脚本被改动：用仓库评审后的版本重新安装，并同步更新 `host-policy.json` 的 SHA256（走变更流程）
3. 备份可用后等待下一轮 Timer 重试发布
4. 确认 `last-backup.json` 时间戳刷新且 SHA256 已记账

## 四、禁止操作

- 禁止跳过备份门禁直接跑 `expand` 迁移
- 禁止改 SHA256 去匹配未评审脚本
- 禁止静音备份失败告警后继续发布
