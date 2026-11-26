# cmd/broker — 错误码一览与运维口径

本文件是 `internal/policy/errors.go`、`internal/gitops/errors.go` 注释所引用的
集中错误码表。所有拒绝同时写 JCS 哈希链 `rejected` 审计；账本不可用一律
`503 ERR_AUDIT_UNAVAILABLE`（Fail-Closed）。

## 认证与会话

| 错误码 | HTTP | 触发条件 |
| --- | --- | --- |
| `ERR_AUTH_INVALID` | 401/403 | 缺失/无效/过期/已吊销 `session_token`、mTLS 身份与会话登记不符、跨会话资源引用 |

> 缺失或无效客户端证书在 TLS 握手阶段拒绝，不返回 HTTP 状态。

## 入参与策略

| 错误码 | HTTP | 触发条件 |
| --- | --- | --- |
| `ERR_SCHEMA_STRICT` | 400 | 未知字段、重复 JSON 键、超 2MB、Schema 违例、buildexecd 返回 400（配置漂移） |
| `ERR_REQUEST_INVALID` | 400 | 请求语义违例：`base_sha` 覆盖会话基准、`ci.read` 无受管 PR / workflow 不在 allowlist / head_sha 不关联 / run 不存在 |
| `ERR_POLICY_PROTECTED_PATH` | 400 | 触碰受保护控制路径、修改历史迁移、破坏性 SQL（写远端对象前拦截） |
| `ERR_POLICY_PATCH_INVALID` | 400 | 补丁非 `100644` 普通 UTF-8 文本、超大、二进制或路径形状非法 |
| `ERR_QUOTA_EXCEEDED` | 429 | 会话构建配额（默认 6 次/会话）或请求速率超限 |
| `ERR_MCP_METHOD_NOT_FOUND` | 200 / `-32601` | MCP 方法不在白名单 |

## 上游与提交

| 错误码 | HTTP | 触发条件 |
| --- | --- | --- |
| `ERR_REPO_READ_FAILED` | 502 | 仓库读取失败（哈希不符、截断 tree、symlink、超限、重定向） |
| `ERR_REPO_SUBMIT_FAILED` | 400/502 | Git Data API 建 Blob/Tree/Commit/引用/PR 任一步失败（不部分提交） |
| `ERR_SUBMIT_CAS_CONFLICT` / `ERR_HEAD_CAS_MISMATCH` | 409 | `expected_head_sha` 与受管分支当前 head 不符 |
| `ERR_UPSTREAM_UNAVAILABLE` | 502 | GitHub API 不可用/异常响应、运行日志地址或下载失败 |
| `ERR_BUILDEXECD_UNAVAILABLE` | 503/504 | `sandbox.build` 未配置 buildexecd、socket 不可达、轮询超时、响应不符合契约 |
| `ERR_BUILD_FAILED` | 502 | 构建作业终态为 `failed` |
| `ERR_BUILD_CANCELED` | 502 | 构建作业终态为 `canceled` |
| `ERR_AUDIT_UNAVAILABLE` | 503 | 哈希链 `fsync` 失败 / Outbox 积压超限 |

作业终态为 `failed` 或 `canceled` 时，JSON-RPC 的 `error.data.build` 与成功返回的构建结论同形，包含脱敏限长 `log_tail`、检查项及剩余配额。作业未提交或结果不可用时只有 `error.data.code`。

## 管理面（`BROKER_ADMIN_*`，回环 + 独立 Bearer）

| 错误码 | HTTP | 触发条件 |
| --- | --- | --- |
| `ERR_SESSION_NOT_FOUND` | 404 | 吊销/查询不存在的会话 |
| `ERR_SNAPSHOT_INVALID` | 400 | 登记快照摘要非法 |
