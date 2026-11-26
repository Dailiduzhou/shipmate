# ERR_ALERT_SPOOL_FAILED — 告警外发与落盘兜底均失败

> 域：Notifier/告警 ｜ 级别：P0_CRITICAL ｜ notifier CLI 退出码 `5`
> 手册路径：`student-ops/runbooks/ERR_ALERT_SPOOL_FAILED.md`

## 一、现象判定

- 告警通道外发失败，且本地 `alerts-undelivered/` 落盘也失败（磁盘满 / 权限）
- 维护者可能完全收不到告警，须由宿主守护补齐
- 通常与磁盘 / Inode 或权限问题同源

## 二、只读诊断

```bash
# 事件流与告警队列（只读）
sudo tail -n 40 /var/lib/student-deployer/deploy-events.jsonl | jq -c 'select(.err_code == "ERR_ALERT_SPOOL_FAILED")'
sudo tail -n 20 /var/lib/student-deployer/alerts.jsonl | jq -c 'select(.err_code == "ERR_ALERT_SPOOL_FAILED")'
df -h /var/lib/student-notifier; df -i /
sudo ls -ld /var/lib/student-notifier /var/lib/student-notifier/alerts-undelivered
sudo journalctl -u student-notifier -n 40 --no-pager
```

## 三、恢复步骤

1. 先修磁盘 / 权限，让告警能落盘（兜底优先于外发）
2. 补投 `alerts-undelivered/` 中未送达告警
3. 发一条测试告警验证通道
4. 排查外发失败原因（网络 / SMTP / 凭据）并修复

## 四、禁止操作

- 禁止清空 `alerts-undelivered/` 丢弃未送达告警
- 禁止在告警不可达状态下继续无人值守发布
