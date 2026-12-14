# internal/ — 公共基础包规范（Foundation Packages）

本目录存放 `shipmate-core` 各守护进程共享的内部 Go 包。为支持多 Subagent 并行开发，本目录下的子包按职责严格划分归属，**禁止出现循环依赖或跨归属随意改写**。

---

## 一、子包归属与依赖分层

### 1. 零业务耦合底座包（由 `foundation` 任务归口维护）
以下四个包位于依赖图最底层，仅依赖 Go 标准库与锁定基础库（`santhosh-tekuri/jsonschema/v6`），**不依赖其他 `internal/*` 包**，供全局只读复用：
- **`internal/schema`**：严格 JSON 解码器与全量 JSON Schema 嵌件（`manifest`、`candidate`、`requests/prod`、`journal`、`deployer.state`、`deploy-events`、MCP 四动作入参）。
- **`internal/redact`**：环境变量“仅提取键名”扫描器 + 凭据/Token/私钥/连接串正则打码器 + ANSI 控制字符清洗。
- **`internal/audit`**：RFC 8785 (JCS) JSON 规范化、`sha256(prev_hash + canonical_json)` 哈希链追加写（强制 `fsync`）、持久化 Outbox 与外部只读锚定客户端。
- **`internal/events`**：`deploy-events.jsonl`、`timings.json` 结构化事件写入器与全局标准 `err_code` 枚举常量定义。

### 2. 业务守护进程专属包（归属对应守护进程 Subagent 维护）
- 归属 [`cmd/broker`](../cmd/broker/AGENTS.md)：`internal/auth`、`internal/policy`、`internal/gitops`、`internal/cifilter`
- 归属 [`cmd/buildexecd`](../cmd/buildexecd/AGENTS.md)：`internal/sandbox`、`internal/builder`
- 归属 [`cmd/deployer`](../cmd/deployer/AGENTS.md)：`internal/releaseauth`、`internal/statemachine`、`internal/caddyctl`

---

## 二、底座包实现硬契约

### 1. `internal/schema`：边界严格 JSON 解码
所有跨信任边界输入统一调用 `schema.DecodeStrict[T](r io.Reader, maxBytes int64, schemaName string)`：
1. 使用 `io.LimitReader` 强制体积上限（Broker 默认 `2 * 1024 * 1024` 字节）；
2. 第一遍用 `encoding/json.Decoder` Token 流状态机递归扫描所有 JSON Object 层级，**发现任意同层级重复键立即返回 `ERR_SCHEMA_STRICT`**（弥补标准库默认后键覆盖前键的解析歧义）；
3. 第二遍校验通过 `santhosh-tekuri/jsonschema/v6`（所有 Schema 顶层与嵌套对象均声明 `"additionalProperties": false`）；
4. 第三遍解码至目标强类型结构并开启 `DisallowUnknownFields()`，且校验解码后无尾随垃圾字节（Trailing Tokens）。

`mcp.repo.read` 用 `oneOf` 要求 `paths` 与 `workspace_diff` 恰有一项，空字符串表示读取原工作区。正负样例见 `internal/schema/schema_test.go`。

已内嵌的 Schema 注册名：`manifest`、`candidate`、`requests.prod`、`journal`（Deployer WAL）、`deployer.state`（Deployer 双版本记账）、`host-policy`（宿主固定发布策略）、`deploy-event`、`mcp.repo.read`、`mcp.sandbox.build`、`mcp.proposal.submit`、`mcp.ci.read`。Deployer 的 `journal.json` / `state.json` 自身即跨重启边界文件，写入后再读取必须经此处严格解码（篡改或字段漂移返回 `ERR_STATE_DAMAGED`）。

`host-policy` 增加两个独立可选枚举。省略 `approval_mode` 时由 releaseauth 设为 `team`，另可选 `solo`。省略 `app_profile` 时设为 `postgres-app`，另可选 `web-stateless`。空字符串、未知值和额外字段均拒绝。`manifest` 和 `requests.prod` 不接受这两个宿主字段。

### 2. `internal/audit`：JCS 哈希链与 Fail-Closed
- 单条记录结构：`seq`（单调递增 uint64）、`timestamp`（RFC3339Nano UTC）、`actor`、`session_id`、`action`、`phase`（`intent` | `result` | `rejected`）、`payload`、`prev_hash`（64 位小写 hex，首条为 64 个 `0`）、`hash`。
- 计算公式：将除 `hash` 外的字段按 **RFC 8785 (JCS)** 序列化为规范字节流 `canonical_bytes`，计算 `hash = hex(sha256(ascii(prev_hash) + canonical_bytes))`。
- `payload` 只接受启动时按动作声明的元数据：计数、布尔值、SHA 或固定枚举。没有声明的动作只能写空载荷；未声明字段、请求体、认证头、自由文本和原始错误不得入链。`actor`、`session_id` 与 `action` 由已验证的服务端会话和固定路由提供。
- **先写意图后调外部**：外部动作执行前必须完成 `intent` 记录写入并 `file.Sync()`；若磁盘写失败或 Outbox 未同步积压超过配置上限，直接返回 `ERR_AUDIT_UNAVAILABLE`，调用方必须立即拒绝请求（HTTP 503 / 非零退出）。
- 外发只使用受信配置中的 HTTPS 端点并验证证书，不跟随重定向。启动时超出元数据许可或与本地链不一致的待投递记录拒绝外发。

### 3. `internal/redact`：脱敏与防注入清洗
- 清洗模式覆盖：GitHub Token（`ghp_`、`ghs_`、`github_pat_`）、Bearer/Basic 头、PEM 私钥块、PostgreSQL DSN 密码段、云厂商 AK/SK 形态及显式注册的 Canary 样本；
- 控制字符清洗：剥离除 `\n`、`\t` 外的 ASCII 控制字符与终端转义序列（防止日志终端逃逸或提示词混淆）。

### 4. 原子文件写入辅助函数
提供通用 `AtomicWriteFile(path string, data []byte, perm os.FileMode)`：同目录创建临时文件 → 写入 → `f.Sync()` → `f.Close()` → `os.Chmod` → `os.Rename(tmp, path)` → 打开父目录执行 `dir.Sync()`。

---

## 三、验证要求

- 单测必须包含：嵌套重复 JSON 键拒绝、未知字段拒绝、2MB+1B 超限截断、JCS 浮点/转义/键序规范化向量核对、篡改历史审计行后 `VerifyChain()` 精确定位断链序号、Canary 密钥与多行 PEM 私钥打码零残留（对应 `SEC05`、`SEC08` 及 `make self-check`）。
