# ERR_HOST_INODE_USAGE_HIGH — 宿主 Inode 余量不足

> 域：Notifier/告警 ｜ 级别：P1_HIGH ｜ 预防无法创建新文件
> 手册路径：`student-ops/runbooks/ERR_HOST_INODE_USAGE_HIGH.md`

## 一、现象判定

- 根分区 Inode 使用率超阈值（大量小文件 / 日志轮转残留）
- 新建临时文件与原子写会失败，可能写坏 WAL
- 需定位小文件最多的目录

## 二、只读诊断

```bash
# 事件流与告警队列（只读）
sudo tail -n 40 /var/lib/student-deployer/deploy-events.jsonl | jq -c 'select(.err_code == "ERR_HOST_INODE_USAGE_HIGH")'
sudo tail -n 20 /var/lib/student-deployer/alerts.jsonl | jq -c 'select(.err_code == "ERR_HOST_INODE_USAGE_HIGH")'
df -i /
sudo du -s --inodes /var/lib/docker /var/log /var/lib/student-backup 2>/dev/null | sort -n | tail
```

## 三、恢复步骤

1. 定位并清理小文件热点（旧日志、构建缓存、过期备份）
2. 按保留策略清理后复核 `df -i`
3. 确认原子写可用后恢复发布

## 四、禁止操作

- 禁止删除正在使用的 WAL / state 文件
- 禁止无差别清空 `/var/lib/docker`
