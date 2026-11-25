# ERR_AUTH_INVALID — Broker 认证/会话核验拒绝

> 域：Broker ｜ 状态：HTTP 401/403 ｜ 告警：哈希链 `rejected` 审计（非必达告警）
> 手册路径：`student-ops/runbooks/ERR_AUTH_INVALID.md`

## 一、现象判定

- Agent 会话内 `broker_call` 返回 HTTP `401/403`，`err_code = ERR_AUTH_INVALID`；
- 自修会话该轮调用终止；预算耗尽时 AgentEngine 输出人工待办；
- Broker 审计哈希链新增 `phase = rejected` 记录（触发层：缺失/无效 mTLS 客户端证书、
  过期或已吊销 `session_token`、跨会话引用资源）。

## 二、只读诊断（控制面主机）

```bash
# 1) Broker 拒绝原因与频率
journalctl -u student-broker.service -n 200 --no-pager | grep ERR_AUTH_INVALID

# 2) 审计链最近拒绝记录（含触发层与调用方身份，不含任何凭据）
tail -n 50 /var/lib/student-broker/audit-chain.jsonl \
  | jq -c 'select(.phase == "rejected") | {seq, timestamp, actor, session_id, action, payload}'

# 3) 证书时效（星源受信编排机上，适配器 mTLS 客户端证书）
openssl x509 -in <适配器客户端证书路径> -noout -enddate -checkend 86400

# 4) 控制面与编排机时钟偏差（session_token 为短期票据）
timedatectl status | grep -i synchronized
```

## 三、恢复步骤

1. **证书过期**：基础设施管理员轮换适配器 mTLS 客户端证书对，同步更新 Broker 侧 CA
   捆绑后重启 `student-broker.service`；适配器侧重载证书。
2. **`session_token` 过期/吊销**：由受信管控（会话登记管理面）对原 `session_id` 重签
   短期 token；AgentEngine 基于持久 Checkpoint 恢复原会话继续任务，不得新开会话重跑。
3. **跨会话资源引用（403）**：确认 Agent 提交参数是否引用了非本会话冻结的
   `snapshot_id` / `head_sha`；修正后由 Agent 在剩余预算内重试。
4. 恢复后抽查审计链连续性：`VerifyChain` 校验报告无断链。

## 四、禁止操作

- 禁止关闭 mTLS 强制校验、跳过 `session_token` 校验或"临时重放旧 token"刷过；
- 禁止把 mTLS 私钥、`session_token` 原文写入告警正文、工单或日志（仅可记录 SHA256 前缀）；
- 禁止用宿主 root 直连 Broker 内部会话登记管理端口手工改会话表；
- 禁止为"快速恢复"给 Agent 复制他人会话身份或跨会话借用快照。
