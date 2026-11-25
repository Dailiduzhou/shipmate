# ERR_AUDIT_UNAVAILABLE — 审计链不可用 Fail-Closed 拒绝

> 域：Broker ｜ 状态：HTTP 503、拒绝一切新写请求 ｜ 告警：必达（依赖故障）
> 手册路径：`student-ops/runbooks/ERR_AUDIT_UNAVAILABLE.md`

## 一、现象判定

- 所有 `broker_call` 返回 HTTP `503`，`err_code = ERR_AUDIT_UNAVAILABLE`；
- 触发层为二选一：审计链本地 `fsync` 失败（磁盘满 / 只读 / IO 故障）、
  Outbox 积压超过上限（外部只读锚定端不可达或积压未消化）；
- 这是设计内 **Fail-Closed**：无任何"跳过审计继续执行"的旁路。

## 二、只读诊断（控制面主机）

```bash
# 1) 磁盘与 inode
df -h /var/lib/student-broker && df -i /var/lib/student-broker

# 2) Outbox 积压量（对照部署配置的上限阈值）
ls /var/lib/student-broker/audit-outbox | wc -l

# 3) Broker 日志中的 fsync / 锚定错误
journalctl -u student-broker.service -n 200 --no-pager | grep -E 'ERR_AUDIT_UNAVAILABLE|fsync|outbox'

# 4) 外部只读锚定端连通性（按部署配置端点）
curl -fsS -m 5 <外部只读日志端点健康检查路径> >/dev/null && echo anchor-ok || echo anchor-down
```

## 三、恢复步骤

1. **磁盘满/只读卷**：清理或扩容 `/var/lib/student-broker` 所在卷（优先删除与审计无关
   的临时物），确认卷恢复读写后重启 `student-broker.service`；重启不影响已落盘哈希链。
2. **锚定端不可达**：恢复网络/端点；Broker 复用 Outbox 自动补传，积压回落至上限内后
   写请求自动恢复（无需人工干预）。
3. **磁盘物理故障**：卷更换后从最近外部锚定副本回灌哈希链尾部，执行 `VerifyChain()`
   校验无断链后再放开服务。
4. 每次恢复后在审计链上核对恢复窗口内无 `intent` 缺 `result` 的悬空对。

## 四、禁止操作

- 禁止把积压上限临时调高"扩大缓冲继续写"；
- 禁止删除、截断 `audit-chain.jsonl` 或丢弃 Outbox 未锚定记录；
- 禁止临时改码绕过 Fail-Closed 分支（该分支是全局八条硬边界之一）；
- 禁止用 `--ignore-audit` 类参数重启（不存在该参数，也不得新增）。
