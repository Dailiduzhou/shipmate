# student-app/ — 标杆目标业务应用与三阶段隔离 CI 规范

本目录为标杆目标应用仓库（线上独立映射为 `student-app` GitHub 仓库，唯一安装受限 GitHub App 的仓库），采用独立 `student-app/go.mod` 管理依赖。

---

## 一、目录归属边界（Subagent Scope）

- **可写范围（Write Scope）**：`student-app/**`
- **契约对齐**：迁移静态规则对齐 [`scripts/AGENTS.md`](../scripts/AGENTS.md)（`migration-lint.py`）；线上槽位/迁移运行模板对齐 [`student-ops/AGENTS.md`](../student-ops/AGENTS.md)；产物 JSON Schema 对齐 [`PRD.md`](../PRD.md)（`candidate.json`）
- **禁止修改**：根目录控制面代码（`cmd/`、`internal/`、`agent/`、`scripts/`）及 `student-ops/`

---

## 二、单一静态二进制三子命令契约（`/app/app`）

业务运行、容器自检与数据库迁移统一编译进同一静态二进制 `/app/app`，绑定同一镜像 `@sha256:digest`：

### 1. `/app/app serve`
- 固定监听 `0.0.0.0:8080`；从 `APP_CONFIG_FILE`（默认 `/run/config/app.yaml`）读取非敏感配置，从 `DB_PASSWORD_FILE`（`/run/secrets/db_app_password`）读取 `app_rw` 密码；缺失必要配置直接非零退出。配置、连接、探活和存储错误只记录固定事件或错误码及允许字段，不输出配置值、原始错误或完整连接串。
- **严禁在 `serve` 启动或运行期自动执行任何 DDL 迁移**。
- **路由契约**：
  - `GET /livez`：纯内存返回 `200 OK`（不查数据库，防抖动引发重启风暴）；
  - `GET /readyz`：核验原子状态 `draining == false` 且 `db.PingContext`（`1s` 超时，带 `1s` 结果缓存）通过，否则返回 `503`；数据库失败首次及缓存命中均只返回 `{"status":"unavailable"}`（严禁用 `/` 返回 200 替代就绪检查）；
  - `GET /version`：返回编译期 `-ldflags` 注入的 `app_id`、`source_sha`、`build_id`（不回显环境变量）；
  - 公开业务读写 API（如 `/api/v1/tasks` 增查接口）：供真实业务与 Deployer 切流后外部入口探活验证；
  - `POST /internal/smoke`：在 `smoke_probes` 表单事务内执行带唯一 `probe_id` 的 `INSERT -> SELECT -> DELETE` 闭环（供宿主本地槽位探活使用；公网入口由宿主 Caddy 硬拦截返回 `403`）。
- **`SIGTERM` 优雅退出**：收到 `SIGTERM` 立即置 `draining = true`（`/readyz` 瞬变 `503`）→ 等待 `3s` 反向代理摘流窗口 → 调用 `http.Server.Shutdown(22s)` 排空在途请求 → 关闭 `pgxpool` 正常退出。

### 2. `/app/app healthcheck`
- 以 `1.5s` 超时请求容器本地 `http://127.0.0.1:8080/readyz`，使极简运行镜像无需安装 `curl` 或 `wget`。

### 3. `/app/app migrate`（一次性受控迁移入口）
- **参数**：`migrate --migrations-dir /app/migrations --target-version <N> --expected-tree-sha256 <HEX> --release-id <ID>`
- **元数据表**：
  ```sql
  CREATE TABLE IF NOT EXISTS schema_migrations (
      version       BIGINT PRIMARY KEY,
      name          TEXT NOT NULL,
      checksum      CHAR(64) NOT NULL,
      release_id    TEXT NOT NULL,
      execution_ms  INTEGER NOT NULL,
      applied_at    TIMESTAMPTZ NOT NULL DEFAULT NOW()
  );
  ```
- 参数不合规退出 `2`（预期树哈希必须是 64 位十六进制）。运行错误的 stdout/stderr 只输出固定阶段、错误码与非敏感元数据，不透传 YAML 或数据库错误。
- **执行步骤与精确退出码**：
  1. 按文件名升序计算 `*.up.sql` 树 SHA256，与 `--expected-tree-sha256` 不符立即退出 `41`（`ERR_MIGRATION_BUNDLE_MISMATCH`）；
  2. 用 `/run/secrets/db_migrator_password` 连接 PostgreSQL，执行会话级硬超时：`SET lock_timeout = '5s'; SET statement_timeout = '30s'; SET idle_in_transaction_session_timeout = '15s';`；
  3. 轮询获取数据库咨询锁 `SELECT pg_try_advisory_lock(78291045)`（上限 `5s`），未获锁退出 `42`（`ERR_MIGRATION_LOCK_BUSY`）；
  4. 核对 `schema_migrations` 所有历史版本 `checksum` 与镜像内文件完全一致，且当前最高版本 `<= target_version`，否则释放锁退出 `43`（`ERR_MIGRATION_DRIFT_OR_TAMPER`）；
  5. 按序在单文件独立事务内执行 `(current_version, target_version]` 的 `.up.sql` 并记录至 `schema_migrations`；SQL 失败自动回滚当前版本并退出 `44`（`ERR_MIGRATION_SQL_FAILED`）；无待执行项则零操作退出 `0`。

---

## 三、容器加固与三阶段权限隔离 CI

1. **`Dockerfile` 与 `compose.dev.yaml`**：
   - 不写 `# syntax=` 外部 frontend（buildexecd 的 buildkitd 运行在 `rootlesskit --net=none`，无法解析远端 frontend 镜像；内置 `dockerfile.v0` 已支持所需语法）；多阶段构建，基础镜像固定 `@sha256:digest`，编译阶段使用 `--mount=type=cache` 与可选国内源 `ARG`，隔离构建时 `GOPROXY_URL` 指向只读挂载中的 `file:///workspace/.shipmate-goproxy`；
   - `.dockerignore` 仅放行构建所需 Go 源码、模块清单和 `.up.sql`；剔除测试及嵌套 Git/秘密/备份路径。
   - 运行阶段剔除编译器、缓存与 `.git`，指定 `USER 10001:10001`；`compose.dev.yaml` 仅依赖无秘密 `config/example.yaml` 跑通本地 PostgreSQL 16 + `migrate` + `serve`。开发数据库采用 trust 认证，仅使用 Compose 项目专属网络，禁止复用生产 `student-app-db`。
2. **受保护验收测试 `tests/smoke/**`**：由 `CODEOWNERS` 保护，覆盖 HTTP 契约、业务读写与双版本迁移兼容断言。
3. **`.github/workflows/ci.yaml` 与 `.github/workflows/image-publish.yaml`（Action 固定 40 位 SHA，默认 `permissions: { contents: read }`）**：
   - **`pr-checks`**（`pull_request`，**严禁 `pull_request_target`**）：Go 单测、`hadolint`、`gitleaks`、`migration-lint.py`、镜像试构建，以及 **N / N−1 双版本数据库迁移兼容集成测试**（临时 PG 跑 `main` 迁移与 `main` 容器 `N-1` 读写 → 在线执行当前 PR `migrate` → 复测 `N-1` 读写正常 → 并行启动候选容器 `N` 验证双版本并发读写全绿）；
   - SQL 门禁拒绝独立 `DROP` 语句与 `ALTER TABLE` 的顶层 `DROP` 子动作（含省略 `COLUMN`）；非法 UTF-8 或未闭合词法结构以 `ERR_SQL_LEX` 拒绝。
   - **`main-verify-build`**（`push main`，只读权限）：按精确 `github.sha` 构建导出 `image-oci.tar`，执行 `trivy` 高危/严重漏洞阻断扫描，生成 SBOM 与 `migrations_sha256` 并上传 Artifact；
   - **`image-publish`**（独立受限 Job，仅授予 `packages: write`，**严禁执行 `actions/checkout` 或任何仓库脚本**）：按精确 artifact ID（`download-artifact` 的 `artifact-ids` 输入）下载 `image-oci.tar`，导入并推送至 GHCR，从 `meta.json` 生成绑定 `@sha256:digest` 的候选；产物名和文件名均为 `candidate.json`。

---

## 四、模块必测验收项

- **门禁与验收用例**：`make dev-up / smoke / dev-down`、`F05`（无 `checkout` 隔离推镜像）、`F06`、`SEC04`、`SEC06`、`DATA01`、`DATA02`（`migration-lint` 拦截 `DROP`、Checksum 漂移退出 `43`、`app_rw` 跑 DDL 被 PG 拒绝）。
