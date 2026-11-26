# ERR_CANDIDATE_REJECTED — 切流前候选未就绪，已中止

> 域：Deployer ｜ 级别：P1_HIGH ｜ 退出码 `8`；线上零中断
> 手册路径：`student-ops/runbooks/ERR_CANDIDATE_REJECTED.md`

## 一、现象判定

- 候选槽位未通过 Docker healthy、`/readyz`、`/version`(source_sha) 或 `/internal/smoke` 之一
- Deployer 中止发布并销毁候选槽位，Caddy 仍指向旧槽位
- 该 `release_id` 进入 `failed_release_ids`

## 二、只读诊断

```bash
# 事件流与告警队列（只读）
sudo tail -n 40 /var/lib/student-deployer/deploy-events.jsonl | jq -c 'select(.err_code == "ERR_CANDIDATE_REJECTED")'
sudo tail -n 20 /var/lib/student-deployer/alerts.jsonl | jq -c 'select(.err_code == "ERR_CANDIDATE_REJECTED")'
sudo tail -n 200 /var/lib/student-deployer/deploy-events.jsonl | jq -c 'select(.release_id=="<release_id>") | {step,status,err_code,message}'
sudo docker compose -f /opt/student-app/templates/compose.slot.yaml logs --tail 120 2>/dev/null | tail -120
sudo ls -l /etc/student-app/config/ | grep <config_revision>
```

## 三、恢复步骤

1. 按事件流 `step` 定位失败点：镜像 / 配置 / 探针 / 契约 smoke
2. 镜像或配置问题：修 `student-app` 或 `config_revision` 后走新构建 + 新审批，不复用失败版本
3. 宿主资源问题（端口 / 磁盘）先按 `ERR_PREFLIGHT_FAILED` 处置
4. 确认修复后由新的 `release_id` 重新推进

## 四、禁止操作

- 禁止把失败 `release_id` 从 `failed_release_ids` 删掉重试
- 禁止手工 `caddy reload` 指向未通过探针的槽位
- 禁止只验 `/readyz` 而跳过 `/internal/smoke`
