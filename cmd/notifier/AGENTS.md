# cmd/notifier — CI 事件唤醒器与独立人类告警规范

本模块承担两项职责边界清晰的通知工作：(1) 接收 GitHub CI Webhook 验签去重后串行唤醒星源 `AgentEngine` 有界自修；(2) 作为宿主机/控制面独立人类告警出口，在完全不依赖 AgentKit 的前提下直达维护者。

---

## 一、目录归属边界（Subagent Scope）

- **可写范围（Write Scope）**：`cmd/notifier/**`
- **只读依赖（Read-Only）**：[`internal/schema`](../../internal/AGENTS.md)、[`internal/redact`](../../internal/AGENTS.md)、[`internal/events`](../../internal/AGENTS.md)
- **禁止修改**：`cmd/{broker,buildexecd,deployer}`、`agent/`、`student-app/`、`student-ops/`、`scripts/`

---

## 二、子功能 1：GitHub Webhook 验签、去重与串行自修唤醒

1. **签名与协议强校验**：
   - 限制请求体大小（≤ `1MB`），使用常量时间比较（`hmac.Equal`）核验 `X-Hub-Signature-256`；签名缺失或不匹配直接返回 HTTP `401`。
   - 提取 `X-GitHub-Delivery` UUID 写入本地持久化去重表（原子落盘），重复投递直接幂等返回 `200 OK` 不重复入队。
2. **会话精确匹配与防旧事件干扰**：
   - 仅消费 `workflow_run`（`action == "completed"` 且 `conclusion == "failure"`）事件；
   - 核对 `(repository.id, pr_number, head_sha, workflow_id)` 必须精确匹配当前活跃自修会话**最后一次提交的 `head_sha`** 与白名单 CI Workflow；
   - 旧提交的迟到失败通知、已取消/已超预算完结会话的通知、或非 `agent/*` 受管分支事件一律静默丢弃并记录结构化日志。
3. **同会话串行调度**：
   - 按 `session_id` 维度加锁串行调用星源 `AgentEngine` 恢复接口（`/v1/responses` 绑定原 `session_id` / `ksadk_resume`），传入脱敏后的事件元数据（`run_id`、`head_sha`），由运行时基于持久化 Checkpoint 继续执行；
   - **语义隔离**：CI 事件通知仅能触发 `ci_self_heal` 分支，协议上严禁映射为 MCP 人工审批通过信号。

---

## 三、子功能 2：旁路 AgentKit 的独立人类告警器

供 `cmd/deployer`、定时备份脚本与主机巡检直接调用（CLI 子命令或本地受限 Unix Socket / HTTP 接口）。`control.listen` 仅允许回环地址（`127.0.0.1` / `localhost` / `::1`），由 `RequireServe` 强制校验：非回环配置一律拒绝启动（Fail-Closed，退出码 `4`），绝不与公网 Webhook 监听复用。

1. **零 AgentKit 依赖**：直连维护者配置的飞书 / 钉钉 / 企业微信 Webhook 或 SMTP 邮件通道（带超时重试与本地失败落盘兜底），即使星源 AgentKit、模型 API 或 Broker 全部离线仍正常送达。
2. **标准化告警载荷与排障手册绑定**：
   - 必填字段：`timestamp`、`severity`（`P0_CRITICAL` | `P1_HIGH` | `P2_WARN`）、`app_id`、`environment`、`release_id`、`err_code`、脱敏摘要 `summary`、以及一一映射的 **`runbook_path`**（对应 `student-ops/runbooks/<err_code>.md`）；
   - 发出前统一经过 `internal/redact` 打码，绝不在群机器人或邮件正文中输出数据库密码、Webhook 密钥或内部完整环境变量。
3. **Deployer outbox 投递**：`notifier --config PATH drain-deployer --outbox ABSOLUTE_FILE` 由 `student-alerts.timer` 触发，只需要人类告警通道配置。先补投本地 spool，再逐行读取只追加的 `alerts.jsonl`；发出或写入 spool 后才原子保存 `.offset`。退出码 `2` 为参数错误、`4` 为配置失效、`5` 为 outbox/持久化失败。更换 outbox 时由运维同时迁移游标，不截断在用文件。
4. **必达告警场景**：
   - 部署切流前阻断、观察期自动回滚完成、`INITIAL_DEPLOY_FAILED`、`ManualRequired`（`P0_CRITICAL`）、`ERR_DEPENDENCY_DB_DOWN`；
   - 数据库迁移失败或校验阻断（退出码 `41–44`）；
   - 定时或发布前备份失败、宿主磁盘或 Inode 使用率 `> 80%`、TLS 证书剩余有效期 `< 14` 天。

---

## 四、模块必测验收项

- **门禁与验收用例**：`F09`、`DEP07`（阻断 AgentKit 网络期间触发回滚与告警正常送达）、`OPS02`（容器 OOM、磁盘/备份异常、证书临期独立告警送达且附 `err_code` 与 `runbooks/` 索引），以及 Webhook 伪造签名拒绝、重复 `delivery_id` 幂等、过期 `head_sha` 丢弃单测。
