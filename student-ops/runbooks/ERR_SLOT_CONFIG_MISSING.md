# ERR_SLOT_CONFIG_MISSING — 宿主缺少 config_revision 配置

> 域：Deployer ｜ 级别：P2_WARN ｜ 发布中止，候选未启动
> 手册路径：`student-ops/runbooks/ERR_SLOT_CONFIG_MISSING.md`

## 一、现象判定

- `/etc/student-app/config/<config_revision>.yaml` 不存在，或不在 `host-policy.allowed_config_revisions` 白名单
- Deployer 拒绝启动候选槽位
- 线上零变更

## 二、只读诊断

```bash
# 事件流与告警队列（只读）
sudo tail -n 40 /var/lib/student-deployer/deploy-events.jsonl | jq -c 'select(.err_code == "ERR_SLOT_CONFIG_MISSING")'
sudo tail -n 20 /var/lib/student-deployer/alerts.jsonl | jq -c 'select(.err_code == "ERR_SLOT_CONFIG_MISSING")'
sudo jq -r '.allowed_config_revisions[]' /etc/student-app/host-policy.json
sudo ls -l /etc/student-app/config/
sudo jq -r .config_revision /var/lib/student-deployer/journal.json 2>/dev/null || true
```

## 三、恢复步骤

1. 按评审流程新增该 `config_revision` 配置文件（`0444`、只读挂载），并在 `host-policy.json` 白名单登记
2. 等待 Timer 重试本轮发布
3. 确认容器内 `/run/config/app.yaml` 内容与预期一致

## 四、禁止操作

- 禁止把配置内联进镜像绕过宿主配置契约
- 禁止改模板增加可覆盖配置字段
- 禁止改名成已存在 revision 冒充
