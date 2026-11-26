# ERR_STATE_DAMAGED — 状态 / WAL 严格解码失败（含篡改）

> 域：Deployer ｜ 级别：P0_CRITICAL ｜ 停止一切副作用
> 手册路径：`student-ops/runbooks/ERR_STATE_DAMAGED.md`

## 一、现象判定

- `state.json` 或 `journal.json` 无法通过严格解码：未知字段、重复键、枚举越界或文件被截断
- Deployer 停止一切副作用，不猜测状态、不自动修复
- 常见于手工编辑、磁盘写满截断、异常断电

## 二、只读诊断

```bash
# 事件流与告警队列（只读）
sudo tail -n 40 /var/lib/student-deployer/deploy-events.jsonl | jq -c 'select(.err_code == "ERR_STATE_DAMAGED")'
sudo tail -n 20 /var/lib/student-deployer/alerts.jsonl | jq -c 'select(.err_code == "ERR_STATE_DAMAGED")'
sudo ls -l /var/lib/student-deployer/state.json /var/lib/student-deployer/journal.json 2>/dev/null
sudo jq . /var/lib/student-deployer/state.json 2>&1 | head -5
sudo jq . /var/lib/student-deployer/journal.json 2>&1 | head -5
df -h /var/lib/student-deployer
sudo dmesg -T | tail -20 | grep -i -E 'error|reset|full' || true
```

## 三、恢复步骤

1. 先确认真实线上状态：Caddy 当前上游端口、两槽位容器与镜像 digest、`deployer status`（只读）
2. 以真实状态为准重建 `state.json`：`active` 取当前路由指向槽位与其容器 digest，`previous` 取另一仍存在的槽位
3. `journal.json` 若无在途事务可直接删除（下次运行视为无 WAL）；若有在途事务，按 `cmd/deployer/AGENTS.md` 八阶段表人工裁断
4. 重建后执行 `deployer reconcile` 与 `deployer status` 复核，再恢复 Timer

## 四、禁止操作

- 禁止用 `jq` 就地改写原文件后继续跑（会掩盖根因）
- 禁止在磁盘满未处理前恢复 Timer（会再次写坏）
- 禁止凭记忆填 `generation`（必须来自已签发清单）
