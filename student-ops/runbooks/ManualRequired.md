# ManualRequired — 需人工值守（自动收敛无法恢复服务）

> 域：Deployer ｜ 级别：P0_CRITICAL ｜ 退出码 `6`；自动轮询已冻结
> 手册路径：`student-ops/runbooks/ManualRequired.md`

## 一、现象判定

- 回滚时 `previous` 旧槽位亦不健康，自动收敛无法恢复服务
- `state.json` 中 `manual_required=true`，后续 Timer 轮次直接跳过
- 常与数据库不可达或双槽位同时故障并发

## 二、只读诊断

```bash
# 事件流与告警队列（只读）
sudo tail -n 40 /var/lib/student-deployer/deploy-events.jsonl | jq -c 'select(.err_code == "ManualRequired")'
sudo tail -n 20 /var/lib/student-deployer/alerts.jsonl | jq -c 'select(.err_code == "ManualRequired")'
sudo cat /var/lib/student-deployer/state.json | jq '{manual_required,manual_required_reason,active,previous}'
sudo cat /var/lib/student-deployer/journal.json 2>/dev/null | jq '{phase,in_progress,release_id}' || echo "no in-flight journal"
curl -s -o /dev/null -w 'blue=%{http_code}\n' http://127.0.0.1:18080/readyz
curl -s -o /dev/null -w 'green=%{http_code}\n' http://127.0.0.1:18081/readyz
```

## 三、恢复步骤

1. 先恢复基础依赖（数据库 / 磁盘 / 内存），使至少一个已知良好槽位可用
2. 手工切回可用版本：恢复 `Caddyfile.prev`，或按 `state.json` 的 `previous` 重建路由后 `caddy reload`
3. 确认外部入口 `/readyz`、`/version` 与 `/internal/*` 返回 403 全部正常
4. 人工处置完成后执行 `deployer apply --force` 解除冻结，并检查 `failed_release_ids`

## 四、禁止操作

- 禁止直接编辑 `state.json` 清 `manual_required`
- 禁止在双槽位都不健康时继续自动轮询
- 禁止跳过备份门禁直接跑 `expand`
