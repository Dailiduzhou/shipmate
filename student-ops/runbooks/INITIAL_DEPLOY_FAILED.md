# INITIAL_DEPLOY_FAILED — 空白环境首版部署失败

> 域：Deployer ｜ 级别：P1_HIGH ｜ 退出码 `5`；无历史 `previous` 槽位可回退
> 手册路径：`student-ops/runbooks/INITIAL_DEPLOY_FAILED.md`

## 一、现象判定

- 首次部署失败：没有 `previous` 槽位，无法自动回退
- 失败候选容器已销毁，Caddy 未指向任何应用上游
- `state.json` 仍为空版本记账

## 二、只读诊断

```bash
# 事件流与告警队列（只读）
sudo tail -n 40 /var/lib/student-deployer/deploy-events.jsonl | jq -c 'select(.err_code == "INITIAL_DEPLOY_FAILED")'
sudo tail -n 20 /var/lib/student-deployer/alerts.jsonl | jq -c 'select(.err_code == "INITIAL_DEPLOY_FAILED")'
sudo docker compose -f /opt/student-app/templates/compose.slot.yaml ps
sudo ls -l /etc/student-app/config/ /etc/student-app/secrets/
sudo caddy adapt --adapter caddyfile --config /etc/caddy/Caddyfile 2>&1 | head -5 || echo "no Caddyfile (expected on first deploy)"
```

## 三、恢复步骤

1. 按失败阶段（`Prepared` / `CandidateReady` / `Switching`）修宿主前置：模板、`config_revision` 配置、秘密权限、端口占用
2. 修好后等待下一轮 Timer 自动重试同一 `release_id`（首版失败不写 `failed_release_ids`）
3. 若连续失败：先 `deployer status` 确认无残留容器与半写 Caddyfile，再重试
4. 首版成功后立即做一次加密备份，为后续 `expand` 建立门禁基线

## 四、禁止操作

- 禁止手工 `docker run` 一个容器冒充首版上线
- 禁止手工写 `state.json` 伪造 active 版本
- 禁止在首版未成功时推进 `expand` 迁移请求
