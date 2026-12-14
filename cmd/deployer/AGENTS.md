# cmd/deployer — 生产 Pull 部署器、WAL 状态机与蓝绿切流规范

本模块实现运行于生产 Linux 主机的单向拉取部署器 CLI（由 `systemd timer` 每 30–60s 触发或由管理员手工执行 `deployer apply | rollback | reconcile | status`）。

---

## 一、目录归属边界（Subagent Scope）

- **可写范围（Write Scope）**：`cmd/deployer/**`、`internal/releaseauth/**`、`internal/statemachine/**`、`internal/caddyctl/**`
- **只读依赖（Read-Only）**：[`internal/schema`](../../internal/AGENTS.md)、[`internal/events`](../../internal/AGENTS.md)、[`internal/redact`](../../internal/AGENTS.md)；运行时读取宿主固定模板（源定义见 [`student-ops/AGENTS.md`](../../student-ops/AGENTS.md)）
- **禁止修改**：`cmd/{broker,buildexecd,notifier}`、`agent/`、`student-app/`、`scripts/`
- **外部进程调用纪律**：调用 `docker`、`caddy`、备份脚本一律使用 `exec.CommandContext(ctx, bin, fixedArgs...)`，**严禁拼接 `sh -c`**；完全不依赖星源 AgentKit。

---

## 二、多重来源与不可变提交绑定核验（`internal/releaseauth`）

通过 GitHub Release Asset API（认证、`Accept: application/octet-stream`，CDN 不携带令牌）拉取 `manifest.json`，在任何镜像拉取或数据库操作前须通过以下核验。只为已提交或已隔离的版本记录 `ETag`；活跃版本收到 `304` 仍复验槽位与路由。

1. **宿主策略匹配**：`releaseauth.LoadHostPolicy` 严格解码 `/etc/student-app/host-policy.json`（未知字段/重复键/体积超限拒绝；零值脚手架中的 `app_repo_id`/`ops_repo_id`/`release_workflow_id` 必须为 `> 0` 的十进制字符串，`image_registry_prefixes` 与 `allowed_config_revisions` 不得为空），核对 `ops_repo_id`、`app_repo_id`、`release_workflow_id`、镜像仓库前缀、本地已存在的 `config_revision` 配置文件，`postgres-app` 必须固定 `ops_scripts_sha256["scripts/backup-db.sh"]`，执行前核对 SHA256；
2. **严格 Schema 与时效**：通过 `internal/schema` 严格解码（`migration_mode` 仅限 `"none"` 或 `"expand"`，图像引用必须含 `@sha256:` 64 位摘要），且当前校准时钟 `< expires_at`；
3. **审批链真实性**：两种模式均反查固定 ops 仓和 workflow 的 `main` push，核对 run ID、generation、attempt、`ops_commit` 及 `completed/success`。必须读取本次 attempt 的 Jobs，API 失败即拒绝。默认 `approval_mode=team` 要求 `approve-production` 为 `completed/success`。`solo` 也接受同次 `completed/skipped`，仅当该 Job 缺席时要求同次至少一个 `completed/success` Job。授权成功事件追加 `[approval_mode=solo]`；
4. **不可变提交内容绑定**：按不可变 SHA `ops_commit` 拉取 `student-ops` 仓该提交下的 `requests/prod.json`，逐字段核对 `app_id`、`source_sha`、`build_run_id`、`image`、`config_revision`、`migration_mode`、`migration_target_version`、`migrations_sha256` 与 `manifest.json` 100% 一致（防 Release 资产被事后替换）；
5. **单调序号与防重放**：
   - 若 `release_id` 等于当前 `state.json` 已生效版本：核对规范化 `manifest_hash` 一致且线上槽位/路由健康后直接返回 `ALREADY_APPLIED`（退出码 `0`，零副作用）；哈希不一致立即报 `ERR_MANIFEST_UNAUTHORIZED`；
   - 若 `release_id` 在 `state.failed_release_ids` 隔离列表中，直接跳过不重复重试；
   - 新发布的 `generation` 必须严格大于 `state.last_successful_generation`。

---

## 三、排他锁、WAL 状态机与崩溃自愈（`internal/statemachine`）

启动第一件事获取非阻塞/带超时主机排他文件锁 `/var/lock/student-deployer.lock`（`syscall.Flock`），串行化定时轮询与手工命令；获锁后**必先检查 `/var/lib/student-deployer/journal.json` 执行 `Reconcile()`**，收敛失败返回其错误码，不派发 `apply`/`rollback`；切流后的共享数据库断连保留 `Switched` WAL 供后续收敛。所有 `journal.json` 与 `state.json` 更新必须走原子写（临时文件 + `fsync` + `rename` + 父目录 `fsync`）。

| `journal.phase` | 正向执行步骤 | 崩溃重启后 `Reconcile()` 收敛动作 |
| --- | --- | --- |
| `Validated` | 完成上述五项授权核验，锁定 `manifest_hash` 与目标非活跃槽位（`blue:18080` 或 `green:18081`） | 尚无容器/数据库变更，清理挂起 `journal` 重新轮询 |
| `Prepared` | 校验磁盘/Inode 余量与非活跃槽位端口；占用者仅在 compose project 标签与目标槽位一致时允许回收，其他占用返回预检失败；再按精确 `@sha256:digest` 拉取候选镜像 | 清理未启动残留，安全重入 |
| `Migrating` | `none` 模式校验无待跑迁移；`expand` 模式先执行发布前快速备份门禁（`backup-db.sh`），再以宿主固定模板 `compose.migrate.yaml` 执行 `docker compose run --rm migrator`（挂载 `db_migrator_password`），迁移返回 `0` 后先持久化 WAL 完成标志并单调推进 `applied_schema_version`，再探测线上活跃旧槽位（`N-1`）`/readyz` 与业务读写正常 | 从完成标志恢复已提交的数据库版本，流量回退保留该版本。销毁残留一次性 `migrator` 容器；查迁移结果与旧槽位健康：迁移已幂等成功且旧槽位健康则清理候选待下轮幂等推进；若迁移返回 `41–44` 错误则将该 `release_id` 记入 `failed_release_ids` 并触发独立告警 |
| `CandidateReady` | 先回收目标槽位旧 compose project，再按固定模板 `compose.slot.yaml` 拉起候选；轮询通过 Docker healthy、宿主本地 `/readyz`、`/version`（核对 `source_sha`）与 `POST /internal/smoke`；切流前失败会清除已被消费的 previous 记账 | 核实 Caddy 当前路由仍指向旧槽位后，`docker compose down` 销毁非活跃候选槽位并隔离失败版本 |
| `Switching` | 备份 `Caddyfile.prev` → 读取 `/etc/student-app/profile.conf`（`tls_mode=http|internal|auto`、`cors_mode=open|allowlist`、`auto` 档必需 `external_url`、`allowlist` 档必需 `cors_origins`；未知键/重复键即拒绝）渲染新 `Caddyfile`（强制含 `@internal path /internal /internal/*` → `respond @internal 403`）→ `caddy validate` → 原子替换 → `caddy reload` | 探测真实外部入口 `/version`：已指向新槽位且健康则推进至 `Switched`；否则恢复 `Caddyfile.prev` 重载并转入 `RollingBack` |
| `Switched` | **60–120s 观察窗口**：每 5s 经真实外部入口校验 `/readyz`、公开业务读写与 `/internal/smoke` 返回 `403` | 立即探测外部入口：健康则补完剩余观察窗口并提交；若判定为候选版本故障立即转入 `RollingBack`（若判定共享 PostgreSQL 整体断连，报 `ERR_DEPENDENCY_DB_DOWN` 告警，不盲目切流） |
| `RollingBack` | 恢复 `Caddyfile.prev` 并 `caddy reload` → 经外部入口复验旧槽位 `N-1` 恢复（**检测故障至恢复 ≤120s**，**绝不执行逆向删列 SQL**）→ 销毁失败候选容器 → 写入 `failed_release_ids` 并触发独立告警 | 确保路由切回 `previous` 且旧槽位对外健康；若无历史版本记 `INITIAL_DEPLOY_FAILED`；若旧槽位亦不健康，置 `ManualRequired` 冻结自动轮询并发送最高优人工告警 |
| `Committed` | 原子更新 `state.json`（翻转 `active`/`previous` 与 `last_successful_generation`），清理旧镜像时严格保留 `active` 与 `previous` 两版 digest | 置 `in_progress=false` 完成事务收敛 |

上表的数据库、备份和业务探针适用于默认 `app_profile=postgres-app`。`web-stateless` 只接收 `migration_mode=none` 且 `migration_target_version=0`。启动和清理均使用 `compose.stateless.yaml`。本地与外部入口核对 `/readyz`、`/version` 中的 `source_sha`，外部另测 `/internal/smoke` 返回 403。观察窗口轮询就绪与封禁，失败即进入回滚，旧槽位无法恢复则冻结为 `ManualRequired`。无状态模式不探测业务读写，不判共享数据库故障。

`deployer status` 输出生效的 `approval_mode` 和 `app_profile`。状态查询与崩溃恢复均按宿主配置的蓝绿端口识别槽位。

### 1. 事件流与计时（`deploy-events.jsonl` / `timings.json`）

- 写入统一委托 `internal/events.Writer`（foundation 单点）：Schema 校验、每行 `fsync` 与 timings 聚合不在 deployer 内重复实现。
- deployer 内部状态在落盘前映射为契约状态：`success→success`、`failed→failure`、`skipped/info→success`（消息分别加 `[skipped] `/`[info] ` 前缀）；映射后 success 行若仍携带 `err_code`（如 `isolate_failed_release` 记录原始失败码），该码附入 message 并从 `err_code` 字段移除，满足「success.err_code 必空」。
- 尚未绑定 release 的主机级事件（如 `release_poll`）以固定 `release_id="host"` 落盘，因为契约要求 `release_id` 非空且匹配 `^[a-z0-9][a-z0-9._-]{0,127}$`。
- `timings.json` 使用 foundation `TimingsDoc`（per-release 聚合：`releases.<release_id>.{first_event_at,last_event_at,wall_ms,total_step_ms,failure_count,steps}`）。

### 2. 实现组成与唯一状态机

本模块只保留**一套** `internal/statemachine` 实现（`Machine.Execute/Apply/Rollback/Reconcile` 编排 + `journal.go` WAL + `state.go` 双版本记账 + `slots/docker/probes/backup/alarms/events/lock/paths/status/reconcile`），不再维护「纯 `Decide/Advance` 决策层」变体：`Reconcile()` 直接读 WAL 与真实 Caddy 路由/容器状态裁断，决策函数若与之并存会有两条收敛路径。

`journal.json` / `state.json` 的线格式分别由 `internal/schema` 的 `journal` / `deployer.state` 严格解码（`additionalProperties: false`），Go 侧 `statemachine.Journal` / `statemachine.State` 与之一一对应；反序列化失败统一返回 `ERR_STATE_DAMAGED` 并停止副作用。

### 3. 宿主环境变量覆盖（生产默认值见 `statemachine.DefaultPaths`）

| 变量 | 作用 |
| --- | --- |
| `STUDENT_DEPLOYER_STATE_DIR` | 状态目录（`state/journal/deploy-events/timings/alerts/last-backup`）；若覆盖此路径，同步调整 `student-alerts.service` 的 outbox 参数 |
| `STUDENT_DEPLOYER_LOCK_FILE` | `flock` 排他锁文件 |
| `STUDENT_DEPLOYER_HOST_POLICY` / `_PROFILE_CONF` / `_CONFIG_DIR` | host-policy、profile.conf 与 `config_revision` 目录 |
| `STUDENT_DEPLOYER_CADDYFILE` / `_TEMPLATE_DIR` | Caddyfile（`.prev/.next` 同目录派生）与宿主模板目录 |
| `STUDENT_DEPLOYER_BACKUP_SCRIPT` | 发布前快速备份脚本（默认 `/opt/student-app/scripts/backup-db.sh`，`postgres-app` 缺少 SHA256 固定值即装配失败，`web-stateless` 可省略该脚本条目） |
| `STUDENT_DEPLOYER_CADDY_BIN` / `_DOCKER_BIN` | `caddy` / `docker` 二进制 |
| `STUDENT_DEPLOYER_GITHUB_TOKEN_FILE` | GitHub 令牌文件绝对路径，只允许属主访问。文件缺失、空值、非普通文件或多条令牌使装配失败，退出 1 |
| `STUDENT_DEPLOYER_GITHUB_TOKEN` / `_GITHUB_API` | 内联 token 与 API BaseURL。内联 token 与文件方式互斥 |
| `STUDENT_DEPLOYER_OBSERVE_WINDOW_SECONDS` / `_LOG_LEVEL` | 观察窗口覆盖与日志级别 |

---

## 四、模块必测验收项

- **门禁与验收用例**：`F06`、`F07`、`F09`、`SEC09`（伪造、篡改、过期及 team 跳过审批拦截）、`SEC10`（低 `generation` 重放、同号异哈希拦截、失败版本隔离不死循环）、`DEP01–DEP07`（切流前止损、≤120s 自动回退、端口/磁盘预检、`flock` 并发互斥、三处关键窗口 `SIGKILL` 收敛、`ALREADY_APPLIED` 幂等、断连 AgentKit 独立运行）、`DATA01` & `DATA03`。
