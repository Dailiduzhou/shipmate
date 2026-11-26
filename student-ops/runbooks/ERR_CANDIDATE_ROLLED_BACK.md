# ERR_CANDIDATE_ROLLED_BACK — 切流后候选故障，已自动回退 N-1

> 域：Deployer ｜ 级别：P1_HIGH ｜ 退出码 `7`；观测窗口内自动回退
> 手册路径：`student-ops/runbooks/ERR_CANDIDATE_ROLLED_BACK.md`

## 一、现象判定

- 观察窗口内候选版本持续异常（500 / 健康检查失败），已恢复 `Caddyfile.prev` 并 `caddy reload`
- 外部入口回到 `N-1`，失败候选容器已销毁
- `release_id` 进入 `failed_release_ids`，不再自动重试

## 二、只读诊断

```bash
# 事件流与告警队列（只读）
sudo tail -n 40 /var/lib/student-deployer/deploy-events.jsonl | jq -c 'select(.err_code == "ERR_CANDIDATE_ROLLED_BACK")'
sudo tail -n 20 /var/lib/student-deployer/alerts.jsonl | jq -c 'select(.err_code == "ERR_CANDIDATE_ROLLED_BACK")'
sudo cat /var/lib/student-deployer/timings.json | jq '.[]? | select(.step=="observe_window")' 2>/dev/null | head -20
sudo cat /var/lib/student-deployer/state.json | jq '{active,previous,manual_required}'
curl -s http://127.0.0.1:18080/version; curl -s -o /dev/null -w 'internal=%{http_code}\n' https://<domain>/internal/smoke
```

## 三、恢复步骤

1. 从失败候选的事件流与容器日志定位根因（业务错误 / 依赖不可达 / 回归）
2. 在 `student-app` 修复后走新构建 + 新审批，不复用失败版本
3. 确认回退耗时 ≤120s 已入账 `timings.json` 并归档为证据
4. 若回退后 `N-1` 仍异常，按 `ManualRequired` 处理

## 四、禁止操作

- 禁止手工把失败版本重新切上去
- 禁止调整观察窗口掩盖问题
- 禁止删 `failed_release_ids` 重试同一版本
