# ERR_HOST_DISK_USAGE_HIGH — 宿主磁盘余量不足

> 域：Notifier/告警 ｜ 级别：P1_HIGH ｜ 预防写满导致备份 / WAL 失败
> 手册路径：`student-ops/runbooks/ERR_HOST_DISK_USAGE_HIGH.md`

## 一、现象判定

- 根分区或 `/var/lib/docker` 余量低于阈值
- 继续推进会写坏 `journal.json` 或备份产物
- 可能伴随 `ERR_STATE_DAMAGED`

## 二、只读诊断

```bash
# 事件流与告警队列（只读）
sudo tail -n 40 /var/lib/student-deployer/deploy-events.jsonl | jq -c 'select(.err_code == "ERR_HOST_DISK_USAGE_HIGH")'
sudo tail -n 20 /var/lib/student-deployer/alerts.jsonl | jq -c 'select(.err_code == "ERR_HOST_DISK_USAGE_HIGH")'
df -h / /var/lib/docker /var/lib/student-backup
sudo du -sh /var/lib/docker/* 2>/dev/null | sort -h | tail -5
sudo docker system df
```

## 三、恢复步骤

1. 保留 `active` / `previous` 两版镜像，清理其余镜像层与构建缓存
2. 按 `RETENTION_DAYS` 清理过期备份产物；`journalctl --vacuum-size` 清理日志
3. 扩容或迁移大数据目录后复核余量
4. 确认备份仍成功后再恢复发布

## 四、禁止操作

- 禁止删除 `state.json` / `journal.json` 腾空间
- 禁止删除 `active` / `previous` 正在使用的镜像
- 禁止绕过保留策略清空备份目录
