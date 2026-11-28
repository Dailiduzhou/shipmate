# 同舟（Shipmate）实现进度 Handoff

> 历史基线快照：2026-11-26 · `main` / `9846d5c` + 当时未提交改动
> 关联文档：[`implementation.md`](../implementation.md) · [`PRD.md`](../PRD.md) · [`AGENTS.md`](../AGENTS.md) · [`tests/acceptance/AGENTS.md`](../tests/acceptance/AGENTS.md)
>
> **当前交付状态以 §十二为准。§一至§十一保留历史排查过程，不代表当前 HEAD、当前进度或下一步。**

---

## 一、历史一句话状态（2026-11-26）

**单机 acceptance stage 已经能真跑通蓝绿发布链**：`DEP06`（幂等 apply）、`DEP01`（候选未就绪切流前中止）、`DATA02`（DROP 静态拦截 + 篡改 checksum→43 + `app_rw` DDL 42501）在真 Docker + 真 PG + 真 Caddy + 真 `cmd/deployer` 上 **PASS**。
过程中发现并修掉 **10 个 SUT 缺陷（含 1 个必崩 panic、2 个"失败当成功"、2 个自锁死）** 与 **12 个 acceptance 夹具缺陷**；
`DEP02/DEP03/DEP04` 的夹具根因已定位并修复，待复验；`DEP05/DEP07/DATA03/DATA01/OPS*` 与本轮无关地仍留在"未执行"。
真实 GitHub 双仓 + `production` 审批（F01/F09）与 KCI（F03）仍不可替代。

---

## 二、历史仓库基线（2026-11-26）

| 项 | 值 |
| --- | --- |
| 分支 / HEAD | `main` / `9846d5c`（本轮改动未提交） |
| 本轮改动 | 16 个文件修改 + 9 个文件新增（Go 5 个测试 + 1 个新包内文件、acceptance 3 个、`harness/hostpolicy.py`） |
| 离线门禁 | `make self-check` → `0`（本轮修复后复跑：24 个 Go 包 `-race` 全绿、`tests/acceptance` 45 个用例 OK、`bootstrap.sh --dry-run` 通过——修复前该命令在 btrfs 宿主上 exit 2） |
| 真实验证产物 | `evidence/runs/<UTC>-deploy/summary.json`（每个用例 `checks[]` 逐条对应验收矩阵） |
| 已跑通的验收 run | `20261126T111907Z-deploy`（DEP06 PASS，exit 0）、`20261126T114450Z-deploy` / `T114519Z-deploy`（DATA02 PASS）、`20261126T115625Z-deploy`（DEP01 PASS） |

---

## 三、本轮修复（问题 → 修复 → 证据）

### 3.1 SUT：`internal/statemachine`（deployer 状态机）

| # | 缺陷 | 影响 | 修复 |
| --- | --- | --- | --- |
| 1 | `sendAlarm` 用 `m.Now()`（生产装配恒为 nil） | **任何触发告警的部署都 panic**，进程 exit 2，文档化错误码从未生效 | 改 `m.now()`（带回退时钟）；新增 `alarms_test.go` 断言无注入时钟也能发告警 |
| 2 | `dockerCLI.run` 把所有非零退出码吞成 `nil` 错误，`PullImage/ComposeUpSlot/ComposeDownSlot/RemoveImage/RemoveMigratorLeftovers` 都不看 exit | `docker pull` 失败被当成功（日志写"pulled exact digest"），部署拿着不存在的镜像往下走 | 新增 `runStrict`（非零即错误）；`docker_cli_test.go` 用 `/bin/false` 锁住 pull/up/down/rm |
| 3 | `compose down` 未传模板必填变量（`${APP_IMAGE:?}` 等） | compose 解析期即失败 → **槽位容器永不回收**（此前被 #2 静默掩盖）；残留容器占用 18080/18081 让后续发布 `ERR_PREFLIGHT_FAILED` | `ComposeDownSlot` 增加 `env`；新增 `teardownEnv(j)`（镜像/端口取 journal，`CONFIG_REVISION` 仅需非空，down 不读取内容） |
| 4 | journal 持久化任意 `migration_exit_code`（如 1），schema 只允许 `{0,41,42,43,44}` | 一次失败迁移后 `LoadJournal` 报 `ERR_STATE_DAMAGED`，**宿主被锁死到人工删 journal** | 只落契约内 41–44，其它归 `ERR_MIGRATION_FAILED` 且不落盘（隔离仍由 `quarantine` 落 state）；`journal_exitcode_test.go` 双向断言 |
| 5 | preflight 用 `fs.Ffree` 比最小 inode 余量 | btrfs 上报 `Files=0` → 每台 btrfs 宿主首发布都 `ERR_PREFLIGHT_FAILED`（实测报 `inode free 0 below required 10000`） | 拆出 `preflightResources()` + `inodeShortfall()`：无 inode 计数时如实记 `inode n/a`，不当作 ok；`preflight_test.go` |
| 6 | 首发布在"切流成功、外部复验失败"时只销毁候选、不恢复路由 | Caddy 永久指向已死端口（外部入口 502），下一次 apply 把死槽位误判成在役 N-1 → `ManualRequired` 冻结 | `rollbackFlow` 首发布分支先 `Caddy.Restore()` 回到切流前空白面再 teardown；`first_deploy_rollback_test.go` |
| 7 | 外部业务写探针载荷含 `probe_id`，而 `student-app` 是 `DisallowUnknownFields` 严格解码 | 切流后外部复验恒 400 → 首发布必然 `INITIAL_DEPLOY_FAILED` | 载荷只发 `title`（探针身份并入 title，1–200 字符约束内） |

### 3.2 脚本：`scripts/`

| # | 缺陷 | 影响 | 修复 |
| --- | --- | --- | --- |
| 8 | `bootstrap.sh` 对 `df -i` 的 `IUse%` 列做算术，btrfs 输出 `-` | `(( 100 - inode_used_pct ... ))` 语法错误 → `make self-check` exit 2（文档曾声称 0） | 非数字守卫 + 走 `report inode note "df -i 无 inode 计数（btrfs 等）"` |
| 9 | `backup-db.sh` 客户端容器以容器 root 跑 `--cap-drop ALL` 读宿主 `0700/0600` 文件 | 无 `CAP_DAC_OVERRIDE` → `bash: /work/inner.sh: Permission denied`，备份门禁恒失败 | 客户端容器以宿主运维 uid 运行（`--user $(id -u):$(id -g)` + `HOME=/work`），密码仍只经只读文件挂载 |
| 10 | `backup-db.sh` 以 `counts.tsv` 非空作为成功判据 | 空白库（首发布迁移前，public 表数 0）必然判失败 | 判据改为"文件存在"（采集确实完成） |

### 3.3 acceptance 夹具：`tests/acceptance/`

| # | 缺陷 | 影响 | 修复 |
| --- | --- | --- | --- |
| 11 | `stage._write_policy` 产出 `allowed_image_prefixes` + `journal_dir/events_file/timings_file/min_free_disk_mb`、缺 `environment/image_registry_prefixes/ops_scripts_sha256`、id 为 `"000000"` | `internal/schema` 严格解码直接拒绝 → **deployer 连 wire 都过不去**（`load host policy ... missing properties`），DEP/DATA/OPS 全线不可执行 | 新增 `harness/hostpolicy.py`（唯一生成点：严格键集、正数 id、镜像前缀以 `/` 结尾、`scripts/backup-db.sh` 真实 sha256）；`test_host_policy_fixture.py` 与 `student-ops/policies/host-policy.json` 键集对比 |
| 12 | stage 直接把 `student-app/config/example.yaml` 当宿主配置（`host: db`），secrets 写 `0400` 属主是运维用户 | migrator/serve 连不上库；容器内 uid 10001 读不到 secret（`secret load failed`） | `_render_app_config` 支持无占位符模板（按 db 块改写 host/port/name）；stage secret 写 `0444`（生产仍由 bootstrap 装 `0400 10001:10001`） |
| 13 | 模板目录直接指向 `student-ops/templates`（生产绝对路径 `/etc/student-app/...`） | migrator/槽位 compose 的 bind mount 源在单机 stage 不存在 → 迁移容器必然失败 | `_render_stage_templates()`：当 `SHIPMATE_TEMPLATES_DIR` 在 stage 内时渲染同名三文件的 stage 副本（`/etc/student-app` → stage conf；网络名随 `SHIPMATE_DB_NETWORK`） |
| 14 | stage 建账号只 `GRANT CONNECT`，缺 bootstrap 的三权分立 GRANT/REVOKE | PG15+ 收回 `public.CREATE` → `CREATE TABLE schema_migrations` 被拒，migrator 以 43 退出（与真实漂移无法区分） | `_grant_privilege_baseline()` 逐条镜像 `bootstrap.sh`（`USAGE,CREATE→app_migrator`、`REVOKE CREATE→app_rw`、DEFAULT PRIVILEGES、`pg_read_all_data→app_backup`），新 fixture 库同样应用 |
| 15 | 镜像构建用 Dockerfile 默认 `SOURCE_SHA=dev`，而 `requests/prod.json` 写 `0*40` | 应用 `/version` 回读 `dev`，deployer 比对失败 → `ERR_CANDIDATE_REJECTED` | `_build_identity()`：`SHIPMATE_SOURCE_SHA`（缺省按 stage 生成真实 40 hex）+ `SHIPMATE_BUILD_RUN_ID`，**镜像 build-arg 与 prod.json 同源**；已构建镜像缺 identity 时强制重建 |
| 16 | `profile.conf` 只有 `tls_mode/cors_mode` | `cmd/deployer` 外部探活取不到 `external_url` → 切流后复验必失败 | stage 写入 `external_url=$SHIPMATE_EXTERNAL_ENTRY` |
| 17 | `scenario.active_slot()/ensure_baseline` 读 `state.json` 的 `active` / `release_id` | 真实键是 `active_slot` / `active_release_id` → 每个用例都以为部署面空白，重复发布 baseline | 改为真实键（与 `internal/schema` deployer-state 对齐） |
| 18 | 无 GitHub 链时 DEP/DATA/OPS 只能 77 | 单机无法验证发布链 | 新增 **fixture 模式**（§四）：`SHIPMATE_RELEASE_MODE=fixture` |
| 19 | `probe()` 的 age 检查是 `which(...) or True`，且 `_write_backup_env` 硬编码 `age-keygen` | 文档 §9.10 的 `age` 行永远不会触发；真实缺失时归因错误 | 真检查 `age` + `age-keygen` 两个二进制；新增 `SHIPMATE_AGE_KEYGEN_BIN`；77 归因键为 `SHIPMATE_AGE_KEYGEN_BIN` |
| 20 | `backup.env` 缺 `STATE_DIR` | `scripts/lib/common.sh` 的告警兜底目录落到 `/var/lib/student-deployer`（非 root 不可写，日志刷 ERROR） | stage 写 `STATE_DIR=<stage 状态目录>` |
| 21 | DATA02 直连 `docker run ... app migrate` 不给 config/secret；篡改 checksum 后不复原；`-v` 用相对路径；`pg_sqlstate` 解析不到 42P01/42501 | 迁移探针 exit 2/125（非 43）；**篡改残留让后续所有用例的 migrator 都以 43 失败** | 按生产契约注入 config + secret（绝对路径）；先记录原 checksum、断言后复原；`psql` 加 `-v VERBOSITY=verbose`、`pg_sqlstate` 兼容 `ERROR: 42501:` 形态 |
| 22 | `status` 被当作锁竞争者 | `status` 按设计是只读快照（用 `journal_in_progress` 暴露在途事务），不取 flock | DEP04 改用 `reconcile` 做竞争者；`cmd/deployer` 注释同步真实锁语义 |

### 3.4 新增离线回归（不需 docker/网络）

- Go：`alarms_test.go`、`docker_cli_test.go`、`journal_exitcode_test.go`、`preflight_test.go`、`first_deploy_rollback_test.go`
- Python：`tests/acceptance/test_host_policy_fixture.py`（host-policy 键集/镜像前缀/脚本摘要、age 探针、fixture 模式显式选择、`run_number == generation`、`requests/prod.json` 绑定、generation 单调）

---

## 四、fixture 发布链（本轮新增能力，务必读）

`SHIPMATE_RELEASE_MODE` 四态：`auto`（默认，seed 优先 → 真实 GitHub → 否则 77）| `seed` | `github` | `fixture`。

- **fixture 是显式选择，绝不隐式降级**：只有 `SHIPMATE_RELEASE_MODE=fixture` 才启用 stage-owned GitHub Releases/Actions 替身；否则缺少链时照旧返回 77。
- SUT 侧仍走**完整五项核验**：host-policy 静态匹配 → `source_repository_id` → 有效期 → generation 单调 → 审批 Run（`run_number == generation`、`event=push`、`head_branch=main`、`approve-production=success`）→ `requests/prod.json@ops_commit` 逐字段绑定。只有 GitHub 那一侧是替身。
- 每个 run 的 `summary.json` 现在带 **`release_mode`**（`fixture`/`seed`/`github`），fixture 的 run 不得当 F01（真实审批闸门）证据。
- 负例注入（`mint(..., mutate={...})`）在 fixture 模式下会把**篡改后的 manifest 重新注册为最新 Release**，否则 deployer 会拉到未篡改字节而"假成功"（DEP03 Leg B 曾经的失败根因）。

---

## 五、历史真实验证进度矩阵（2026-11-26）

| 用例 | 状态 | 证据 / 根因 |
| --- | --- | --- |
| **DEP06** 幂等 apply | ✅ PASS | `evidence/runs/20261126T111907Z-deploy`（exit 0）：fixture 发布链 → 备份门禁 → expand 迁移 → 候选槽 → 切流 → 外部 `/version`+业务写 → 二次 `ALREADY_APPLIED` |
| **DEP01** 候选未就绪切流前中止 | ✅ PASS | `20261126T115625Z-deploy`、`20261126T115030Z-deploy` |
| **DATA02** DROP 拦截 / 43 / 42501 | ✅ PASS | `20261126T114450Z-deploy`、`T114519Z-deploy` |
| **DEP02** 切流后 500 自动回退 ≤120s | ⏳ 夹具已修待复验 | 根因：`CREATE DATABASE ... TEMPLATE student_app` 时模板库有在役连接（`55006`）→ 已改为先 `pg_terminate_backend` |
| **DEP03** 端口预占 / 不可达摘要分类 | ⏳ 夹具已修待复验 | 根因：fixture 模式未把 mutate 后的 manifest 发布给 SUT → 部署了正常镜像并 exit 0（已修） |
| **DEP04** flock 互斥 exit 13 | ⏳ 夹具已修待复验 | 根因：用 `status` 当竞争者，而 `status` 按设计不持锁（已改用 `reconcile`，注释同步） |
| **DEP05** SIGKILL 三窗口收敛 | ⬜ 未执行 | 需在 DEP04 之后（有稳定在役面） |
| **DEP07** 断 AgentKit 独立运行 | ⬜ 77 | 需 `SHIPMATE_NOTIFIER_CONFIG`（0600，通道指向 harness 接收端）+ `SHIPMATE_AGENTKIT_URL/BLOCK_CMD/UNBLOCK_CMD` |
| **DATA03 / DATA01** | ⬜ 未执行 | DATA01 必须排最后（expand 推进真实 schema） |
| **OPS01 / OPS02** | ⬜ 未执行 | OPS01 依赖 stage 生成的 age key + `backup.env`（已就绪）；OPS02 依赖 notifier |
| **SEC01–08** | ⬜ 77 | 需 broker/buildexecd 常驻 + 真实 GitHub 双仓 + `gitleaks` + `rootlesskit/buildkitd` |
| **SEC09/SEC10** | ✅ PASS（离线） | `--suite sec --case SEC09 --case SEC10`，只需 `go` + templates |

---

## 六、历史下一步（2026-11-26，已归档）

1. **复验 DEP02 → DEP03 → DEP04**，再按序 DEP05 → DATA03 → DATA01。
2. **夹具卫生（真跑前必须做）**：中断/中止的 run 会留下在役槽位容器与 fixture 端口占用，症状是后续全套 `OSError: [Errno 98]` 与 `port 18081 not free`：
   ```bash
   pkill -9 -f "run.py --suite" || true
   docker rm -f student-app-blue-app-1 student-app-green-app-1 || true
   printf ':80 {\n\trespond 503\n}\n' > $SHIPMATE_HOST_CONF_DIR/Caddyfile
   rm -f $SHIPMATE_HOST_CONF_DIR/Caddyfile.{prev,next} \
         $SHIPMATE_DEPLOYER_STATE_DIR/{state,journal}.json
   docker exec shipmate-acceptance-caddy /usr/local/bin/caddy reload \
     --config /stage/conf/Caddyfile --adapter caddyfile
   ```
   待补：把这段收敛成 `run.py --reset`（本轮未做，避免再引入未验证代码）。
3. **DEP07 / OPS02**：`SHIPMATE_NOTIFIER_CONFIG`（至少一个 `enabled` 通道指向 `SHIPMATE_ALERT_RECEIVER`）+ AgentKit 阻断命令；`cmd/notifier` 常驻。
4. **SEC01–08**：`cmd/broker`（mTLS + admin token）、`cmd/buildexecd`（`-sandbox-backend local` + 与 broker 同源 sessions 文件）、`gitleaks`、`rootlesskit/buildkitd/buildctl`。
5. **真实环境 F01–F10**：GitHub 双仓 + App（只装 app 仓）+ Ruleset + `production` 审批；`make verify-*` 的 `77` 不计为通过。
6. **F03/F04 缺口不变**：`internal/sandbox/kci.go` 仍未在 `cmd/buildexecd` 装配；BuildKit 仍无法拉基础镜像/Go 模块（需受控正向代理 + 预置 content store）。

---

## 七、单机真实验证环境（本机可复现）

前置：Linux x86_64 + Docker（本机 Docker 29 / overlayfs）+ 4 vCPU / 8 GiB+。受限网络下的等价做法：

| 需要 | 本机做法 |
| --- | --- |
| `registry:2` | `docker pull docker.m.daocloud.io/library/registry:2 && docker tag … registry:2`（`127.0.0.0/8` 已在 `insecure-registries` CIDR 内） |
| `golang:1.23-alpine@sha256:3833…` | 从同一镜像源按 digest 拉取；containerd 内容寻址后 `docker build` 可直接命中 |
| `caddy` / `age` / `age-keygen` | `GOPROXY=https://goproxy.cn,direct GOBIN=~/.local/bin go install github.com/caddyserver/caddy/v2/cmd/caddy@v2.11.9`、`go install filippo.io/age/cmd/{age,age-keygen}@v1.3.2` |
| Caddy 绑 `:80`（非 root） | 容器内跑：`docker run -d --rm --name shipmate-acceptance-caddy --network host -v ~/.local/bin/caddy:/usr/local/bin/caddy:ro -v $SHIPMATE_STAGE_DIR:/stage ubuntu:24.04 /usr/local/bin/caddy run --config /stage/conf/Caddyfile --adapter caddyfile`（admin 面在宿主机 loopback:2019，`caddy reload` 跨容器可用） |
| 应用镜像构建 | `SHIPMATE_APP_BUILD_GOPROXY=https://goproxy.cn,direct`（Dockerfile 默认 `proxy.golang.org` 在受限网络不可达） |
| PG 镜像 | `SHIPMATE_PG_IMAGE=postgres:16-alpine` |
| 授权 Release 源 | `SHIPMATE_RELEASE_MODE=fixture` |

环境变量（本轮新增/变更）：

| 变量 | 用途 |
| --- | --- |
| `SHIPMATE_RELEASE_MODE` | `auto`(默认)/`seed`/`github`/`fixture`；fixture 必须显式选择 |
| `SHIPMATE_RELEASE_FIXTURE_PORT` | fixture 监听端口（默认 17871；`0` = 内核分配，离线单测用） |
| `SHIPMATE_AGE_KEYGEN_BIN` | `age-keygen` 路径（与 `SHIPMATE_AGE_BIN` 分开探测/覆盖） |
| `SHIPMATE_APP_BUILD_GOPROXY` | 候选镜像构建时的 `GOPROXY_URL` build-arg |
| `SHIPMATE_SOURCE_TEMPLATES_DIR` | 渲染 stage 模板的来源目录（默认 `student-ops/templates`） |
| `SHIPMATE_SOURCE_SHA` / `SHIPMATE_BUILD_RUN_ID` | 镜像 build-arg 与 `requests/prod.json` 的**同源**身份（缺省时 stage 生成真实 40 hex） |

一键运行（本机已验证过的形态）：

```bash
export SHIPMATE_STAGE_DIR=$PWD/tests/acceptance/.stage
export SHIPMATE_HOST_CONF_DIR=$SHIPMATE_STAGE_DIR/conf
export SHIPMATE_HOST_SECRETS_DIR=$SHIPMATE_STAGE_DIR/conf/secrets
export SHIPMATE_DEPLOYER_STATE_DIR=$SHIPMATE_STAGE_DIR/deployer
export SHIPMATE_DEPLOYER_LOCK=$SHIPMATE_STAGE_DIR/deployer/deployer.lock
export SHIPMATE_TEMPLATES_DIR=$SHIPMATE_STAGE_DIR/templates
export SHIPMATE_PG_IMAGE=postgres:16-alpine
export SHIPMATE_CADDY_BIN=$HOME/.local/bin/caddy
export SHIPMATE_EXTERNAL_ENTRY=http://127.0.0.1
export SHIPMATE_RELEASE_MODE=fixture
export SHIPMATE_APP_BUILD_GOPROXY=https://goproxy.cn,direct

python3 -B tests/acceptance/run.py --stage --out evidence          # 0
python3 -B tests/acceptance/run.py --suite deploy --case DEP06 --out evidence
```

`SHIPMATE_STAGE_DIR/host` 由 `make stage` 写入；Caddy 不代起（见上表）。

---

## 八、契约与边界（本轮确认/新增）

1. **未改动任何 JSON Schema / CLI 参数 / 退出码 41–44 / 错误码**（`internal/schema` 与 `PRD.md`/`implementation.md` 无需同步）。
2. `status` 是**只读、不持锁**的命令，用 `journal_in_progress` 暴露在途事务；`apply/rollback/reconcile` 才共用 `/var/lock/student-deployer.lock`（并发写命令 exit 13）。
3. journal 的 `migration_exit_code` 只落 `{0,41,42,43,44}`；其它退出码归 `ERR_MIGRATION_FAILED`，隔离靠 `failed_release_ids`。
4. 外部业务写探针载荷固定为 `{"title": ...}`（`student-app` 严格拒绝未知字段）。
5. stage 生成的 secret 为 `0444`（单机运维非 root，无法 chown 给 10001）；生产路径仍由 `bootstrap.sh` 装 `0400 10001:10001`。
6. 事件流/证据结构不变：`deploy-events.jsonl` 仅 `success|failure`，`summary.json` 新增 `release_mode` 字段。
7. 先审计/WAL 后副作用、`flock` 串行化、`Reconcile()` 启动先收敛、≤120s 回滚预算等硬边界未被本轮改动触碰。

---

## 九、`77` 原因对照（更新）

| skip key | 缺什么 | 处理 |
| --- | --- | --- |
| `deployer_host` | `$SHIPMATE_STAGE_DIR/host` 不存在 | 跑 `make stage` |
| `host_files` / `templates` | host-policy/profile/config/secrets/模板缺失 | 把 `SHIPMATE_HOST_CONF_DIR`、`SHIPMATE_TEMPLATES_DIR` 指到 stage 内并跑 `make stage` |
| `app_image` / `registry` | 候选镜像未构建/未推送、registry 不可达 | 检查 `SHIPMATE_REGISTRY` 与构建日志（受限网络见 §七） |
| `pg` | PG 容器未运行或 psql 探测失败 | 起 PG 或 `make stage`（本机用 `SHIPMATE_PG_IMAGE=postgres:16-alpine`） |
| `entry` / `caddy` | Caddy 未监听 `SHIPMATE_EXTERNAL_ENTRY` 或二进制不可执行 | 起 Caddy（§七），`SHIPMATE_CADDY_BIN` 指到可执行文件 |
| `ops_release` | 无 seed 且 GitHub 链不完整，且未开 fixture | 见 §四 |
| `age` | `age` 或 `age-keygen` 不在 PATH | 装 age 发行包；覆盖用 `SHIPMATE_AGE_BIN` / `SHIPMATE_AGE_KEYGEN_BIN`（归因键 `SHIPMATE_AGE_KEYGEN_BIN`） |
| `alerthook` / `agentkit` | `SHIPMATE_NOTIFIER_CONFIG` / `SHIPMATE_AGENTKIT_*` 缺失 | 见 §六 第 4 项 |
| `broker_running` / `buildexecd_running` | 守护端未监听 | 按 `tests/acceptance/AGENTS.md` 启动 |
| `gitleaks` | 二进制/镜像缺失 | 安装 gitleaks 或设 `SHIPMATE_GITLEAKS_IMAGE` |
| `github` / `github_app` | 缺仓库/App 凭据 | 见 §六 第 6 项 |

---

## 十、证据判读

- `evidence/<UTC>/runs/<UTC>-<suite>/summary.json`：`status_counts`（PASS/FAIL/ERROR）、`release_mode`、逐用例 `checks[]`；
- `runs/.../deploy/<CASE>/`：`manifest-*.json`（含 provenance）、`apply-*.proc.json`、`journal.json`/`state.json`/`deploy-events.jsonl`；
- **`ERROR` 即 `77` 的载体**：环境缺口写成 `SKIP: ...`（带 skip key），真异常才落 `traceback.txt`；
- **fixture 模式的 PASS 只证明发布事务与安全边界，不证明 F01 的真实审批闸门**；
- `make evidence-pack` 会复核审计链 JCS 哈希；未验证 run 仍计 77。

---

## 十一、2026-11-27 接续验证中间记录

### 11.1 当前基线与门禁

- 接续基线为 `origin/main` 的 `e07d180`；本轮修复以本地提交叠加在该基线上，未改写远端提交。
- `make self-check` 最终复跑为 `0`；Go 1.23.12 下控制面 `go test -mod=readonly -race ./...`、`go vet ./...` 与 student-app 测试/vet 同样通过。
- CodeGraph 已建库并同步：288 个文件、5,466 个节点、14,851 条边。
- 本机使用 Arch Linux、Docker 29.10.1、Buildx 0.39.1、PostgreSQL 16 Alpine、Caddy 2.11.7；应用 Dockerfile 的 cache mount 要求安装 `docker-buildx`。

### 11.2 真实验收结果

| 范围 | 结果 | 证据 |
| --- | --- | --- |
| DEP01–DEP06、DATA02、DATA03、DATA01 | PASS | `evidence/runs/20261127T101653Z-deploy`；该 run 仅 DEP07 因历史 outbox 游标失败，其余 9 项通过 |
| DEP07（复位游标后） | PASS | `evidence/runs/20261127T103012Z-deploy` |
| OPS01 / OPS02 | PASS | `evidence/runs/20261127T102941Z-dr`，11/11 与 10/10 checks |
| 离线全量 | PASS | `make self-check` 与 Go 1.23.12 全仓测试/vet |

关键量化结果：DEP02 回退 8.2 秒；DEP05 三个 SIGKILL 窗口全部命中并收敛；DATA01 回退 5.006 秒且新列保留、N-1 读写正常；OPS01 恢复 RTO 3 秒、RPO 4 秒，备份前后 schema 版本与 tasks 行数一致；OPS02 为真实 `OOMKilled=true`，备份和证书告警均送达。

### 11.3 本轮新增修复

1. **连续发布**：第三次及后续 apply 不再被自有 N-1 容器占用阻断。预检通过 Docker compose project 标签确认端口归属，外部占用仍 exit 9；候选启动前回收目标 project，切流前失败同步清理已消费的 previous 记账。
2. **DEP03**：不可达 digest 的 manifest 与 prod 记录一致地通过授权层，真实进入 `docker pull` 并断言 `image pull failed`，不再被 exit 3 提前截获。
3. **DEP04**：等待本次 release 的在途 journal 后再竞争锁，消除旧 journal 竞态与后台提前退出的错误 77。
4. **DEP05**：强制覆盖迁移完成、切流未提交、RollingBack 三个窗口；逐窗保存 kill 时 journal、reconcile 退出码、WAL 与健康证据。
5. **DATA02**：用 expand bundle 内的历史版本构造 checksum 漂移，篡改返回 43、复原后同命令返回 0，排除 missing-bundle 假阳性。
6. **DATA03**：数据库随部署面一并重建；双槽故障通过 RollingBack 中的 SIGSTOP/SIGCONT 确定性注入；`reset_cluster` 统一恢复空白 Caddy 并归档 outbox 游标/锁，保证 DATA03 后 DATA01 可运行。
7. **OPS01**：恢复 secret 改为 `0400 10001:10001`；应用仅发布 loopback 随机端口；GRANT heredoc 使用 `docker exec -i` 与 `ON_ERROR_STOP=1`；恢复校验绑定备份前真实 schema 版本和 tasks 行数。
8. **OPS02**：OOM 探针改为 shell 变量持续扩张，避免 coreutils 版本差异；错误密码夹具可重复重建。
9. **Go 1.23 测试兼容性**：Broker 错误 token 负例使用独立 request，避免复用已消费的 body。

### 11.4 历史外部验证缺口（由 §十二替代）

以下是本轮真实 GitHub 验收前的历史记录，不代表当前状态。

- `SEC01–SEC08` 仍需 broker/buildexecd、真实 GitHub 双仓、gitleaks 与受控构建网络；`SEC09/SEC10` 的离线 PASS 不覆盖这些环境。
- fixture 模式的 DEP07 证明断 AgentKit 时的本地发布、回退与独立告警，不证明真实 GitHub `production` 审批。
- F01/F03/F04、真实 GHCR、空白 Ubuntu 自举和阶段六连续 20 次发布仍按原计划执行。

---

## 十二、当前交付状态与唯一下一步清单

### 12.1 当前基线

- 本地 fixture 与真实 GitHub 验收代码基线为 `d16ba07`；真实双仓内容与该提交的 `student-app/`、`student-ops/` 跟踪文件一致。
- 当前分支、HEAD 与是否干净以 `git status --short --branch`、`git rev-parse HEAD` 为准；不再使用 §二的历史 hash 和未提交文件数描述当前状态。
- `make self-check` 为 0，acceptance 离线单测 64 个；V-02 的 `TestF02Local`、`TestGitHubReader` 均真实运行并通过。

### 12.2 当前验证矩阵

| 范围 | 状态 | 证据 |
| --- | --- | --- |
| DEP01–DEP07、DATA01–DATA03 | PASS，单 run 10/10、exit 0 | `evidence/final/runs/20261127T114658Z-deploy/summary.json` |
| OPS01 / OPS02 | PASS，单 run 2/2、exit 0 | `evidence/final/runs/20261127T113219Z-dr/summary.json` |
| SEC09 / SEC10 | PASS，单 run 2/2、exit 0 | `evidence/final/runs/20261127T113108Z-sec/summary.json` |
| evidence-pack | PASS，3 个全绿 run，零 failure/unverified | `evidence/final/packs/20261127T115408Z/summary.json` |
| V-06 student-app 本地闭环 | PASS | lint、dev-up、smoke、优雅退出、dev-down 日志均归档 |
| 独立交付物 | PASS | `/tmp/shipmate-shared/delivery/shipmate-acceptance-20261127.tar.gz` 及 `.sha256` |
| 真实 F01 自动化审批门禁 | PASS，审批前零 Release，审批后签发 manifest | `/tmp/shipmate-shared/github-acceptance/f01-real-release-resume.json`、`f01-release-run-logs/` |
| 真实 F05 构建与 GHCR candidate | PASS，Trivy、无 checkout 发布与 digest 绑定 | `/tmp/shipmate-shared/github-acceptance/f05-main-success.json`、`candidate.json` |
| 真实 SEC01–04、SEC08 | PASS，单 run 5/5、76/76 checks | `/tmp/shipmate-shared/github-acceptance/final/runs/20261128T083429Z-sec/summary.json` |
| 真实 Broker JCS 与封包 | PASS，154 条链，零 failure/unverified | `/tmp/shipmate-shared/github-acceptance/final/packs/20261128T083736Z/summary.json` |
| buildexecd 回环代理组件 | verifier PASS（`BUILDKIT-EGRESS-2312DB0` / verdict `8gtuhr9`）；HTTP/HTTPS、IPv6 zone、响应边界 | `cmd/buildexecd/egress*`、`internal/builder/{proxy,netpolicy}*` |
| STORAGE 共享资料迁移 | verifier PASS（`STORAGE-CONSOLIDATE-5BD2515` / verdict `ksunfc5`）；513 文件及源空目录复核 | `/tmp/shipmate-shared/MANIFEST.json` |
| 预下载与作业私有 content store | verifier PASS（`BUILDKIT-PREDOWNLOAD-5320D57` / verdict `yt6jyg4`）；启动与运行期 URL 秘密清洗 | `internal/builder/predownload*`、`cmd/buildexecd/egress*` |
| 标准 OCI Image Layout | verifier PASS（`BUILDKIT-OCI-LAYOUT-8E73183` / verdict `5nztcl8`）；严格 descriptor 与零落盘 | `internal/builder/oci*` |
| Executor OCI 配置与装配 | verifier PASS（`BUILDKIT-EXECUTOR-OCI-09C8CD3` / verdict `98nuajv`）；严格 JSON 配置与 rootlesskit 前时序 | `cmd/buildexecd/egress*`、`internal/builder/predownload*` |
| 真实 GHCR OCI Layout | verifier PASS（`GHCR-OCI-LAYOUT-9A91606` / verdict `36gawz0`）；Registry/CDN 下载与全部 blob digest | `/tmp/shipmate-shared/github-acceptance/oci-ghcr-layout.json` |

证据封包修复了 `valid` 字段读取与 `audit.jsonl` 扫描范围；DEP06 已修复空 StartedAt 和 source_sha 弱断言；stage 会在 base/expand registry manifest 缺失时重新构建推送。DEP02 的完整事件流含 `ERR_CANDIDATE_ROLLED_BACK`，DEP05 三个崩溃窗口均有 atkill journal。DEP07 使用 stage-owned AgentKit HTTP 进程的 SIGSTOP/CONT 黑洞，探针为 200 -> null -> 200，且告警在阻断期间按本次 release 精确匹配；该证据不等同于真实防火墙或真实星源全部端点断网。

### 12.3 当前边界与下一步

本地可执行项、证据封包和真实 GitHub 指定外部链已经完成，**不能据此宣称整份 `verification-plan.md` 全部验收完成**。真实 F01 使用独立测试身份的机器审批，不等于独立真人审查；F05 已验证 GHCR 推送与 digest 绑定；公开 Package 的匿名 Registry API、`buildx imagetools inspect` 和实际 `docker pull` 均已通过，manifest 计算 digest 与 candidate 完全一致。本机 `docker manifest inspect` 对该 Docker v2 manifest 报 `unsupported manifest format`，因此以 Registry API 和 `buildx imagetools inspect` 复核 manifest；实际 pull 已成功。真实 manifest 已签发，真实 Deployer 上线仍等待独立隔离宿主。

剩余工作：

1. 真实 Deployer 上线及 GHCR 宿主拉取权限；
2. 受控 BuildKit 网络、F04 与 SEC05–07；
3. KCI/AgentEngine 真实运行时及 F03、真实 F09；
4. 空白 Ubuntu、异地恢复、连续 20 次真实获批发布和阶段七独立复现。

fixture PASS 不替代上述外部验收；真实 GitHub 证据位于 `/tmp/shipmate-shared/github-acceptance/`，历史本地交付包位于 `/tmp/shipmate-shared/delivery/`。
