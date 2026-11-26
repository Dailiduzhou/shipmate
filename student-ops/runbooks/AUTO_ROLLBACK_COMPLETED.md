# AUTO_ROLLBACK_COMPLETED — 观察窗口自动回滚完成

> 域：Notifier/告警 ｜ 级别：P1_HIGH ｜ 外部入口已恢复旧版本
> 手册路径：`student-ops/runbooks/AUTO_ROLLBACK_COMPLETED.md`

## 一、现象判定

- 候选版本在观察窗口内故障，自动回滚完成
- 告警附回退耗时与失败 `release_id`
- 服务已恢复，但根因未修

## 二、只读诊断

```bash
# 事件流与告警队列（只读）
sudo tail -n 40 /var/lib/student-deployer/deploy-events.jsonl | jq -c 'select(.err_code == "AUTO_ROLLBACK_COMPLETED")'
sudo tail -n 20 /var/lib/student-deployer/alerts.jsonl | jq -c 'select(.err_code == "AUTO_ROLLBACK_COMPLETED")'
sudo cat /var/lib/student-deployer/state.json | jq '{active_release_id,failed_release_ids,manual_required}'
```

## 三、恢复步骤

1. 按 `ERR_CANDIDATE_ROLLED_BACK` 手册定位根因
2. 确认 `failed_release_ids` 已含该版本，避免自动重复重试
3. 修复后走新构建与新审批

## 四、禁止操作

- 禁止手工重试失败版本
- 禁止关闭自动回滚机制继续发布
