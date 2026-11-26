# PRE_CUTOVER_BLOCKED — 切流前门禁阻断

> 域：Notifier/告警 ｜ 级别：P1_HIGH ｜ 线上零变更
> 手册路径：`student-ops/runbooks/PRE_CUTOVER_BLOCKED.md`

## 一、现象判定

- 迁移 / 校验 / 授权门禁在切流前阻断，Deployer 未执行切流
- 对外服务仍由旧槽位提供
- 告警用于让维护者尽快看到阻断原因

## 二、只读诊断

```bash
# 事件流与告警队列（只读）
sudo tail -n 40 /var/lib/student-deployer/deploy-events.jsonl | jq -c 'select(.err_code == "PRE_CUTOVER_BLOCKED")'
sudo tail -n 20 /var/lib/student-deployer/alerts.jsonl | jq -c 'select(.err_code == "PRE_CUTOVER_BLOCKED")'
sudo tail -n 60 /var/lib/student-deployer/deploy-events.jsonl | jq -c 'select(.status=="failure")'
```

## 三、恢复步骤

1. 按同批事件的 `err_code`（如 `ERR_BACKUP_GATE_FAILED` / `ERR_MIGRATION_*`）进入对应手册处置
2. 处置完成后等待下一轮 Timer
3. 阻断原因消失前不要反复手工触发发布

## 四、禁止操作

- 禁止在门禁未通过时手工切流
- 禁止把阻断状态改成 success 写回事件流
