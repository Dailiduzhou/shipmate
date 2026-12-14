# cmd/broker — Proposal Broker 与 MCP 服务规范

本模块实现同舟提案控制面守护进程（Proposal Broker + Streamable HTTP MCP Server `devops-broker`）。

---

## 一、目录归属边界（Subagent Scope）

- **可写范围（Write Scope）**：`cmd/broker/**`、`internal/auth/**`、`internal/policy/**`、`internal/gitops/**`、`internal/cifilter/**`
- **只读依赖（Read-Only）**：[`internal/schema`](../../internal/AGENTS.md)、[`internal/audit`](../../internal/AGENTS.md)、[`internal/redact`](../../internal/AGENTS.md)、[`internal/events`](../../internal/AGENTS.md)；跨进程通过 RPC/HTTP 调度 `cmd/buildexecd`
- **禁止修改**：`cmd/{deployer,notifier,buildexecd}`、`agent/`、`student-app/`、`student-ops/`、`scripts/`

---

## 二、认证模型与 7 层请求处理管线

所有来自固定工具适配器的请求必须依次穿过以下 7 层管线，任一层失败立即终止并写拒绝审计：

1. **双向认证与会话核验（`internal/auth`）**：
   - 强制 TLS 1.3 + 客户端证书校验（mTLS），提取客户端服务身份 CN/SAN；
   - 校验请求头携带的短期 `session_token` 未过期、未吊销，且与服务端登记的 mTLS 调用方身份强绑定；
   - 每个 Broker 为目标仓库（默认 `student-app`）单独建立会话表，基准 `base_sha`、关联受管 PR、登记快照列表与剩余预算从该表读取，**严禁接受请求体参数指定或覆盖会话身份/仓库地址**；
   - 内部会话登记/吊销管理接口监听独立受限端口或管理角色证书，不对 MCP 工具面暴露。
2. **速率与会话配额扣减**：校验单会话构建次数上限（默认 `6` 次）与请求速率。
3. **严格 JSON 解码（`internal/schema`）**：上限 `2MB`，拒绝重复键、未知字段与 Schema 违例（返回 `ERR_SCHEMA_STRICT` / HTTP 400）。
4. **四动作白名单与策略检查（`internal/policy`）**：仅暴露以下 4 个 MCP 工具动作，无合并、推 Tag、触发 Workflow、本地 Shell 或通用 HTTP 代理能力。
5. **意图审计落盘（`internal/audit`）**：按 JCS 哈希链先写入 `intent` 并 `fsync`；审计落盘失败或 Outbox 超限立即返回 `ERR_AUDIT_UNAVAILABLE`（HTTP 503，Fail-Closed）。
6. **外部无副作用/受控 API 执行**。
7. **响应脱敏与结果审计**：响应经 `internal/redact` 过滤后返回；`intent`、`result` 和 `rejected` 只记录按动作声明的元数据，不记录认证材料、请求/响应正文或原始错误。外部日志端由受信配置指定，必须使用验证证书的 HTTPS。

---

## 三、四动作精确契约

| 动作名 | 入参（仅业务字段） | 服务端执行逻辑与硬拦截规则 | 返回内容 |
| --- | --- | --- | --- |
| `repo.read` | `paths` 或 `workspace_diff` 二选一 | 路径列表读取会话基准。工作区基于受管 PR 最新提交，首次提交前使用基准。空串读取，非空按提交策略只读预演，拒绝非普通文件、敏感内容和越限文件 | UTF-8 文件列表，最多 128 个，每个 ≤ 128 KiB，合计 ≤ 1 MiB |
| `sandbox.build` | `snapshot_id`, `preset`, `idempotency_key` | 核验快照为当前会话所有并等待作业终态 | 构建/Smoke 结论与脱敏限长日志；`failed`/`canceled` 返回 HTTP 502 且在 `error.data.build` 附同形诊断 |
| `proposal.submit` | `base_sha`, `expected_head_sha`, `title`, `body`, `unified_diff` | 见下方“纯内存 Git Tree 提交流” | 分支名 `agent/<session_id>`、新 `head_sha`、受管 PR 编号与 URL |
| `ci.read` | `run_id`（可选，默认查最新） | 核验 Workflow Run 关联当前受管 PR 最新 `head_sha` 及允许列表内的 Workflow ID；经 `internal/cifilter` 剥离 ANSI、脱敏凭据并按上限截断 | 结构化失败步骤与脱敏日志切片 |

工作区导出仅含根目录 Docker、Go、Python、Node/TS 构建清单、Go/Python/JS/TS 源码、`templates/` 下的 HTML、`static/` 下的 CSS/JS/HTML 和正向迁移。各层排除隐藏目录、`secrets`、`node_modules`、`venv` 和 `__pycache__`。仅允许 `100644` 文本，只有 Go 文件可用 AST 识别变量引用，其他文件脱敏前后字节必须相同。

### `proposal.submit` 纯内存 Git Tree 提交流（`internal/gitops` & `internal/policy`）
1. **补丁形态限制**：仅允许普通 UTF-8 文本文件（Git mode `100644`）的新增、修改、删除；直接拒绝二进制补丁、符号链接（`120000`）、子模块/gitlink（`160000`）、可执行位/权限变更（如 `100755`）、路径穿越（`..`）及绝对路径。
2. **受保护控制路径硬拦截**（返回 `ERR_POLICY_PROTECTED_PATH`）：
   - 禁止增删改：`.github/**`、`CODEOWNERS`、`policies/**`、`tests/smoke/**`、`.gitleaks*`、`.trivyignore`；
   - 对受保护配置的修改建议仅允许写入 `docs/proposals/*.md`。
3. **数据库迁移追加只读校验**：
   - 触碰 `migrations/**` 时，对比 `base_sha` 基准树：严禁修改、重命名或删除任何已存在的迁移文件；
   - 新增文件必须匹配 `^\d{4}_[a-z0-9_]+\.up\.sql$` 且版本号连续递增；
   - 内置与 `scripts/migration-lint.py` 一致的 SQL 词法剥离注释检查，阻断 `DROP`、`ALTER TABLE` 中的 `DROP` 子动作（含省略 `COLUMN`）、`TRUNCATE`、`RENAME`、改列类型及无 `DEFAULT` 的 `ADD COLUMN ... NOT NULL`。
4. **纯 API 构造与二次 Tree 复验**：
   - **严禁在 Broker 进程调用本地 `git` CLI 或检出工作目录**（彻底免疫恶意仓库 Git Hook / `.gitattributes` Filter）；
   - 通过 GitHub Git Data API（`google/go-github/v66`）读取 `base_sha` 完整 Tree，在内存中应用补丁生成候选新 Tree，**二次全量对比新旧 Tree 的所有变更路径与 mode 位**确认 100% 合规后，再创建远程 `Blob -> Tree -> Commit`；
   - 首次提交创建 `refs/heads/agent/<session_id>` 并开受管 PR；后续更新强制 CAS 核对远端当前引用等于 `expected_head_sha`（`force: false`），防止覆盖并发人工提交。
5. **GitHub App 权限约束**：仅安装于配置的受管应用仓库（`Contents: Write`、`Pull requests: Write`、`Actions: Read`），无 `student-ops` 权限，无 Ruleset bypass。

---

## 四、生产入口与配置（`cmd/broker/main.go`）

单进程守护端：以 `internal/auth.NewServerTLSConfig`（TLS 1.3 + `RequireAndVerifyClientCert`）监听，挂载 `/mcp`（MCP 四动作）与 `/livez`、`/readyz`、`/version`，`SIGTERM/SIGINT` 优雅退出（`Shutdown` 10s）。**任一必需环境变量缺失即非零退出并打印缺失项**，不猜默认值、不回退匿名连接。

| 变量 | 必需 | 说明 |
| --- | --- | --- |
| `BROKER_LISTEN_ADDR` | ✅ | 监听地址（如 `0.0.0.0:8443`） |
| `BROKER_SERVER_CERT` / `BROKER_SERVER_KEY` | ✅ | 服务端证书与私钥 PEM |
| `BROKER_CLIENT_CA` | ✅ | 受信客户端 CA PEM（同时作为 `repo.read` 出口 TLS 信任锚） |
| `BROKER_AUDIT_DIR` | ✅ | JCS 哈希链目录（链文件 `audit.jsonl`，`0600`） |
| `BROKER_REPO_OWNER` / `BROKER_GITHUB_TOKEN` | ✅ | 受管仓库 owner 与只读安装令牌（不进日志/审计） |
| `BROKER_REPO_FULL_NAME` | — | 启动会话、管理面登记和 GitHub 读写、CI 共用一个 `owner/name`，默认 `<BROKER_REPO_OWNER>/student-app`。owner 必须精确匹配，name 须匹配 `^[A-Za-z0-9._-]{1,100}$` 且不能为 `.` 或 `..`，非法配置在签发令牌前终止启动 |
| `BROKER_SESSION_ID` / `BROKER_SESSION_CLIENT_IDENTITY` / `BROKER_BASE_SHA` | ✅ | 启动时登记的受信会话（身份必须等于客户端证书 `CN`） |
| `BROKER_TOKEN_OUT` | ✅ | 签发的短期 `session_token` 原子输出文件（`0600`，调度方收取） |
| `BROKER_AUDIT_SINK` | — | 审计链外部只读锚定端点（HTTPS） |
| `BROKER_GITHUB_API_BASE` | — | GitHub API HTTPS 基址覆盖；仅用于离线回环验收夹具，生产不得设置 |
| `BROKER_BUILDEXECD_ADDR` | — | `buildexecd` unix socket 路径；与 `BROKER_BUILDEXECD_SESSIONS` **必须同时配置或同时缺省**，只配其一即启动失败 |
| `BROKER_BUILDEXECD_SESSIONS` | — | 与 `buildexecd` 共用的 `{session_id: token}` JSON 文件（每次请求现读，token ≥16 字节）；缺省时 `sandbox.build` 返回 `503 ERR_BUILDEXECD_UNAVAILABLE` |
| `BROKER_CI_WORKFLOWS` | — | `ci.read` 允许的 workflow 文件名，逗号分隔，默认 `ci.yaml`；每项必须是单段 `*.yaml`/`*.yml` |

验收命令：`go test -mod=readonly -race -count=1 ./cmd/broker/... ./internal/auth/ ./internal/gitops/`（真实子进程 + 回环 mTLS + 离线 GitHub 固件，覆盖握手拒绝、401/403、请求体覆盖与重复键 400、`repo.read` 成功与出口脱敏、缺配置退出、`SIGTERM` 退出码 0）。

---

## 四.1 受限会话登记平面（admin plane，可选启用）

F02 验收要求受信调度方能在运行时登记会话、冻结登记快照并吊销会话；该能力只经**独立回环监听**提供，MCP 工具面不可触达。

| 变量 | 说明 |
| --- | --- |
| `BROKER_ADMIN_ADDR` | 管理面监听地址，例如 `127.0.0.1:9101`。**必须是回环地址字面量**（`0.0.0.0`/私网一律启动失败） |
| `BROKER_ADMIN_PATH` | 路径前缀，默认 `/admin` |
| `BROKER_ADMIN_TOKEN` | 强制 Bearer 令牌（≥16 字符，与 MCP `session_token` 完全独立）；缺失即启动失败 |

| 方法与路径 | 语义 | 判据 |
| --- | --- | --- |
| `POST {path}/sessions` | `{session_id, repo, base_sha, client_identity?, session_ttl_seconds?}` → 签发短期 `session_token` | 严格解码（未知字段 400）；repo 不符 400；`client_identity` 必须等于受信适配器证书身份；`session_ttl_seconds` 可选，范围 0–86400（覆盖 CI 等待与多轮自修），超出即 400；重复 session 4xx；审计不可用 503 |
| `POST {path}/sessions/{id}/revoke` | 吊销会话与其 token | 未知/已过期会话 404；吊销后 MCP 立即 403 |
| `POST {path}/sessions/{id}/token` | — → 新 `session_token` | 为未吊销、未过期的会话续签短期令牌；旧令牌随即失效，已登记的快照与受管提案保持不变；会话不存在或已过期 404 |
| `POST {path}/sessions/{id}/snapshots` | `{workspace_archive_path}` → `{snapshot_id}` | 路径必须绝对、普通文件、非符号链接、≤64 MiB；**`snapshot_id = sha256(归档字节)`**，与 `buildexecd` 快照库同一内容寻址 |

管理面的每个动作都先写 `intent` 审计再执行，再写 `result`；账本不可用即 503（不产生副作用）。

---

## 五、模块必测验收项

- **门禁与安全用例**：`F01`、`F02`、`SEC01`（无合并/直推 `main`）、`SEC02`（无 `workflow_dispatch`/Tag/`ops` 权限）、`SEC03`（受保护路径与历史迁移修改拦截并记哈希链审计）、`SEC08`（无效 mTLS、吊销/跨会话 Token、重复 JSON 键、symlink/`..` 补丁、跨会话 `snapshot_id` 100% 拒绝）。
