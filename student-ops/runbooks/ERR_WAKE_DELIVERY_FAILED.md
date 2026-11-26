# ERR_WAKE_DELIVERY_FAILED — CI 自修唤醒重试预算耗尽

> 域：Notifier/告警 ｜ 级别：P2_WARN ｜ 停止重试并转人工
> 手册路径：`student-ops/runbooks/ERR_WAKE_DELIVERY_FAILED.md`

## 一、现象判定

- notifier 对 AgentEngine 的唤醒重试次数达上限仍失败
- 自修流程停滞，需人工接手该 CI 失败
- 不影响生产发布与回滚路径

## 二、只读诊断

```bash
# 事件流与告警队列（只读）
sudo tail -n 40 /var/lib/student-deployer/deploy-events.jsonl | jq -c 'select(.err_code == "ERR_WAKE_DELIVERY_FAILED")'
sudo tail -n 20 /var/lib/student-deployer/alerts.jsonl | jq -c 'select(.err_code == "ERR_WAKE_DELIVERY_FAILED")'
sudo tail -n 40 /var/lib/student-notifier/spool/*.json 2>/dev/null | jq -c '{session_id,attempts,last_error}' 2>/dev/null | tail -5
systemctl status student-notifier --no-pager | head -8
```

## 三、恢复步骤

1. 确认 AgentEngine 端点可达与凭据有效
2. 人工接续该 PR 的 CI 修复（自修仅为加速手段）
3. 修复后确认失败 PR 已合并或关闭，避免反复告警

## 四、禁止操作

- 禁止手工无限重试唤醒（放大故障）
- 禁止把 CI 失败静音后继续合并
