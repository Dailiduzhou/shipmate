# ERR_BACKUP_FAILED — 数据库加密备份失败

> 域：Notifier/告警 ｜ 级别：P1_HIGH ｜ 发布前门禁场景直接阻断发布
> 手册路径：`student-ops/runbooks/ERR_BACKUP_FAILED.md`

## 一、现象判定

- `backup-db.sh` 非零退出：只读账号、`backup.env`、远端对象存储或 `age` 公钥问题
- 定时备份失败会累计 RPO 风险；发布前场景直接阻断 `expand`
- `last-backup.json` 时间戳不再前进

## 二、只读诊断

```bash
# 事件流与告警队列（只读）
sudo tail -n 40 /var/lib/student-deployer/deploy-events.jsonl | jq -c 'select(.err_code == "ERR_BACKUP_FAILED")'
sudo tail -n 20 /var/lib/student-deployer/alerts.jsonl | jq -c 'select(.err_code == "ERR_BACKUP_FAILED")'
sudo bash /opt/student-app/scripts/backup-db.sh; echo "exit=$?"
sudo cat /etc/student-app/backup.env
PG_CID="$(sudo docker ps --filter name=postgres --format '{{.ID}}' | head -1)"
sudo docker exec -i "$PG_CID" psql -U app_backup -Atc 'select 1'
sudo ls -lt /var/lib/student-backup/last | head -3
```

## 三、恢复步骤

1. 按退出码定位：账号权限、远端可达性、`age` 公钥、磁盘余量
2. 修好后手工跑一次备份直到退出 0，并确认 `last-backup.json` 更新
3. 恢复可用前不得执行 `expand` 迁移发布
4. 核对 RPO：最近成功备份与当前时间差应 < 24h

## 四、禁止操作

- 禁止删掉失败标记当作备份成功
- 禁止跳过发布前备份门禁
- 禁止把 `app_backup` 提权成可写账号
