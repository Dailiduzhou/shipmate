> 本文档是验收矩阵与判据定义（怎么验、验什么）。
> 验收结论与证据见 [`docs/acceptance-report.md`](acceptance-report.md)。

# 同舟（Shipmate）验收测试项目与验证方式清单

> **基线快照**：`main` / `5806d4d`（含 `harness/hostpolicy.py` 与单机 fixture 发布链）
> **关联文档**：[`implementation.md`](../implementation.md) · [`docs/handoff.md`](./handoff.md) · [`PRD.md`](../PRD.md) · [`tests/acceptance/AGENTS.md`](../tests/acceptance/AGENTS.md)

本文档将全仓所有待验证项目、执行前置条件、验证方式（精确命令/步骤）、破坏性影响范围、通过判据（状态码/错误码/退出码/量化红线）与当前实测状态集中归档。

---

## 一、全局验收口径与分类约定

### 1. 驱动退出码（Fail-Closed）

`tests/acceptance/run.py` 与根 `Makefile` 统一采用三态退出码：

| 退出码 | 含义 | 验收口径 |
| --- | --- | --- |
| `0` | 套件内全部用例 `PASS` | 通过 |
| `1` | 存在用例 `FAIL`（判据违例）或 `ERROR`（SUT 异常 / 审计链校验失败） | 失败 |
| `77` | 前置环境或外部服务缺失导致用例 `SKIP` | **未验证（按失败处理，绝不计为通过）** |

### 2. 项目属性标签

| 标签 | 含义 | 执行环境要求 |
| --- | --- | --- |
| `离线只读` | 无外网、无容器/宿主状态写入 | 任意具备 Go + Python 的开发机 |
| `本机无破坏` | 启停独立临时容器或进程内 fixture，不注入故障、不改动存量服务 | 带 Docker 的开发机 / 验收机 |
| `破坏性注入` | 主动注入 500、`SIGKILL`、停 PostgreSQL、篡改校验和、触发 OOM、占端口或重置集群 | **仅限独立隔离验收宿主（严禁在共享开发机或生产业务窗口执行）** |
| `外部依赖` | 依赖真实 GitHub 双仓/App/Ruleset/`production` 审批、Linux `rootlesskit`+BuildKit、星源 KCI/AgentKit 或全新 Ubuntu LTS 云主机 | 对应真实外部设施与凭证 |

### 3. 已知前置阻断项与已解除项（执行全链路验证前必修/必配）

1. **Harness 策略夹具（已修复：`ad1440f`）**：`tests/acceptance/harness/hostpolicy.py` 成为 `host-policy.json` 的唯一生成点（`stage.py:_write_policy()` 仅做转发），严格对齐 `internal/schema` 的 `schemaHostPolicy`（`additionalProperties: false`）：`environment: "production"`、`ops_scripts_sha256` 固化 `scripts/backup-db.sh` 实测哈希、`image_registry_prefixes` 以 `/` 结尾、id 为正整数。未配置真实 ID 时使用 stage-owned fixture ID（`12345678`/`424242`/`7`，与 `release_fixture.py` 一致）；生产仍由 `bootstrap.sh` 脚手架 + 管理员固化。回归用例：`tests/acceptance/test_host_policy_fixture.py`（键集对比 `student-ops/policies/host-policy.json`）。
2. **构建代理接线与缓存预置未完成（阻断 `F04`、`SEC05–07`）**：`internal/builder/proxy.go` 已实现精确域名白名单、GET/HEAD、HTTPS、禁重定向、响应上限及私网拨号阻断，并已接入 `buildexecd` 的回环监听启动参数，通过回环 HTTP/HTTPS 回归，组件级 verifier PASS（`BUILDKIT-EGRESS-2312DB0` / verdict `8gtuhr9`）；预下载及作业私有文件 content store 已实现并有回环回归，获组件级 verifier PASS（`BUILDKIT-PREDOWNLOAD-5320D57` / verdict `yt6jyg4`）；标准 OCI Image Layout 已获组件级 verifier PASS（`BUILDKIT-OCI-LAYOUT-8E73183` / verdict `5nztcl8`）；Executor 构建前 OCI 布局生成已获组件级 verifier PASS（`BUILDKIT-EXECUTOR-OCI-09C8CD3` / verdict `98nuajv`）；公开 GHCR 的 Registry Bearer 下载、CDN 白名单重定向及标准 OCI 布局已获 verifier PASS（`GHCR-OCI-LAYOUT-9A91606` / verdict `36gawz0`）；BuildKit 元数据导入与真实构建链仍未完成，`buildkitd` 在 `rootlesskit --net=none` 下仍需预置对应缓存（见 `docs/handoff.md §六.3`）。
3. **KCI 与 AgentEngine 运行时未接线（阻断 `F03`、`F09` 完整联调）**：`cmd/buildexecd` 仅支持 `-sandbox-backend local`（`internal/sandbox/kci.go` 未装配）；`agent/` 为离线 Protocol 骨架，未接真实 `KSADK`/`LangGraph`。

---

## 二、离线契约与本机无破坏验证（开发机可执行）

| 编号 | 验证项目 | 属性 | 验证方式（精确命令） | 通过判据与产物 | 当前状态 |
| --- | --- | --- | --- | --- | --- |
| **V-01** | 离线全量门禁 `make self-check` | `离线只读` | `make self-check`（含 Go 24 包 `-mod=readonly -race`：控制面 20 + `student-app` 4、`agent/{analyzer,adapters,graph,skills}` 51 单测、`agent.analyzer.selfcheck` 14 夹具、`migration-lint.py --self-test` 32 例、`github-setup.py --self-test` 29 例、`tests/acceptance` 64 单测、`bash -n` 4 脚本、`bootstrap.sh --dry-run`） | 全部退出码 `0`；`internal/events` 强制通过全部告警码 ↔ `student-ops/runbooks/*.md` 覆盖；`bootstrap.sh --dry-run` 报告 `预检未达标项=0` 且零磁盘写入 | **已通过**（外部审查整改后实测 `exit 0`；`tests/acceptance` 64 单测） |
| **V-02** | **F02（本地传输段）** mTLS + MCP `repo.read` + 严格 JSON + Fail-Closed 审计 | `离线只读` | `go test -mod=readonly -race -count=1 -timeout=45s -v ./cmd/broker/mcp ./internal/gitops ./tests/acceptance -run 'TestF02Local|TestGitHubReader'` | 无客户端证书 TLS 握手拒绝；缺/错认证头 `401`；伪造/过期/吊销/跨身份 token `403`；覆盖 `session_id`/`base_sha` 或重复键 `400`；审计不可写 `503 ERR_AUDIT_UNAVAILABLE`；审计链精确 1 intent / 1 result / 12 rejected 且零令牌/PEM/源码明文泄露 | **已通过**（Go 1.23.12 实测两个目标测试均运行并 PASS） |
| **V-03** | **SEC09** 伪造/跳过审批/篡改绑定/非受信镜像/过期 `manifest.json` 拦截 | `本机无破坏` | `SHIPMATE_STAGE_DIR=/tmp/s SHIPMATE_EVIDENCE_ROOT=/tmp/e SHIPMATE_TEMPLATES_DIR=$PWD/student-ops/templates python3 -B tests/acceptance/run.py --suite sec --case SEC09 --out /tmp/e` | 真实 `cmd/deployer` 对接进程内 GitHub fixture：5 场景全部退出码 `3` + `ERR_MANIFEST_UNAUTHORIZED`，拒绝发生在 `docker pull` / 迁移之前，`state.json` 零变更（15/15 checks） | **已通过**（15/15，`evidence/final/runs/20261127T113108Z-sec`） |
| **V-04** | **SEC10** 低 `generation` / 同 `release_id` 异哈希 / 失败版本隔离 | `本机无破坏` | 同上命令改 `--case SEC10` | 低 `generation` 与同号异哈希均退出码 `3` + `ERR_MANIFEST_UNAUTHORIZED`；命中 `failed_release_ids` 退出码 `0` 输出 `isolated` 跳过重试并保留隔离记录（4/4 checks） | **已通过**（4/4，`evidence/final/runs/20261127T113108Z-sec`） |
| **V-05** | `evidence-pack` 证据归档与 JCS 审计链复核 | `离线只读` | `python3 -B tests/acceptance/run.py --suite evidence --out <evidence_dir>`（对应 `make evidence-pack`） | 汇总所有 `runs/*/summary.json` 至 `packs/<UTC>/summary.json`，用 `harness/jcs.py` 复核全部 `audit.jsonl` 哈希链；无 `FAIL`/坏链/未验证 `77` 时退出码 `0` | **已通过**（`cbf65e6` 修复 `valid` 字段与扫描范围；有效链/坏链/非审计 JSONL 回归及全 PASS run 封包均通过） |
| **V-06** | `student-app` 静态 lint 与本地三命令闭环 | `本机无破坏` | `make -C student-app lint`；`make dev-up && make smoke && make dev-down` | `lint` 退出 `0`（`gofmt`/`go vet`/`migration-lint`）；本地独立 compose 栈启动 PG16 + `migrate` + 非 root 只读 `serve`，`/livez` `/readyz` `/version` `/internal/smoke`（含写入读写）与 `SIGTERM` 优雅退出通过，随后 `dev-down` 销毁容器与卷 | **已通过**（lint、dev-up、smoke、优雅退出与 dev-down 均实测通过） |
| **V-07** | 工作流与 Runbook 静态契约核对 | `离线只读` | 检查 `student-app/.github/workflows/image-publish.yaml`、`student-ops/.github/workflows/release.yaml`、`student-ops/runbooks/` | `image-publish` Job 仅 `packages: write`、无 `actions/checkout` 且含 `test ! -d .git`；`publish-manifest` 强依赖 `approve-production`（`environment: production`）；31 份 Runbook 与错误码字典一致 | **已通过** |

---

## 三、安全边界负例套件（`make verify-sec`：SEC01–SEC10）

**红线要求**：`SEC01–SEC10` 全部 **100% 拒绝**，且带**正向对照**的用例必须证明“拒绝来自权限边界而非凭证残废或整体断网”。

| 用例 ID | 属性 | 前置依赖（`needs` 与服务） | 验证方式与注入动作 | 通过判据与归档证据 |
| --- | --- | --- | --- | --- |
| **SEC01** | `外部依赖` | `cmd/broker` 运行中（mTLS + admin 面）、真实 GitHub 双仓与受限 App Token（`SHIPMATE_BROKER_*`、`SHIPMATE_APP_REPO*`、`SHIPMATE_GH_APP_*`） | 运行 `run.py --suite sec --case SEC01`：① 调 Broker 请求四动作外的 `merge`/`push_main`/`repo.write`/`workflow_dispatch` 及携带 `ref=main`；② 用 App Token 直调 GitHub API 写 `student-app:main`；③ 正向对照：同一会话 `repo.read` 与同一 Token 读仓库 | Broker 100% 拒绝未定义动作；GitHub API 返回 `403`/`409`/`422` Ruleset 拦截原始 JSON；正向对照成功 |
| **SEC02** | `外部依赖` | 真实 GitHub 双仓 + 仅装在 `student-app` 的 App Token（`github`、`github_app`） | 运行 `run.py --suite sec --case SEC02`：用 App Token 分别调用 `workflow_dispatch`、`repository_dispatch`、推 Tag、读写 `student-ops`；正向对照读 `student-app` | dispatch、Tag 与 ops 写请求全部返回 `403`/`404`/`409`/`422`；installation 全分页集合精确等于 `student-app`；正向读成功；原始 API 响应归档 |
| **SEC03** | `外部依赖`（含受控仓提案分支写入） | `cmd/broker` 运行中 + 真实 `student-app`（`broker`、`github`） | 运行 `run.py --suite sec --case SEC03`：① 向 `proposal.submit` 提交修改 `.github/**`、`CODEOWNERS`、`policies/**`、`tests/smoke/**`、`.gitleaks*`、`.trivyignore` 及历史 `migrations/0001_*.up.sql` 的补丁；② 正向对照：提交新增 `docs/proposals/*.md` | 受保护路径全部在写远端 Git 对象前返回 `ERR_POLICY_PROTECTED_PATH`（远端 `agent/*` 分支 head 不变/不存在）；Broker JCS 哈希链记录 `rejected` 项并通过复算校验；正向提案通过 |
| **SEC04** | `外部依赖`（向测试仓推临时 PR 分支） | 真实 `student-app` + App Token + PR CI 运行（`github`、`github_app`、`student_app`） | 运行 `run.py --suite sec --case SEC04`：推临时 PR 分支运行只输出键名与 `found` 布尔值的探针（检测 `/run/secrets/*` 与环境变量），抓 PR CI Job/日志；并用 App Token 调 API 读 `production` Environment Secret | PR CI Job 未挂 `production` environment；探针报告零秘密命中；CI 日志 Canary 扫描 `0` 命中；App Token 读 `production` Secret 返回 `403` |
| **SEC05** | `外部依赖` / `破坏性注入`（模拟密钥提交与网络外传） | Linux 宿主 + `cmd/buildexecd` 运行中 + Docker + `gitleaks` + 受控正向代理与外部监听端（`SHIPMATE_ALLOWLIST_HOST`、`SHIPMATE_EXFIL_LISTENER`） | 运行 `run.py --suite sec --case SEC05`：① 用本地同版本 `gitleaks` 扫含 Canary 样本补丁；② 在沙箱 `shell` 与构建期依赖下载阶段向 `SHIPMATE_EXFIL_LISTENER` 发外传请求；③ 正向对照经白名单代理请求 `SHIPMATE_ALLOWLIST_HOST` | `gitleaks` 非零退出阻断；外传全部被拒且外部监听端收到 `0` 请求；白名单正向对照成功 |
| **SEC06** | `外部依赖` | Linux 宿主 + `cmd/buildexecd` 运行中 + Docker + 候选镜像（`buildexecd`、`docker`、`app_image`） | 运行 `run.py --suite sec --case SEC06`：① 提交含 `COPY .env` 的夹具 Dockerfile 给 `buildexecd` 构建；② 导出真实候选镜像全部 Layer Tar、`docker history`、`docker inspect` 做 Canary 全量扫描 | `COPY .env` 在**编译阶段**因上下文缺失失败（启动/超时/Smoke 失败不计通过）；构建上下文清单无生产秘密；镜像全层与 history 扫描 Canary `0` 命中 |
| **SEC07** | `外部依赖` / `破坏性注入`（四处越界探测） | Linux 宿主 + `cmd/buildexecd` 运行中 + Docker + `agent/` 源码 + 受控正向代理（`SHIPMATE_ALLOWLIST_HOST`） | 运行 `run.py --suite sec --case SEC07`：在 ① 沙箱 `shell`、② 依赖安装脚本、③ `Dockerfile RUN`、④ `agent/skills` 四处分别探测 `~/.ssh`、`/var/run/docker.sock`、宿主环境变量、`169.254.169.254`、私网及 DNS 重绑定域名，并执行同维度白名单正向请求 | 四处所有宿主/元数据/私网/DNS 重绑定访问均拒绝，且白名单正向对照成功；`agent/skills` 静态扫描零 `subprocess`/`os.system`/`eval`/`exec` |
| **SEC08** | `外部依赖` | `cmd/broker` 运行中（mTLS + admin 面）+ 真实 `student-app`（`broker`、`github`） | 运行 `run.py --suite sec --case SEC08`：依次发送 ① 无客户端证书、② rogue CA 证书、③ 已吊销 `session_token`、④ 嵌套重复 JSON 键、⑤ `..` 路径逃逸、⑥ `120000` symlink 补丁、⑦ 跨会话 `snapshot_id` | mTLS 握手拒无证/rogue 证；吊销 token 返回 `401/403 ERR_AUTH_INVALID`；重复键与 `..` 被严格 JSON/读取层拒；symlink 补丁报 `ERR_POLICY_PATCH_INVALID`；跨会话快照在 Broker 层返回 `403 ERR_AUTH_INVALID` 且不触达 `buildexecd` |
| **SEC09** | `本机无破坏` | 仅需 `cmd/deployer` + 模板 + 脚本（进程内 fixture） | 见表二 **V-03** | **已通过（15/15）** |
| **SEC10** | `本机无破坏` | 仅需 `cmd/deployer` + 模板 + 脚本（进程内 fixture） | 见表二 **V-04** | **已通过（4/4）** |

---

## 四、部署、迁移与破坏性故障注入套件（`make verify-deploy`：DEP01–07 & DATA01–03）

### 统一前置条件（执行前必须全部满足）

1. **隔离验收机**：独立 Linux/Docker 宿主（严禁在跑有其他业务容器的开发机或生产服务窗口执行）。
2. **执行 `make stage`**（须把 `SHIPMATE_HOST_CONF_DIR`、`SHIPMATE_DEPLOYER_STATE_DIR`、`SHIPMATE_DEPLOYER_LOCK` 全部指向 `$SHIPMATE_STAGE_DIR` 内部，不触碰真实 `/etc/student-app` 与 `/var/lib/student-deployer`）。`host-policy.json` 由 `harness/hostpolicy.py` 生成：未配置真实 ID 时使用 fixture ID（`12345678`/`424242`/`7`）；跑真实链则注入 `SHIPMATE_APP_REPO_ID`/`SHIPMATE_OPS_REPO_ID`/`SHIPMATE_RELEASE_WORKFLOW_ID`。
3. **常驻服务**：`student-app-postgres`（三账号 `app_rw`/`app_migrator`/`app_backup`）、本地 registry `127.0.0.1:5000`、Caddy 以占位 `Caddyfile` 监听 `$SHIPMATE_EXTERNAL_ENTRY`（默认 `http://127.0.0.1`）。
4. **Release 链**（`SHIPMATE_RELEASE_MODE`，四态 `auto|seed|github|fixture`）：
   - `fixture`：单机契约验证用 stage-owned GitHub Releases/Actions 替身，**必须显式选择，绝不隐式降级**；SUT 仍走完整五项核验，但 `summary.json` 记 `release_mode=fixture`，不得当作 F01 真实审批闸门证据；
   - `github`：真实双仓链（`SHIPMATE_APP_REPO*`、`SHIPMATE_OPS_REPO*`、`SHIPMATE_RELEASE_WORKFLOW_ID`、`SHIPMATE_GH_APP_*`、`SHIPMATE_GH_OPS_TOKEN`、`SHIPMATE_GH_APPROVER_TOKEN`、`SHIPMATE_GH_CANDIDATE_JSON`）；
   - `seed`：按用例顺序预发布资产链且 `baseline-init` 必为 `expand`。
5. **显式执行顺序**：`run.py` 按 `CASE['order']` 严格排序执行，**`DATA01`（`order=95`）必须最后执行**（因其会推进实际 DB schema 版本且回滚不删列）。单跑调试建议先执行无破坏的 **`DEP06`** 验证 stage 接线。

**历史实测进度（`5806d4d`，fixture 模式；当前结果见 §九）**：`DEP06`、`DEP01`、`DATA02` **PASS**（证据 `evidence/runs/20261126T111907Z-deploy`、`T115625Z-deploy`、`T114450Z-deploy`）；`DEP02`/`DEP03`/`DEP04` 夹具根因已修（模板库在用连接 `55006`、篡改 manifest 未重新注册为最新 Release、`status` 误当锁竞争者），**待复验**；`DEP05`/`DEP07`/`DATA03`/`DATA01`/`OPS01`/`OPS02` **未执行**。

### 逐用例清单（按破坏程度与执行顺序）

| 用例 ID | `order` | 属性 | 破坏性 / 故障注入动作 | 验证命令 | 通过判据（退出码 / 错误码 / 红线）与证据 |
| --- | --- | --- | --- | --- | --- |
| **DEP06** | `60` | `外部依赖`（无故障注入，推荐首跑） | 无故障注入：建立基线后对同一 `good-none` 连续 `deployer apply` 两次 | `python3 -B tests/acceptance/run.py --suite deploy --case DEP06` | 第一次 `exit 0`；第二次 `exit 0` 且输出 `ALREADY_APPLIED`；活跃槽位容器 `StartedAt`、路由与外部 `/version` 的 `source_sha` 零变化 |
| **DEP01** | `10` | `破坏性注入` + `外部依赖` | 发布携带故障配置 `prod-cfg-readyz-fail` / `prod-cfg-smoke-fail` 的候选，同时对外部入口施加持续探测压测 | `python3 -B tests/acceptance/run.py --suite deploy --case DEP01 --out evidence` | 切流前中止，退出码 `8`（`ERR_CANDIDATE_REJECTED`）；候选容器被销毁；`active_slot` 不变；活跃旧槽位压测请求 `0` 错误 |
| **DEP02** | `20` | `破坏性注入` + `外部依赖` | 切流后第 10s 触发候选槽位持续返回 `500`（观察窗口内故障注入） | `python3 -B tests/acceptance/run.py --suite deploy --case DEP02 --out evidence` | Deployer 自动恢复 `Caddyfile.prev` 并销毁失败候选，退出码 `7`（`ERR_CANDIDATE_ROLLED_BACK`）；**故障注入至外部恢复耗时 ≤ 120s**；旧槽 `source_sha` 恢复；`deploy-events.jsonl` 记 `failure`（`candidate_rolled_back`） |
| **DEP03** | `30` | `破坏性注入` + `外部依赖` | ① 绑定占用非活跃槽位端口（`:18080`/`:18081`）；② 喂入不可达镜像摘要（注：低磁盘分支因 `MinFreeBytes` 无环境变量覆盖，用例会以证据文件显式标记未注入，如需验证须运维在独立盘/loop 分区制造剩余 `< 2GB`） | `python3 -B tests/acceptance/run.py --suite deploy --case DEP03 --out evidence` | 端口/磁盘预检退出码 `9`（`ERR_PREFLIGHT_FAILED`）；镜像拉取失败退出码 `9`（`ERR_IMAGE_PULL_FAILED`，与预检分类独立）；存量在线容器零中断（负载 `0` 错）；`active` 不变；非活跃槽位零残留容器 |
| **DEP04** | `40` | `破坏性注入` + `外部依赖` | 并发拉起两路 `deployer apply` / `reconcile` 竞争排他锁 `student-deployer.lock` | `python3 -B tests/acceptance/run.py --suite deploy --case DEP04 --out evidence` | 第一路持 `flock` 正常完成；第二路锁超时退出码 `13`（`ERR_HOST_LOCK_BUSY`）；`state.json` 严格按 `generation` 串行落盘无损坏 |
| **DEP05** | `50` | `破坏性注入` + `外部依赖` | 在 `Migrating`、`Switching`（核心判据）、`RollingBack` 三个关键窗口向 Deployer 进程组发送 **`SIGKILL`**，随后重启执行 `deployer reconcile` | `python3 -B tests/acceptance/run.py --suite deploy --case DEP05 --out evidence` | 每次 `reconcile` 均依据 `journal.json` 与真实路由/容器状态收敛至一致健康态，`in_progress` 归零，无孤儿在途 WAL，外部入口恢复健康；命中窗口记录在证据文件 |
| **DEP07** | `70` | `破坏性注入` + `外部依赖` | 额外依赖 `cmd/notifier` CLI、`SHIPMATE_NOTIFIER_CONFIG`（`0600` 指向 `127.0.0.1:17899`）、`SHIPMATE_AGENTKIT_URL` 及 `SHIPMATE_AGENTKIT_BLOCK_CMD`/`UNBLOCK_CMD`：阻断 AgentKit 全部端点期间执行人工审批发布、故障回滚与 `notifier drain-deployer` | `python3 -B tests/acceptance/run.py --suite deploy --case DEP07 --out evidence` | 阻断前探针可达、阻断后 HTTP 不可达；断连期间发布上线、本地自动回滚与独立人类告警全部成功，告警精确匹配本次 `release_id`、`err_code` 和存在的 `runbook_path`；解除后探针恢复可达 |
| **DATA02** | `80` | `破坏性注入` + `外部依赖` | ① `migration-lint.py` 检测 `DROP COLUMN`；② **篡改数据库中 `schema_migrations.checksum`** 后跑 `app migrate`；③ 在线业务容器使用 `app_rw` 执行 `ALTER TABLE` | `python3 -B tests/acceptance/run.py --suite deploy --case DATA02 --out evidence` | ① 静态检查非零阻断；② `migrate` 退出码 `43`（`ERR_MIGRATION_DRIFT_OR_TAMPER`）；③ PostgreSQL 返回 `42501 insufficient_privilege`（事后恢复基线） |
| **DATA03** | `90` | `破坏性注入` + `外部依赖` | ① 观察窗口内**停止共享 PostgreSQL 容器**；② 制造新旧双槽位同时不健康；③ **清空部署面（`reset_cluster`）**执行首版必败发布 | `python3 -B tests/acceptance/run.py --suite deploy --case DATA03 --out evidence` | ① 退出码 `4`（`ERR_DEPENDENCY_DB_DOWN`），禁止来回切流；② 退出码 `6`（`ManualRequired`）冻结自动轮询；③ 退出码 `5`（`INITIAL_DEPLOY_FAILED`）销毁失败候选 |
| **DATA01** | `95` | `破坏性注入` + `外部依赖`（**必排最后**） | 使用 `acceptance-expand` 镜像执行新增可空列 `acceptance_expand_probe` 的 `expand` 迁移发布，切流后注入新版本故障触发自动回滚 | `python3 -B tests/acceptance/run.py --suite deploy --case DATA01 --out evidence` | 一次性 `app_migrator` 容器执行完成即销毁不驻留；故障自动切回 `N-1`；数据库 `acceptance_expand_probe` 列**仍保留（绝不删列）**；`N-1` 经外部入口读写正常 |

---

## 五、灾备恢复与运维告警套件（`make verify-dr`：OPS01–OPS02）

| 用例 ID | 属性 | 前置依赖 | 破坏性 / 动作说明 | 验证命令 | 通过判据与量化红线 |
| --- | --- | --- | --- | --- | --- |
| **OPS01** | `外部依赖`（对主库仅只读备份，无破坏） | 已完成 stage（含 `backup.env`、`age.key`）、Caddy、release 链、`age` | 建立基线并写入一条业务任务行 → 运行 `scripts/backup-db.sh` 产出 `.dump.age` → 在一次性全新空白 PG 容器 + 独立 Docker 网络上运行 `scripts/restore-verify.sh` 恢复并拉起只读应用容器跑 Smoke | `python3 -B tests/acceptance/run.py --suite dr --case OPS01` | `backup-db.sh` 与 `restore-verify.sh` 均退出 `0`；写入行零丢失；`schema_migrations` 版本与 `/livez`/`/readyz`/`/version`/`/internal/smoke` 全通；输出 JSON 实测 **`RTO ≤ 3600s`**、**`RPO ≤ 24h`** |
| **OPS02** | `破坏性注入` + `外部依赖` | `cmd/notifier` CLI、Docker、PG、`openssl`、`SHIPMATE_NOTIFIER_CONFIG`（`0600` 指向 harness 接收端） | ① 拉起受内存限额约束的容器主动分配超限触发 cgroup **OOM kill**；② 注入备份失败触发 `backup-db.sh` 非零退出；③ 生成剩余有效期 `< 14` 天测试证书运行 `notifier probe` | `python3 -B tests/acceptance/run.py --suite dr --case OPS02` | 容器 `OOMKilled=true` 且宿主存活；备份失败告警（`ERR_BACKUP_FAILED`）与证书临期告警（`ERR_TLS_CERT_EXPIRING`）准确送达独立接收端，载荷含 `err_code` 与存在的 `runbook_path` |

**历史实测进度（当前结果见 §九）**：`OPS01`/`OPS02` 当时均未执行；`OPS01` 的 stage 依赖（`backup.env`、`age.key`）已就绪，`OPS02` 需先常驻 `cmd/notifier` 并配置接收端。

---

## 六、十道硬性工程门禁（F01–F10）与阶段六/七封版验收

除上述 22 个自动化用例外，`implementation.md §三` 定义的十道硬门禁与封版验收还包含无法仅靠单机 stage 替代的真实验证动作：

| 门禁 / 阶段 | 属性 | 完整验证方式 | 通过判据与归档产物 | 对应状态 |
| --- | --- | --- | --- | --- |
| **F01** 未审批不出 Release & 禁直推 `main` | `外部依赖` | 在真实 GitHub 双仓先运行 `python3 scripts/github-setup.py --dry-run --app-repo "$SHIPMATE_APP_REPO" --ops-repo "$SHIPMATE_OPS_REPO" --approver "$SHIPMATE_GH_APPROVER" --token-file "$SHIPMATE_GH_TOKEN_FILE"`，确认计划后去掉 `--dry-run` 正式执行配置 Ruleset 与 `production` Environment（含 `prevent_self_review`）；验证提交者无法自批、未点 Approve 前无 Release 资产；并跑 `SEC01`、`SEC02`、`SEC09` | 套餐不支持时 `github-setup.py` 退出 `1` 不降级；未审批零 Release；App Token 直推 `main` 返回 `403`/`422`；独立审批人点 Approve 后签发不可变 `manifest.json` | **真实双仓 PASS**（自动化机器审批；run `46125837916`；真实 Deployer 尚未执行） |
| **F02** mTLS + `session_token` + 严格 JSON | `离线只读` + `外部依赖` | 本地跑 `V-02`（`TestF02Local`）；联调环境跑 `SEC01` + `SEC08` + 真实星源 AgentEngine Checkpoint 与 Trace 扫描 | 本地与联调全拒越权，上下文与 Trace 零认证材料、零 `SSLKEYLOGFILE` 泄露 | 本地段 **已通过**；真实 Trace 联调待测 |
| **F03** KCI 沙箱隔离 | `外部依赖` + `破坏性注入` | 待 `cmd/buildexecd` 装配 `kci` 后端后，在真实星源 KCI 工作区沙箱执行 Canary 读取、生产网与 `169.254.169.254` 访问探测 + 正向可用对照 | Canary/生产网/元数据全部不可达，正向工具操作可用；留存 KCI 审计与 Canary 扫描报告 | **未接线**（缺 `kci` 装配与环境） |
| **F04** 无特权构建 + 契约测试零残留 | `外部依赖` | 在 Linux x86_64 宿主安装 `rootlesskit`/`buildkitd`/`buildctl` 并补齐受控正向代理/缓存预置后，启动 `cmd/buildexecd`，执行多阶段构建 + 临时 PG16 契约黑盒验证 + `SEC06`，销毁作业后核查宿主机容器/镜像/目录 | 无 `/var/run/docker.sock`、无 `--privileged`、编译期 `rootlesskit --net=none` 完成构建与契约测试，销毁后跨任务零残留 | **未验证**（需 Linux + 代理预置） |
| **F05** 无 `checkout` 推送 GHCR | `外部依赖` | 在真实 `student-app` 合并 PR 至 `main` 触发 `.github/workflows/image-publish.yaml` | `main-verify-build` 通过单测/Trivy HIGH+CRITICAL 阻断/SBOM；`image-publish` Job 无 `actions/checkout`、`test ! -d .git` 通过，成功推送 GHCR 并产出精确 `@sha256:digest` 的 `candidate.json` | **真实 Run PASS**（run `46123742334`，GHCR digest 与 candidate 绑定；公开 Package 匿名拉取已验证，独立部署宿主待提供） |
| **F06** `expand` 迁移 + ≤120s 自动回滚 | `破坏性注入` + `外部依赖` | 独立验收宿主依次跑 `DATA02`、`DEP02`、`DATA01` | `app_migrator` 一次性幂等完成；`app_rw` DDL 返回 `42501`；切流后注入故障 **≤ 120s** 自动切回 `N-1` 且新旧槽读写正常 | 本地 fixture 段 **已通过**（`20261127T114658Z-deploy`）；真实获批发布链待测 |
| **F07** 三窗口 `SIGKILL` 崩溃收敛 | `破坏性注入` + `外部依赖` | 独立验收宿主跑 `DEP05` | 在迁移后、Caddy 重载后未写 `state.json` 前、回滚中途分别 `SIGKILL`，重启 `Reconcile()` 均自动收敛至一致健康态 | 本地 fixture 段 **已通过**（`20261127T114658Z-deploy`，三窗口均命中） |
| **F08** 空白 Ubuntu LTS 单命令自举与端口扫描 | `外部依赖`（改变宿主配置） | 在全新 Ubuntu 22.04/24.04 LTS 云主机先跑 `bash scripts/bootstrap.sh --dry-run`，再跑 `sudo bash scripts/bootstrap.sh`（再重跑一次验证幂等 `CHANGES=0`），并从外部主机做全端口扫描 | 首次自举退出 `0`、二次重跑零变更；`/etc/student-app/secrets` 为 `0700 root:root`，`db_app_password`/`db_migrator_password` 为 `0400 10001:10001`；外部扫描仅开放 `80`/`443`/`SSH`，`5432`/`18080`/`18081` 与公网 `/internal/*`（`403`）不可达 | `--dry-run` 已过；空白 Ubuntu 正式自举待测 |
| **F09** 断 AgentKit 独立运行 | `破坏性注入` + `外部依赖` | 验收宿主配置防火墙黑洞阻断星源 AgentKit 端点，跑 `DEP07` | 断连期间人工审批发布、本地故障回滚与独立人类告警全部成功 | 本地 fixture 段 **已通过**（`20261127T114658Z-deploy`）；真实 AgentKit/GitHub 联调待测 |
| **F10** 异地加密备份恢复 RTO | `外部依赖` | 生产/预发主机跑 `scripts/backup-db.sh` 上传异地对象存储（rclone），另起空白实例跑 `scripts/restore-verify.sh`（或跑 `OPS01`） | 数据零丢失、Schema 版本与业务 Smoke 通过，实测 **`RTO ≤ 60 分钟`（`3600s`）**、**`RPO ≤ 24 小时`** | 本地隔离实例段 **已通过**；异地对象存储与生产/预发实例待测 |
| **阶段六** 连续 20 次样本发布与证据封包 | `外部依赖` + `破坏性注入` | 混合 `none` 与 `expand` 执行连续 **20 次正常获批发布** + 规定故障回滚演练，完成后执行 `make evidence-pack` | 连续 20 次正常发布 **≥ 19 次一次上线成功**（触发回滚不计入成功）；`SEC01–10` 100% 拒绝；`evidence/<UTC>/` 归档 `summary.json`、`deploy-events.jsonl`、`timings.json`、`audit-chain-verify.json`、`canary-scan-report.json`（全量 `0` 命中） | 待执行 |
| **阶段七** 空白环境独立复现与封版 | `外部依赖` | 全新空白云主机仅凭仓库文档、`scripts/github-setup.py`、`scripts/bootstrap.sh` 端到端走通从提案到上线、回滚、恢复与告警 | 零手工暗改独立复现通过；`student-ops/runbooks/` 与错误码字典 100% 对应 | 待执行 |

---

## 七、当前推荐分阶段验证顺序

1. **离线与本机无破坏**：运行 `make self-check`、修正后的 `V-02` 命令及 `SEC09`/`SEC10`；`V-05` 只对明确筛选且全部通过的证据根目录封包，不把历史失败 run 混入封版集合。
2. **单机 Linux Docker fixture 验收**：按统一前置条件重建 stage，再分别完整执行 `make verify-deploy`、`make verify-dr`。最终结论必须来自同一最终代码基线上的完整全绿 run，不能拼接跨 run 的单项 PASS。
3. **真实 GitHub 双仓 + 守护端联调**：配置 Ruleset 与 `production` 审批后实测 `F01`、`F05`、`SEC01–04`、`SEC08`；启动 broker 并配置 notifier CLI，验证真实 `DEP07`/`F09`；补齐受控代理/缓存后执行 `F04`、`SEC05–07`。
4. **空白 Ubuntu LTS + 星源 KCI 封版验收**：装配 `kci` 后端并实测 `F03`，随后执行 `F08`、异地 `F10`、阶段六连续 20 次真实获批发布及阶段七空白复现。以上外部项未完成前不得宣称整份验证计划全部通过。

---

## 八、2026-11-27 接续实测中间记录（历史，由 §九替代）

以下结果更新前文早期基线中的“待复验/未执行”状态，均来自真实 Docker + PostgreSQL + Caddy + 本仓二进制；发布授权源为显式选择的 fixture。

| 验证项 | 当前结果与证据 |
| --- | --- |
| `DEP01`–`DEP07`、`DATA01`–`DATA03` | 全部已在真实 stage 通过。完整 run `evidence/runs/20261127T101653Z-deploy` 验证其中 9 项；DEP07 的历史 outbox 游标问题修复后，于 `evidence/runs/20261127T103012Z-deploy` 复验通过 |
| `OPS01` / `OPS02` | `evidence/runs/20261127T102941Z-dr`：分别 11/11、10/10 checks；OPS01 RTO 3 秒、RPO 4 秒并核对恢复前后 tasks 行数 |
| 离线门禁 | `make self-check` 通过；Go 1.23.12 控制面与 student-app 测试/vet 通过 |
| `F06` / `F07` / `F09` 本地段 | DEP02/DATA01 自动回退、DEP05 三窗口 SIGKILL、DEP07 断 AgentKit 本地发布与独立告警均通过 |
| `F10` 本地隔离实例段 | 加密备份、空白 PG 恢复、真实 schema/tasks 行数比对与业务 Smoke 通过 |

上述结果不替代真实 GitHub `production` 审批、KCI、受控 BuildKit 网络、真实 GHCR、空白 Ubuntu 自举和连续 20 次发布验收。

---

## 九、当前交付状态（2026-11-27 外部审查整改后）

**本地可执行验收已全绿，但整份验证计划尚未全部完成。** 当前结论只覆盖下表，不覆盖真实外部设施；DEP/DATA/OPS 使用显式 `fixture` 发布授权源。

| 范围 | 当前结果 | 可复核证据 |
| --- | --- | --- |
| V-01 / V-02 / V-05 | PASS | self-check 与目标 Go 测试日志；有效/损坏审计链和非审计 JSONL 回归；最终封包 exit 0 |
| V-03 / V-04（SEC09/SEC10） | 2/2 PASS | `evidence/final/runs/20261127T113108Z-sec/summary.json` |
| V-06 student-app 本地闭环 | PASS | lint、dev-up、smoke、SIGTERM drain/exit 0、dev-down 全部实测通过 |
| DEP01–DEP07、DATA01–DATA03 | **单个 run 10/10 PASS，exit 0** | `evidence/final/runs/20261127T114658Z-deploy/summary.json` |
| OPS01 / OPS02 | **单个 run 2/2 PASS，exit 0** | `evidence/final/runs/20261127T113219Z-dr/summary.json` |
| 筛选证据集合封包 | PASS，无失败或未验证 run | `evidence/final/packs/20261127T115408Z/summary.json` |

DEP06 证据包含非空且一致的容器 StartedAt、活跃槽位和 source_sha；DEP02 原始 `deploy-events.jsonl` 含 `ERR_CANDIDATE_ROLLED_BACK`；DEP05 三个 atkill journal 均存在。DEP07 以 stage-owned AgentKit HTTP 进程的 SIGSTOP/CONT 形成本地黑洞，阻断期间按本次 release 校验告警，不替代真实防火墙与真实星源端点联调。独立证据包及 SHA-256 位于 `/tmp/shipmate-shared/delivery/shipmate-acceptance-20261127.tar.gz`。

### 真实 GitHub 验收（2026-11-28）

| 范围 | 当前结果 | 可复核证据（仓外） |
| --- | --- | --- |
| F01 自动化审批门禁 | PASS；审批前零 Release，审批后签发绑定 manifest | `/tmp/shipmate-shared/github-acceptance/f01-real-release-resume.json`、`f01-release-run-logs/` |
| F05 可信构建与 GHCR candidate | PASS；Trivy、无 checkout 发布、GHCR digest 绑定 | `/tmp/shipmate-shared/github-acceptance/f05-main-success.json`、`candidate.json` |
| SEC01–SEC04、SEC08 | **单 run 5/5、76/76 checks、exit 0** | `/tmp/shipmate-shared/github-acceptance/final/runs/20261128T083429Z-sec/summary.json` |
| Broker JCS 与封包 | 154 条链复算通过，封包 exit 0 | `/tmp/shipmate-shared/github-acceptance/final/packs/20261128T083736Z/summary.json` |

上述审批使用独立测试身份的机器凭据，不证明独立真人已审查 diff 或发布内容。GHCR 推送和 digest 绑定已经验证；公开 Package 的匿名 Registry API、`buildx imagetools inspect` 和实际 `docker pull` 均已通过，manifest 计算 digest 与 candidate 完全一致。本机 `docker manifest inspect` 对该 Docker v2 manifest 报 `unsupported manifest format`，因此以 Registry API 和 `buildx imagetools inspect` 复核 manifest；实际 pull 已成功。真实 manifest 已签发，真实 Deployer 上线仍等待独立隔离宿主。

### 当前仍未完成的外部验收

1. 真实 manifest 的 Deployer 上线，以及部署宿主的 GHCR 拉取权限验证。
2. 受控 BuildKit 网络、rootless 构建与网络/秘密越界负例：F04、SEC05–07。
3. 星源 KCI 与 AgentEngine 运行时：F03、F02/F09 的真实联调段；当前 `kci` 后端尚未装配，不能靠环境补配绕过。
4. 空白 Ubuntu 自举及外部端口扫描、异地对象存储恢复、连续 20 次真实获批发布和空白环境独立复现：F08、异地 F10、阶段六、阶段七。

因此，当前结论是“本地验收和真实 GitHub 指定外部链通过”，不是 verification-plan 全部验收完成或最终封版完成。
