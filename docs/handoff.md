# 同舟（Shipmate）实现进度 Handoff

> 基线快照：2026-11-26 · `main` / `e2913ad` + 本轮离线收敛（未提交） · `make self-check` 退出码 `0`
> 关联文档：[`implementation.md`](../implementation.md) · [`PRD.md`](../PRD.md) · [`AGENTS.md`](../AGENTS.md)

---

## 一、一句话状态

**代码层（阶段一～四）实现完成，验收用例目录已补齐 22 个用例并通过离线契约门禁；SEC09/SEC10 在本机真实驱动 `cmd/deployer` 通过。真实环境门禁（F01–F10）与 DEP/DATA/OPS 实测仍未执行，需要 Docker 宿主 + 本地 registry + Caddy + 真实 GitHub 双仓。**

---

## 二、仓库基线

| 项 | 值 |
| --- | --- |
| 分支 / HEAD | `main` / `e2913ad`（本轮改动待提交） |
| 代码规模 | Go 20 个包 / ~35.6k 行；Python `agent/` 3.5k 行；脚本与验收 Python ~8k 行 |
| 离线测试 | Go 377 个 `Test*`、`agent/` 51 个 `test_*`、`tests/acceptance` 37 个 `test_*`，全部通过 |
| 离线门禁 | `make self-check` → `0`（含 `bootstrap.sh --dry-run`） |
| 验收用例 | `sec` 10 / `deploy` 10 / `dr` 2；`order` 显式排序，`DATA01` 最后执行 |
| 本地可执行验收 | `SEC09`、`SEC10` 离线 PASS（in-process GitHub Release fixture） |

---

## 三、本轮离线收敛（全部可离线验证）

1. **验收草稿转正并去重**：`tests/acceptance/drafts/`（30 个未跟踪文件）已合并为 22 个用例与 3 个 harness 模块，草稿目录删除；旧的双份实现只保留一套判据。
2. **SEC09 / SEC10 实测通过**：新增 `harness/release_fixture.py`（实现 `internal/releaseauth` 消费的 GitHub 端点）+ `harness/deploy_fixture.py`（stage 自有 deployer home）。修复了草稿中的 4 个缺陷：asset URL 相对路径、handler 绑定、`_send` 空 headers、`make_manifest` 覆盖字段。
3. **DEP/DATA/OPS 用例接线修正**：
   - `run.py` 的 `host` 能力单独建模：SEC09/10 只需 deployer 二进制，不再被 stage host 强行 skip；
   - `discover()` 支持 `CASE['order']`，`DATA01`（唯一改变 `applied_schema_version` 的用例）显式排最后；
   - `stage.migrations_tree_sha()`/`highest_migration_version()` 补齐（此前被 `_build_expand_overlay` 引用但未实现）；
   - `app_image` 记录 `migrations_sha256`/`target_version`；`baseline-init` 改为 expand 首发布，none 发布统一携带同一 target；
   - `stage_host_files` 生成 stage 专属 `backup.env` + age 密钥，Deployer 的发布前备份门禁可真实执行；
   - `reset_cluster(keep_db=)` 同时清理 Caddy 路由文件，可构造真正的空白部署面；
   - `docker_cli.run_detached()` 修正 argv 顺序（IMAGE 在容器命令之前）并支持 `entrypoint`。
4. **`student-app/Dockerfile` 去掉 `# syntax=docker/dockerfile:1`**：该指令要求解析远端 frontend 镜像，而 `buildexecd` 的 buildkitd 跑在 `rootlesskit --net=none`，必然失败；内置 `dockerfile.v0` 已支持 `--mount=type=cache`。`student-app/AGENTS.md` 同步。
5. **`scripts/restore-verify.sh` 业务 Smoke 可执行**：恢复实例在一次性内部网络上只能按容器名解析，脚本现在渲染一份私有 `app.yaml` 把 `db.host` 指向 `${PG_NAME}`，不再要求运维预造配置。
6. **`AtomicWriteFile` 六份副本收敛**：新增 `internal/atomicfile`（含缺失父目录、权限、并发撕裂读测试），audit/events/sandbox/statemachine/caddyctl/notifier 统一委托，保留原包符号避免大面积改调用点。

---

## 四、模块状态矩阵

| 模块 | 状态 | 主要落点 |
| --- | --- | --- |
| `foundation`（schema/redact/audit/events） | ✅ | 11 个内嵌 Schema；`internal/events` 强制告警码 ↔ runbook 覆盖；`internal/atomicfile` 统一原子写 |
| `broker` | ✅ | 四动作 MCP + 预算扣减 + mTLS/`session_token` + admin plane；`internal/gitops/{read,submit,ci}` |
| `sandbox-builder` | ✅（仅 local 后端） | `/v1/sandboxes`、`/v1/builds`；rootlesskit `--net=none` BuildKit；契约探针与回收 |
| `deployer` | ✅ | apply/rollback/reconcile/status；WAL + `Reconcile()` + flock + 备份门禁 + ≤120s 观察窗口 |
| `notifier` | ✅ | Webhook HMAC、`delivery_id` 去重、会话串行、告警投递/落盘、`drain-deployer`、`probe` |
| `agent`（graph/adapters/skills/analyzer） | ⚠️ 离线骨架 | 端口以 Protocol 注入；未 import `langgraph`/`ksadk`（按 `agent/AGENTS.md §2.1`） |
| `student-app` | ✅ | 三子命令 + 41–44 退出码、三探针 + `/internal/smoke`、scratch 非 root、三阶段 CI |
| `student-ops` | ✅ | 审批流水线、宿主模板、`host-policy.json`、runbooks 全码覆盖 |
| `infra-scripts` | ✅ | bootstrap / github-setup / migration-lint / backup / restore-verify |
| `acceptance` | ⚠️ 22 用例就绪，19 个待宿主实测 | `cases/` 全量就绪；SEC09/10 离线 PASS，其余需真实环境 |

---

## 五、接手必须知道的契约与边界

1. **四动作面**：`repo.read`、`proposal.submit`、`sandbox.build`、`ci.read`；生产用 `NewHandlerWithActions` 装配全部动作。
2. **先审计后副作用**：`AppendIntent → 副作用 → AppendResult`，失败 `AppendRejected`；账本不可用一律 `503 ERR_AUDIT_UNAVAILABLE`。
3. **会话与配额**：身份只来自 mTLS + `session_token`；`sandbox.build` 每会话 6 次，调用前扣减；跨会话 `snapshot_id` 403。
4. **buildexecd 双面共用信任面**：`BROKER_BUILDEXECD_SESSIONS` 与 buildexecd `-sessions` 必须指向同一份 `{session_id: token}` 文件。
5. **构建硬不变量**：`rootlesskit --net=none` 隔离 BuildKit；导出归档后 `docker load`；候选容器 `--user 10001:10001 --read-only --tmpfs /tmp:noexec,nosuid,nodev --cap-drop ALL --security-opt no-new-privileges --init`；三类容器均带 `--memory 512m --cpus 1.0 --pids-limit 128`。
6. **事件流**：`deploy-events.jsonl` 仅 `success|failure`；`skipped/info` 映射为 success 并加前缀；主机级事件 `release_id="host"`。
7. **验收 release 链**：`baseline-init` 必须是 expand（seed `state.applied_schema_version`），其余 none 发布的 `migration_target_version` 必须等于该值；`DATA01` 的 expand 会让实际 DB schema +1，但回退不提交 state，因此必须排在 suite 最后（`CASE['order']=95`）。
8. **验收 stage**：`stage_host_files` 只在 `SHIPMATE_HOST_CONF_DIR` 位于 stage 目录下时写入 fixture；生产路径布局由 `bootstrap.sh` 提供。

---

## 六、已知缺口（按优先级）

1. **真实环境验收 F01–F10 全部未执行**：需要真实 GitHub 双仓 + Ruleset + `production` 审批、KCI/构建节点、Docker 宿主、空白云主机。
2. **DEP01–07 / DATA01–03 / OPS01–02 未实测**：用例逻辑已按 SUT 契约审查并修正，但本机无 registry/Caddy/宿主 stage；`verify-deploy`/`verify-dr` 返回 `77` 是设计行为。
3. **受控正向代理与预下载阶段未实现**：只有 `internal/builder/netpolicy.go` 的拨号阻断与 `Proxy: nil`；Dockerfile 已不再依赖远端 frontend，但 buildkitd `--net=none` 仍无法拉取基础镜像/Go 模块，需先把它们预置进 BuildKit content store。
4. **KCI 后端未装配**：`internal/sandbox/kci.go` 已实现，`cmd/buildexecd` 仅装配 `local`（`-sandbox-backend != local` 启动失败）。
5. **agent 不是可运行编排**：仅离线骨架，真实 KSADK/LangGraph 绑定与 KCI 接入未做。
6. **`applied_schema_version` 首发布语义**：宿主首次部署必须是 expand；如果运维先手工迁移再以 none 首发布，Deployer 会因 state=0 拒绝。当前由验收 harness 的 release 链规避，生产 runbook 需明确要求。

---

## 七、下一步建议（按顺序）

1. 在 Docker 宿主上配好 `SHIPMATE_HOST_CONF_DIR`（stage 目录内）、本地 registry、Caddy 与 `SHIPMATE_NOTIFIER_CONFIG`，先跑 `run.py --suite deploy --case DEP06`（最短正向链路）验证 stage 接线。
2. 依次跑 DEP01→DEP07、DATA02→DATA03→DATA01，修 harness 与宿主约定的偏差。
3. `run.py --suite dr` 跑 OPS01/OPS02；OPS01 依赖 stage 生成的 age key 与 `backup.env`。
4. 真实环境 F01–F10 按 `implementation.md §三` 推进；`77` 不计为通过。
5. 若继续补功能：受控正向代理 + BuildKit 预置（第 6 节第 3 项），然后 KCI 后端接线。

---

## 八、常用命令

```bash
make self-check                     # 离线门禁（不需要真实 GitHub/docker/云主机）
make stage                          # 一次性准备 acceptance 宿主（PG/registry/镜像/fixture）
go test -race -count=1 ./...        # Go 全量
python3 -B -m unittest discover -s agent/analyzer -p 'test_*.py'
python3 -B -m unittest discover -s tests/acceptance -p 'test_*.py'

# SEC09/SEC10 可离线跑（只需 go + 本仓模板）：
SHIPMATE_STAGE_DIR=/tmp/shipmate-stage SHIPMATE_EVIDENCE_ROOT=/tmp/shipmate-ev \
SHIPMATE_TEMPLATES_DIR=$PWD/student-ops/templates \
  python3 -B tests/acceptance/run.py --suite sec --case SEC09 --case SEC10 --out /tmp/shipmate-ev

make dev-up && make smoke && make dev-down    # 本地 student-app 闭环（需 registry 可达）
make verify-sec / verify-deploy / verify-dr    # 需真实环境；环境缺失返回 77
make evidence-pack                             # 汇总 evidence/（需已有 run）
```

退出码约定：`run.py` `0` 全过 / `1` 失败 / `77` 未验证（环境缺失）。**看到 77 不等于通过。**

---

## 九、真实验证所需环境（Runbook）

本节回答「要让 `verify-sec/deploy/dr` 从 `77` 变成真实判据，需要在机器上准备什么」。
`make stage` 会把 9.3～9.5 的可自动部分做完；9.6 的 GitHub 侧与 9.5 的守护端启动必须人工准备。

### 9.1 机器与工具

| 项 | 要求 |
| --- | --- |
| 操作系统 | Linux x86_64（支持 user namespace；`rootlesskit` 依赖） |
| 容器 | Docker Engine + Compose v2；`registry:2`、`postgres:16`、`debian:12` 镜像可获取 |
| 构建 | `go 1.23.x`、`rootlesskit`、`buildkitd`、`buildctl` |
| 其他 | `python3.11+`、`openssl`、`curl`、`age` + `age-keygen`、`caddy`、`gitleaks`、`git` |
| 资源 | ≥ 4 vCPU / 8 GiB / 20 GiB 可用磁盘（候选镜像与备份） |
| Docker | 本地 registry 必须在 `insecure-registries` 中（默认 `127.0.0.1:5000`） |

### 9.2 三种验证姿态

1. **单机 acceptance stage（先做这个）**：所有路径 stage-owned，PG/registry/Caddy 都在本机；
   `make stage` 自动准备，之后 `make verify-deploy` 直接跑。
2. **生产主机姿态**：`scripts/bootstrap.sh` 安装 `/etc/student-app`、systemd、三账号 PG；
   验收只允许在非生产窗口执行回滚/`SIGKILL` 用例。
3. **真实 GitHub 双仓**：`student-app` 与 `student-ops` 两个仓库、App、Ruleset、`production` Environment。

### 9.3 目录与权限（stage 姿态）

| 路径 | 内容 | 权限 |
| --- | --- | --- |
| `$SHIPMATE_STAGE_DIR/host` | 「宿主已 staging」标记（`make stage` 写） | 目录 |
| `$SHIPMATE_HOST_CONF_DIR`（必须在 `$SHIPMATE_STAGE_DIR` 下） | `host-policy.json` / `profile.conf` / `config/*.yaml` / `secrets/` / `backup.env` / `Caddyfile`（`make stage` 写初始占位配置） | `0755` 目录 |
| `$SHIPMATE_HOST_SECRETS_DIR` | `db_app_password`、`db_migrator_password`、`db_backup_password`、`age.key` | 目录 `0700`；密码文件 `0400` |
| `$SHIPMATE_DEPLOYER_STATE_DIR` | `state.json`、`journal.json`、`deploy-events.jsonl`、`timings.json`、`alerts.jsonl`、`last-backup.json` | `0755` 目录 |
| `$SHIPMATE_DEPLOYER_LOCK` | 主机排他锁 | `0600` |
| `$SHIPMATE_TEMPLATES_DIR` | `student-ops/templates/{compose.slot.yaml,compose.migrate.yaml,Caddyfile.tmpl}` | 只读 |
| `$SHIPMATE_NOTIFIER_CONFIG` | 告警通道配置，必须 `0600` 且至少一个通道指向 harness 接收端 | `0600` |

`stage_host_files()` 只在 `SHIPMATE_HOST_CONF_DIR` 位于 stage 目录下时写 fixture；因此单机验收必须把
`SHIPMATE_HOST_CONF_DIR`/`SHIPMATE_DEPLOYER_STATE_DIR`/`SHIPMATE_DEPLOYER_LOCK` 都指到 stage 目录内，
不要复用真实的 `/etc/student-app` 与 `/var/lib/student-deployer`。

### 9.4 环境变量矩阵

**基础路径**

| 变量 | 用途 |
| --- | --- |
| `SHIPMATE_WORKSPACE` | 仓库根（默认自动推导） |
| `SHIPMATE_STAGE_DIR` | stage 根（默认 `tests/acceptance/.stage`） |
| `SHIPMATE_EVIDENCE_ROOT` | 证据根（默认 `tests/acceptance/evidence`） |
| `SHIPMATE_SOURCE_SHA` / `SHIPMATE_BUILD_RUN_ID` | 写入 `requests/prod.json` 的候选绑定值（必须是真实 40 位 SHA，缺省 `0*40` 只用于占位） |
| `SHIPMATE_APP_CONFIG_TEMPLATE` | 应用配置模板（含 `{{DB_HOST}}/{{DB_PORT}}/{{DB_NAME}}/{{DB_USER}}`） |
| `SHIPMATE_TEMPLATES_DIR` | `student-ops/templates` |

**PostgreSQL / registry / 镜像**

| 变量 | 默认 |
| --- | --- |
| `SHIPMATE_PG_CONTAINER` / `SHIPMATE_PG_IMAGE` | `student-app-postgres` / `postgres:16` |
| `SHIPMATE_PG_SUPER_PASSWORD` | stage 固定值（仅验收实例） |
| `SHIPMATE_DB_NETWORK` | `student-app-db` |
| `SHIPMATE_REGISTRY` | `127.0.0.1:5000` |
| `SHIPMATE_APP_IMAGE_NAME` / `SHIPMATE_APP_IMAGE_TAG` | `127.0.0.1:5000/student-app` / `acceptance` |

**Deployer / 外部入口**

| 变量 | 用途 |
| --- | --- |
| `SHIPMATE_EXTERNAL_ENTRY` | Caddy 外部入口（默认 `http://127.0.0.1`，`/version` 必须可达） |
| `SHIPMATE_CADDY_BIN` | caddy 二进制 |
| `SHIPMATE_BASE_CONFIG_REVISION` / `SHIPMATE_FAILURE_CONFIG_REVISION` | `prod-cfg-acceptance` / `prod-cfg-readyz-fail` |
| `SHIPMATE_MAX_ROLLBACK_S` / `SHIPMATE_MAX_RESTORE_S` / `SHIPMATE_MAX_RPO_S` | 红线，默认 `120` / `3600` / `86400` |

**Notifier / 告警**

| 变量 | 用途 |
| --- | --- |
| `SHIPMATE_ALERT_RECEIVER` | harness 接收端（默认 `127.0.0.1:17899`） |
| `SHIPMATE_NOTIFIER_CONFIG` | 通道配置；`enabled` 的通道 `webhook_url` 必须指向 `SHIPMATE_ALERT_RECEIVER` |
| `SHIPMATE_AGENTKIT_URL` | DEP07 的断连目标 |
| `SHIPMATE_AGENTKIT_BLOCK_CMD` / `SHIPMATE_AGENTKIT_UNBLOCK_CMD` | 阻断/恢复命令（DEP07 必需） |

**Broker / buildexecd（SEC01–08）**

| 变量 | 用途 |
| --- | --- |
| `SHIPMATE_BROKER_ADDR` / `SHIPMATE_BROKER_ADMIN_ADDR` / `SHIPMATE_BROKER_ADMIN_TOKEN` | MCP 面与受限 admin 面 |
| `SHIPMATE_TLS_DIR` | CA、受信客户端证书、rogue 客户端证书（`gen_pki` 生成） |
| `SHIPMATE_BUILDEXECD_SOCKET` / `SHIPMATE_BUILDEXECD_SESSIONS` | Unix socket 与会话令牌文件（broker 与 buildexecd 必须同源） |
| `SHIPMATE_BUILDEXECD_PRESET` / `SHIPMATE_BUILDEXECD_MIGRATIONS_SHA256` / `SHIPMATE_BUILDEXECD_MIGRATIONS_TARGET` | 受信预设 |
| `SHIPMATE_BUILDEXECD_POSTGRES_REF` | 契约测试用的 PG 16 镜像 digest |
| `SHIPMATE_ALLOWLIST_HOST` / `SHIPMATE_EXFIL_LISTENER` | SEC05/SEC07 的正向对照与外传监听端 |

**GitHub**

| 变量 | 用途 |
| --- | --- |
| `SHIPMATE_APP_REPO` / `SHIPMATE_APP_REPO_ID` | `owner/student-app` 与数字 ID |
| `SHIPMATE_OPS_REPO` / `SHIPMATE_OPS_REPO_ID` | `owner/student-ops` 与数字 ID |
| `SHIPMATE_RELEASE_WORKFLOW_ID` | ops 仓 `release.yaml` 的 workflow ID |
| `SHIPMATE_GH_APP_ID` / `SHIPMATE_GH_APP_KEY` / `SHIPMATE_GH_INSTALLATION_ID` | 受限 App 凭据（只安装在 app 仓） |
| `SHIPMATE_GH_APP_TOKEN` | 直接用 installation token 的替代方式 |
| `SHIPMATE_GH_APPROVER_TOKEN` | 独立审批人令牌（可选；用于自动点 `production` 审批） |
| `SHIPMATE_RELEASE_SEED` | seed 模式清单链（见 9.7） |

### 9.5 需要常驻的服务

| 服务 | 启动方式 | 验收用途 |
| --- | --- | --- |
| PostgreSQL 16 + 三账号 | `make stage` 自动创建；或 `bootstrap.sh` | 全部 DEP/DATA/OPS |
| 本地 registry `:5000` | `make stage`（需预先 `docker pull registry:2`） | 候选镜像与 expand overlay |
| Caddy | 需先以 `$SHIPMATE_HOST_CONF_DIR/Caddyfile`（`make stage` 写的 `:80 { respond 503 }` 占位）启动并监听 `:80`；之后由 Deployer 渲染并 `caddy reload` | 全部蓝绿用例 |
| `cmd/broker` | `BROKER_*` + mTLS + admin token；需 GitHub App token | SEC01/03/08 |
| `cmd/buildexecd` | `-sandbox-backend local` + unix socket + sessions 文件 | SEC05/06/07 |
| `cmd/notifier` | `SHIPMATE_NOTIFIER_CONFIG` 指向 harness 接收端 | DEP07/OPS02 |
| `cmd/deployer` | 由 harness 逐用例调用，无需常驻 | DEP/DATA/OPS |

### 9.6 GitHub 侧必须准备好的内容

1. **GitHub App**：只安装 `student-app`；权限至少 `contents: read`、`pull_requests: write`、`actions: read`、`metadata: read`；**不得**安装 `student-ops`。
2. **`student-app` main Ruleset**：要求 PR、CODEOWNERS 审查、必需状态检查、禁止 force push/删除分支。
3. **`student-ops`**：`release.yaml` 工作流 + `production` Environment（required reviewers，审批人不得是提交者）。
4. **独立审批身份**：`SHIPMATE_GH_APPROVER_TOKEN` 对应的账号必须能点 `production` 审批，且与 App/提交者不同。
5. **候选镜像**：真实发布链要求 `student-app` CI 产出的 `candidate.json` 与镜像 digest；验收 stage 会自建一个等价候选镜像，但 DEP/DATA 的真实性以此为准。
6. **审计与证据**：SEC01/02 依赖原始 403/422 响应，SEC09/10 依赖真实 Release 资产；保留所有原始响应。

### 9.7 Release 链：github 模式 vs seed 模式（关键约束）

- **github 模式（DEP/DATA 推荐）**：`ReleaseFactory.mint(scenario)` 会真实提交 `requests/prod.json` → PR → 合并 → 触发
  `release.yaml` → 等待 `production` 审批 → 读取 `manifest.json` Release 资产。每个场景产生一个新的 Release 资产，
  因此 `deployer apply` 每次拉到的最新资产就是该场景。
- **seed 模式**：`SHIPMATE_RELEASE_SEED` 只记录**已经真实发布过**的审批链；Deployer 仍然从 GitHub（或
  `SHIPMATE_DEPLOYER_GITHUB_API` 指向的 fixture）拉取**最新** Release 资产，本地的 seed 文件不会发布任何东西。
  因此 seed 模式要求运维按用例顺序预发布 `baseline-init → good-none → fault-readyz → ...` 的资产链，否则用例会
  部署到上一个场景的 manifest。
- **首发布语义**：`baseline-init` 必须是 `migration_mode=expand`（只有 expand 会写 `applied_schema_version`）；
  后续 none 发布的 `migration_target_version` 必须等于该值。`DATA01` 会推进实际 DB schema 但回退不提交 state，
  因此它在 suite 中排最后（`CASE['order']=95`）。

### 9.8 启动顺序与命令

```bash
# 1) 准备宿主（PG/registry/镜像/fixture/PKI/backup.env；失败返回 77 并给出缺项）
export SHIPMATE_STAGE_DIR=/srv/shipmate-stage
export SHIPMATE_HOST_CONF_DIR=$SHIPMATE_STAGE_DIR/conf
export SHIPMATE_HOST_SECRETS_DIR=$SHIPMATE_STAGE_DIR/conf/secrets
export SHIPMATE_DEPLOYER_STATE_DIR=$SHIPMATE_STAGE_DIR/deployer
export SHIPMATE_DEPLOYER_LOCK=$SHIPMATE_STAGE_DIR/deployer/deployer.lock
export SHIPMATE_TEMPLATES_DIR=$PWD/student-ops/templates
export SHIPMATE_NOTIFIER_CONFIG=/etc/student-app/notifier.json   # 0600，指向 127.0.0.1:17899
export SHIPMATE_AGENTKIT_URL=... SHIPMATE_AGENTKIT_BLOCK_CMD=... SHIPMATE_AGENTKIT_UNBLOCK_CMD=...
make stage

# 2) 按套件跑（SEC09/SEC10 不需要 stage）
make verify-sec
make verify-deploy
make verify-dr

# 3) 单用例调试（推荐先 DEP06 验证 stage 接线）
python3 -B tests/acceptance/run.py --suite deploy --case DEP06
python3 -B tests/acceptance/run.py --suite deploy --case DEP01 --case DEP02
python3 -B tests/acceptance/run.py --suite dr --case OPS01

# 4) 归档
make evidence-pack
```

注意：`make stage` 不会启动 broker/buildexecd/notifier；SEC01–08 与 DEP07/OPS02 需要按 9.5 单独启动并配置。
`SHIPMATE_STAGE_DIR/host` 由 `make stage` 写入，缺失时 DEP/DATA/OPS 全部按环境缺口返回 `77`；`make stage` 不启动 Caddy，需运维以占位配置启动并监听 `:80`。

### 9.9 F01–F10 与验收产物的对应

| 门禁 | 主要验证方式 | 产物 |
| --- | --- | --- |
| F01 未审批不出 Release | 真实 ops 仓 `release.yaml` + `production` 审批；SEC09 负例 | `evidence/.../summary.json`、原始 GitHub 响应 |
| F02 mTLS/session/严格 JSON | `SEC01`、`SEC08`、`tests/acceptance/F02.md`、`f02_test.go` | 握手/HTTP 状态、审计哈希链 |
| F03 KCI 隔离 | 需 KCI 环境；`internal/sandbox/kci.go` 尚未在 buildexecd 装配 | KCI 审计与 Canary 扫描 |
| F04 无特权构建 | `make stage` 的真实镜像构建 + `SEC06` + buildexecd 契约测试 | `stage-gobuild.log`、`job.json`、镜像层扫描 |
| F05 无 checkout 推镜像 | `student-app/.github/workflows/image-publish.yaml` + CI 断言 | workflow 日志、`candidate.json` |
| F06 expand + ≤120s 回滚 | `DATA02`、`DATA01`、`DEP02` | `timings.json`、`deploy-events.jsonl`、`rto` 指标 |
| F07 SIGKILL 收敛 | `DEP05`（三窗口）、`Reconcile()` | `journal.json`、`deploy-events.jsonl` |
| F08 空白机自举 | `scripts/bootstrap.sh`（`--dry-run` + 正式） | 端口扫描报告、bootstrap 日志 |
| F09 断 AgentKit 独立运行 | `DEP07` | 发布/回滚退出码、告警载荷 |
| F10 异地恢复 RTO | `OPS01` | `restore-*.json`（`rto_seconds`/`rpo_seconds`） |

### 9.10 `77` 原因对照

| skip key | 缺什么 | 处理 |
| --- | --- | --- |
| `deployer_host` | `$SHIPMATE_STAGE_DIR/host` 不存在 | 跑 `make stage`，或确认 stage 路径 |
| `host_files` | `host-policy.json`/`profile.conf`/config/三个秘密缺失 | 把 `SHIPMATE_HOST_CONF_DIR` 设到 stage 内并跑 `make stage` |
| `app_image` | 候选镜像未构建/未推送 | 检查 registry 与 `student-app` 构建日志 |
| `registry` | `127.0.0.1:5000` 不可达 | 预拉 `registry:2`，配 `insecure-registries` |
| `pg` | PG 容器未运行或 psql 探测失败 | 启动 PG 或 `make stage` |
| `entry` | Caddy 未监听 `$SHIPMATE_EXTERNAL_ENTRY` 的 host:port | 以占位 Caddyfile 启动 Caddy（需绑定 `:80` 的权限） |
| `templates` | `student-ops/templates/*` 不存在 | 设 `SHIPMATE_TEMPLATES_DIR` |
| `caddy` | caddy 二进制不可执行 | 安装 caddy 或设 `SHIPMATE_CADDY_BIN` |
| `ops_release` | 无 seed 且 GitHub 链不完整 | 见 9.7 |
| `github` / `github_app` | 缺仓库/App 凭据 | 见 9.6 |
| `broker_running` / `buildexecd_running` | 守护端未监听 | 按 9.5 启动 |
| `alerthook` / `agentkit` | `SHIPMATE_NOTIFIER_CONFIG` / `SHIPMATE_AGENTKIT_*` 缺失 | 见 9.4 |
| `gitleaks` / `openssl` / `age` | 工具缺失 | 安装到 PATH |

### 9.11 证据判读

- `evidence/<UTC>/runs/<UTC>-<suite>/summary.json`：每个用例 `checks_passed` 为 `n/m`，`checks[]` 与验收矩阵逐条对应；
- `runs/.../artifacts/`：原始 HTTP/GitHub 响应、manifest、`journal.json`/`state.json`、镜像扫描结果；
- `metrics`：`rollback_rto`、`restore_rto` 等实测值与红线；
- `traceback.txt`：用例异常（ERROR）必须显式失败，不是 skip；
- `make evidence-pack` 会复核审计链 JCS 哈希；任何未验证 run 仍计 `77`，不得当作通过。
