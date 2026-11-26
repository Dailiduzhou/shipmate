# ERR_CONTAINER_OOM — 槽位容器内存超限被 OOM kill

> 域：Notifier/告警 ｜ 级别：P1_HIGH ｜ 观察窗口内按候选故障回滚
> 手册路径：`student-ops/runbooks/ERR_CONTAINER_OOM.md`

## 一、现象判定

- 应用容器内存超过 `512m` 限制被内核 OOM kill
- 若发生在观察窗口，Deployer 视为候选故障并回滚
- 可能随内存泄漏或流量突增反复出现

## 二、只读诊断

```bash
# 事件流与告警队列（只读）
sudo tail -n 40 /var/lib/student-deployer/deploy-events.jsonl | jq -c 'select(.err_code == "ERR_CONTAINER_OOM")'
sudo tail -n 20 /var/lib/student-deployer/alerts.jsonl | jq -c 'select(.err_code == "ERR_CONTAINER_OOM")'
sudo dmesg -T | grep -i -E 'oom|killed process' | tail -5
sudo docker inspect --format '{{.Name}} {{.State.OOMKilled}} {{.HostConfig.Memory}}' $(sudo docker ps -q) 2>/dev/null
sudo docker stats --no-stream
```

## 三、恢复步骤

1. 定位内存增长来源（泄漏 / 大查询 / 并发突增）并在 `student-app` 修复
2. 需临时提高上限时按 PRD 容量基线评估并走模板变更评审
3. 确认修复版本通过观察窗口后再上线

## 四、禁止操作

- 禁止在生产直接改容器 `--memory` 绕过模板
- 禁止用无限重启掩盖 OOM
- 禁止跳过观察窗口判定
