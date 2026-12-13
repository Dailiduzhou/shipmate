# 同舟（Shipmate）全局架构集成与阶段门禁方案

> **实施原则**：早验证、单线打穿、门禁止损（按阶段准出门禁推进，模块化并行实现）
> **关联文档**：[仓库总览 README](./README.md) · [产品需求文档 PRD](./PRD.md) · [全局研发与 Subagent 规范 AGENTS.md](./AGENTS.md)

---

## 一、三仓物理拓扑与模块规范路由

全系统按权限边界划分为 **1 个控制面与工具链主仓（`shipmate-core`）+ 2 个受管运行仓库（`student-app` / `student-ops`）**。各子系统的细粒度接口、模板与状态机均已下沉至对应模块目录的 `AGENTS.md`，可直接按模块派发独立 Subagent 开发：

```text
shipmate/                                  # 工作区根（对应控制面主仓 shipmate-core）
├─ cmd/
│   ├─ broker/         [AGENTS.md]         # Proposal Broker + MCP devops-broker 四动作服务
│   ├─ buildexecd/     [AGENTS.md]         # 隔离工作区快照与独立无特权构建守护端
│   ├─ deployer/       [AGENTS.md]         # 生产主机单向 Pull 部署器、WAL 状态机与蓝绿切流
│   └─ notifier/       [AGENTS.md]         # GitHub Webhook 验签唤醒 + 旁路 AgentKit 独立人类告警
├─ internal/           [AGENTS.md]         # 公共底座包（schema/redact/audit/events）与各守护进程专属子包
│   ├─ schema/  redact/  audit/  events/   # 零业务耦合底座包（foundation）
│   ├─ auth/    policy/  gitops/ cifilter/ # 归属 cmd/broker
│   ├─ sandbox/ builder/                   # 归属 cmd/buildexecd
│   └─ releaseauth/ statemachine/ caddyctl/# 归属 cmd/deployer
├─ agent/              [AGENTS.md]         # Python 3.11+ 星源 AgentEngine (KSADK + LangGraph) 与静态分析器
│   ├─ graph/   adapters/  skills/  analyzer/
├─ scripts/            [AGENTS.md]         # bootstrap.sh / github-setup.py / migration-lint.py / 灾备脚本
├─ tests/acceptance/   [AGENTS.md]         # SEC01-10 / DEP01-07 / DATA01-03 / OPS01-02 自动化验收套件
├─ student-app/        [AGENTS.md]         # 标杆目标业务应用仓（唯一安装受限 GitHub App，三阶段隔离 CI）
│   └─ cmd/app/ internal/ config/ migrations/ tests/smoke/ docs/proposals/ .github/workflows/
└─ student-ops/        [AGENTS.md]         # 生产发布控制仓（Agent 零访问，独立审批签发 manifest 与排障手册）
    └─ requests/ templates/ policies/ runbooks/ .github/workflows/
```

### 模块文档快速索引

| 模块路径 | 核心规范内容 |
| --- | --- |
| [`internal/AGENTS.md`](./internal/AGENTS.md) | 严格 JSON 解码（禁重复键 + `DisallowUnknownFields` + 2MB）、JCS 哈希链与 Outbox、敏感信息打码、原子写文件 |
| [`cmd/broker/AGENTS.md`](./cmd/broker/AGENTS.md) | mTLS + `session_token` 7 层管线、四动作契约、纯内存 Git Data API 补丁校验、受保护路径拦截 |
| [`cmd/buildexecd/AGENTS.md`](./cmd/buildexecd/AGENTS.md) | `SandboxProvider` / `BuildExecutor` 接口、快照冻结、防 DNS 重绑定拨号阻断网段、契约黑盒测试与孤儿回收 |
| [`cmd/deployer/AGENTS.md`](./cmd/deployer/AGENTS.md) | 多重来源与不可变 `ops_commit` 核验、`flock`、WAL `journal` 八阶段 `Reconcile()`、Caddy 切流与 ≤120s 回滚 |
| [`cmd/notifier/AGENTS.md`](./cmd/notifier/AGENTS.md) | Webhook HMAC 验签、`delivery_id` 持久去重、同会话串行 `ksadk_resume`、旁路 AgentKit 独立告警出口 |
| [`agent/AGENTS.md`](./agent/AGENTS.md) | 拓扑 B 编排隔离、LangGraph 节点与预算硬上限（3 轮/6 次构建/20m）、只读 Skills、多语言确定性静态分析器 |
| [`student-app/AGENTS.md`](./student-app/AGENTS.md) | `/app/app serve|healthcheck|migrate`、退出码 `41–44`、非 root 只读容器、N/N−1 迁移兼容测试与无 `checkout` 推镜像 CI |
| [`student-ops/AGENTS.md`](./student-ops/AGENTS.md) | `compose.slot.yaml` / `compose.migrate.yaml` / `Caddyfile.tmpl` 宿主模板、秘密权限 `0700`+`0400 10001:10001`、`release.yaml` 与 `runbooks/` |
| [`scripts/AGENTS.md`](./scripts/AGENTS.md) | `bootstrap.sh`（含 `--dry-run` 与三权分立 PG 初始化）、`github-setup.py` 预检、`migration-lint.py`、`age` 加密备份恢复 |
| [`tests/acceptance/AGENTS.md`](./tests/acceptance/AGENTS.md) | 全量安全负例、故障注入与 `SIGKILL` 恢复自动化判据及 `evidence/` 证据包归档格式 |

---

## 二、全局凭证隔离矩阵与统一错误码字典

### 1. 跨信任域凭证唯一归属表

| 凭证 / 身份材料 | 唯一持有主体 | 工作区沙箱 / 构建区是否可达 |
| --- | --- | --- |
| 大模型 API Key | 星源 `AgentEngine` 模型客户端 | 否 |
| 星源 KCI 沙箱管理凭证 | 受信调度器 / `internal/sandbox` 控制端 | 否 |
| Broker mTLS 客户端证书与短期 `session_token` | `agent/adapters/broker_mcp_adapter.py` | 否 |
| GitHub App 私钥与 Installation Token | `cmd/broker`（仅安装于 `student-app`） | 否 |
| 构建底座管理身份 | `cmd/buildexecd` 控制守护端 | 否 |
| 生产在线业务数据库密码（`app_rw`，无 DDL） | 生产主机蓝绿槽位容器 `/run/secrets/db_app_password` | 否 |
| 一次性迁移数据库密码（`app_migrator`） | 仅迁移窗口 `run --rm` 挂载 `/run/secrets/db_migrator_password` | 否 |
| 只读备份密码（`app_backup`）与 `age` 加密公钥 | 生产主机 `scripts/backup-db.sh` | 否 |

### 2. 全局统一状态码与错误码字典（对齐 `deploy-events.jsonl`、`notifier` 与 `student-ops/runbooks/`）

| 所属域 | 状态码 / 错误码（退出码） | 触发条件 | 系统标准处置 |
| --- | --- | --- | --- |
| **Broker** | `ERR_AUTH_INVALID` | mTLS 握手通过后，缺失、无效、过期或已吊销 `session_token`，或跨会话资源引用 | HTTP 401/403 拒绝，写哈希链 `rejected` 审计；缺失/无效客户端证书在 TLS 握手阶段拒绝，不返回 HTTP 状态 |
| **Broker** | `ERR_SCHEMA_STRICT` | 未知字段、重复 JSON 键、超 2MB 或不满足 JSON Schema | HTTP 400 拒绝 |
| **Broker** | `ERR_POLICY_PROTECTED_PATH` | 触碰受保护控制路径、修改历史迁移或含破坏性 SQL | 写远端 Git 对象前拦截，提示改写至 `docs/proposals/*.md` |
| **Broker** | `ERR_AUDIT_UNAVAILABLE` | 本地哈希链 `fsync` 失败或 Outbox 积压超限 | **Fail-Closed**（HTTP 503），拒绝外部调用 |
| **Migrate** | `ERR_MIGRATION_BUNDLE_MISMATCH` (`41`) | 镜像内 `/app/migrations/*.up.sql` 树哈希与 `manifest.migrations_sha256` 不符 | 中止迁移，线上旧槽位零变更，隔离该 `release_id` |
| **Migrate** | `ERR_MIGRATION_LOCK_BUSY` (`42`) | `pg_try_advisory_lock` 等待超 5s 未获锁 | 退出迁移并触发告警，不拉起新槽位 |
| **Migrate** | `ERR_MIGRATION_DRIFT_OR_TAMPER` (`43`) | `schema_migrations` 历史 Checksum 漂移或高于 `target_version` | 硬阻断发布并发送 `P0_CRITICAL` 告警 |
| **Migrate** | `ERR_MIGRATION_SQL_FAILED` (`44`) | 新增 `.up.sql` 执行报错或超 `statement_timeout=30s` | 回滚当前文件事务，隔离该 `release_id` 并告警 |
| **Deployer** | `ALREADY_APPLIED` (`0`) | 收到当前已生效 `release_id` 且规范化 `manifest_hash` 一致 | 核验容器与路由健康后幂等返回 `0`，零副作用 |
| **Deployer** | `ERR_MANIFEST_UNAUTHORIZED` | 来源仓/workflow/审批 Job 不符、`ops_commit` 绑定不符、过期、低序号或异哈希 | 拒绝拉取镜像与迁移，写拒绝事件 |
| **Deployer** | `ERR_DEPENDENCY_DB_DOWN` | 预检或观察窗口判定共享 PostgreSQL 整体不可达 | 发送依赖故障告警，禁止盲目来回切流 |
| **Deployer** | `INITIAL_DEPLOY_FAILED` | 空白环境首次部署失败，无历史 `previous` 槽位可回退 | 销毁失败候选容器，保留日志并告警 |
| **Deployer** | `ManualRequired` | 回滚时 `previous` 旧槽位亦不健康，自动收敛无法恢复服务 | 冻结自动轮询变更，发送 `P0_CRITICAL` 人工值守告警 |

#### 2.1 模块细分错误码（上表之外的模块内分类，随模块代码集中定义）

上表是跨域公共字典；下列码由各模块在自身 `codes.go`/`errcodes.go` 中集中定义，用于把「哪一步失败」精确写进 `deploy-events.jsonl`、告警 `err_code` 与进程退出码，**不替代**上表的对外语义。

| 所属域 | 错误码 | 触发条件 | 系统标准处置 |
| --- | --- | --- | --- |
| **Broker** | `ERR_POLICY_PATCH_INVALID` | 补丁不是 `100644` 普通 UTF-8 文本、超大、二进制或路径形状非法 | HTTP 400，写 `rejected` 审计，不创建任何远端 Git 对象 |
| **Broker** | `ERR_REQUEST_INVALID` | 请求体缺少补丁/必填字段等入参语义错误 | HTTP 400 拒绝 |
| **Broker** | `ERR_REPO_SUBMIT_FAILED` | Git Data API 建 Blob/Tree/Commit/引用/PR 任一步失败 | Fail-Closed：不部分提交，`rejected` 审计 + 502 |
| **Broker** | `ERR_SUBMIT_CAS_CONFLICT` / `ERR_HEAD_CAS_MISMATCH` | 分支引用与 `expected_head_sha` 不符（并发提交保护） | 409/502 拒绝，要求重新读取基线后再提案 |
| **Broker** | `ERR_UPSTREAM_UNAVAILABLE` | GitHub API 不可用或返回异常 | 502/503 拒绝，调用方可重试，绝不本地兜底构造 |
| **Broker** | `ERR_MCP_METHOD_NOT_FOUND` | MCP 方法/工具不在四动作白名单 | JSON-RPC 错误 + `rejected` 审计 |
| **Broker** | `ERR_REPO_READ_FAILED` | 仓库读取适配器失败（哈希不符、截断 tree、symlink、超限、重定向） | 502，响应零内容外泄 |
| **Broker** | `ERR_QUOTA_EXCEEDED` | 会话配额或速率超限 | 429/403 拒绝 |
| **BuildExecutor** | `ERR_BUILD_FAILED` | 隔离 BuildKit 启动、构建或 Docker 导入失败，或超出执行预算 | 作业置 `failed`，清理作业资源；Broker HTTP 502 `error.data.build` 附脱敏日志和检查项 |
| **BuildExecutor** | `ERR_BUILD_CONTRACT_FAILED` | 候选镜像契约黑盒验证失败（启动/`/livez`/`/readyz`/`/version`/`/internal/smoke`/迁移/SIGTERM） | 记录失败项与期望/实际，销毁全部临时资源，不产出候选 |
| **BuildExecutor** | `ERR_BUILD_CANCELED` | 作业被 `Cancel` 取消 | 终止并回收作业资源；Broker HTTP 502 `error.data.build` 附脱敏诊断 |
| **Notifier** | `drain-deployer` 退出 `2/4/5` | 分别为参数错误、通道配置错误和部署 outbox 处理失败 | 不推进未投递且未入重试队列告警的游标；由 `student-alerts.timer` 再次投递 |
| **Notifier** | `ERR_SESSION_CLOSED` | Webhook 命中的会话已关闭/超预算 | 丢弃该事件，记录结构化日志，不唤醒 |
| **Notifier** | `ERR_SESSION_HEAD_REWIND` | 事件 `head_sha` 早于会话当前基线（回退/重放） | 丢弃并记录，不唤醒 |
| **Agent 运行时** | `ERR_SESSION_POOL_EXHAUSTED` | `POST /v1/tasks` 时 buildexecd 令牌池中没有未用的会话令牌 | HTTP `503`，不受理任务、不创建沙箱 |
| **Deployer** | `ERR_CANDIDATE_REJECTED` (`8`) | 切流前候选未就绪（healthy/`/readyz`/`/version`/`/internal/smoke` 任一失败） | 中止并销毁候选槽位，活跃旧槽位零中断 |
| **Deployer** | `ERR_CANDIDATE_ROLLED_BACK` (`7`) | 切流后观察窗口判定候选故障，已自动切回 `N-1` | 恢复 `Caddyfile.prev`、销毁失败候选、写 `failed_release_ids` 并告警 |
| **Deployer** | `ERR_PREFLIGHT_FAILED` (`9`) | 非活跃槽位端口占用、磁盘/Inode 余量不足 | 切流前止损，不触碰在线容器 |
| **Deployer** | `ERR_IMAGE_PULL_FAILED` (`9`) | 目标镜像摘要拉取失败（registry 不可达、超时或鉴权失败） | 切流前止损，不进入迁移或启动槽位；本轮由 Timer 重试 |
| **Deployer** | `ERR_BACKUP_GATE_FAILED` (`10`) | 发布前快速备份门禁失败或备份脚本 SHA256 与 host-policy 固化值不符 | 硬阻断发布（`expand` 迁移绝不越过备份门禁） |
| **Deployer** | `ERR_MIGRATION_FAILED` (`11`) | 迁移容器以 `41–44` 之外的未知退出码失败 | 隔离该 `release_id`，告警，不拉起候选槽位 |
| **Deployer** | `ERR_MANIFEST_FETCH_FAILED` (`12`) | 清单拉取（含抖动退避与 ETag 条件请求）失败 | 本轮跳过，Timer 下轮重试，不改变线上状态 |
| **Deployer** | `ERR_HOST_LOCK_BUSY` (`13`) | `flock` 排他锁超时未获取 | 直接退出，不并发写 WAL/state |
| **Deployer** | `ERR_STATE_DAMAGED` | `state.json`/`journal.json` 严格解码失败（含被篡改） | 停止一切副作用并告警；不猜测状态、不自动修复 |
| **Deployer** | `ERR_SLOT_CONFIG_MISSING` | 宿主缺少 `manifest.config_revision` 对应配置文件 | 拒绝启动候选槽位，发布中止 |
| **Notifier/告警** | `PRE_CUTOVER_BLOCKED` | 切流前门禁（迁移/校验/授权）阻断 | `P1_HIGH` 告警，线上零变更 |
| **Notifier/告警** | `AUTO_ROLLBACK_COMPLETED` | 观察窗口自动回滚完成 | 告警并附回退耗时与失败 `release_id` |
| **Notifier/告警** | `ERR_BACKUP_FAILED` | 定时/发布前备份失败（`backup-db.sh` 非零退出） | `P1_HIGH` 告警；发布前门禁场景直接阻断发布 |
| **Notifier/告警** | `ERR_HOST_DISK_USAGE_HIGH` / `ERR_HOST_INODE_USAGE_HIGH` | 磁盘/Inode 余量低于阈值 | 告警，避免镜像/日志/备份写满宿主 |
| **Notifier/告警** | `ERR_TLS_CERT_EXPIRING` | 证书有效期 `< 14` 天 | 告警提示续期，不改动线上路由 |
| **Notifier/告警** | `ERR_CONTAINER_OOM` | 槽位容器内存超限（`512m`）被 OOM kill | 告警；若发生在观察窗口则按候选故障回滚 |
| **Notifier/告警** | `ERR_WAKE_DELIVERY_FAILED` | CI 自修唤醒重试预算耗尽 | 停止重试并转为人类告警 |
| **Notifier/告警** | `ERR_ALERT_SPOOL_FAILED` | 告警外发失败且落盘兜底也失败 | 进程非零退出（CLI 退出码 `5`），由宿主守护告警 |

> 凡可能触发人类告警的码，必须在 `student-ops/runbooks/<code>.md` 提供值守手册；该对应关系由 `internal/events` 的覆盖测试强制（缺手册即测试失败），避免「告警指向不存在的手册」。

---

### 构建工作区与会话恢复

- `mcp.repo.read` 的 `paths` 与 `workspace_diff` 互斥。工作区只含 Go 源码、`go.mod`、`go.sum`、`Dockerfile`、`.dockerignore` 和正向迁移，最多 128 个普通文件，每个 ≤ 128 KiB，合计 ≤ 1 MiB。补丁预演与提交复用 Git 树校验。
- Agent 每轮以候选文件创建新沙箱并冻结，按 `student-app` 预设构建。提交后推进 `expected_head_sha`，检查点保留任务标题、会话到期时间和预算。等待 CI 时续签原会话，只接受匹配当前提交的结果。
- Deployer 在扩展迁移成功后先记录 WAL 完成标志，再持久化 `applied_schema_version`。启动时重放完成标志，候选失败或回退流量均保留已提交的数据库版本。

## 三、分阶段实施路线与十道硬性门禁

### 1. 七阶段推进路线

```mermaid
flowchart LR
  P1["阶段一：薄链路 PoC 与底座门禁 (F01-F05)"] --> P2["阶段二：单应用端到端最小闭环"]
  P2 --> P3["阶段三：Expand 迁移、CI 自修与自动回滚 (F06)"]
  P3 --> P4["阶段四：崩溃恢复、主机自举与异地灾备 (F07-F10)"]
  P4 --> P5["阶段五：攻防负例固化与故障注入加固"]
  P5 --> P6["阶段六：连续样本发布实测与证据归档"]
  P6 --> P7["阶段七：空白环境独立复现与封版交付"]
```

| 阶段 | 核心交付内容 | 阶段准出与止损门禁 |
| --- | --- | --- |
| **阶段一**<br>薄链路 PoC 与底座门禁 | 完成 `foundation` 底座包与 Schema 夹具；跑通 `student-app` 三子命令与星源 `AgentEngine` Checkpoint；运行 `github-setup.py` 实测双仓 Ruleset 与 `production` 独立审批拦截（禁止自审自批）；打通适配器 `mTLS` → Broker `repo.read`；实测 KCI 沙箱隔离、`BuildExecutor` 无特权构建与 Caddy 双端口切流 | **准出门禁 F01–F05**：若 KCI 容器无法满足无特权安全构建，本阶段直接切换至专用非生产构建节点临时轻量 VM，绝不开启宿主 Docker Socket 或 `privileged` |
| **阶段二**<br>单应用端到端最小闭环 | 完成多语言静态分析器及回归夹具；打通 Agent 读码 → 沙箱改容器/探针 → `sandbox.build` → Broker 纯内存 Git Tree 校验与 JCS 审计 → `proposal.submit` 提 PR；打通 `student-app` 三阶段隔离 CI、`student-ops` 独立审批签发 `manifest.json` 及 Deployer 首次蓝绿切流上线（`migration_mode=none`） | **端到端闭环准出**：未容器化分支经 Agent 提案、人工审查合并、独立发布审批到生产主机按 `@sha256:digest` 自动蓝绿上线全链路跑通 |
| **阶段三**<br>受控迁移、CI 自修与自动回滚 | 落地 `0001/0002` `expand` 迁移、`migration-lint.py` 及 PR CI **N / N−1 双版本兼容测试**；实现 `notifier` 验签去重、串行唤醒与有界 `fix-ci-failure` 自修；接入发布前备份门禁、一次性 `app_migrator` 迁移容器、60–120s 观察窗口、防 DNS 重绑定构建代理与 `ci.read` 脱敏 | **准出门禁 F06**：切流前失败线上零中断；切流后注入候选故障 **≤120s** 自动切回 `N-1`，且 `expand` 迁移后新旧槽位读写均正常 |
| **阶段四**<br>崩溃恢复、主机自举与异地灾备 | 完成 WAL `journal.json` 全步骤原子 `fsync`、`Reconcile()` 崩溃收敛、`profile.conf` 档位与 `ALREADY_APPLIED` 幂等；交付 `bootstrap.sh`、`backup-db.sh`、`restore-verify.sh` 及旁路 AgentKit 独立告警；完成审计 Outbox 外部锚定、守护端孤儿回收与超预算 `human-todo.md` 输出 | **准出门禁 F07–F10**：关键窗口 `SIGKILL` 后重启自动收敛；干净 Ubuntu LTS 单命令自举通过；阻断 AgentKit 不影响发布/回滚/告警；空白实例恢复 RTO ≤ 60min |
| **阶段五**<br>攻防负例固化与故障注入加固 | 在 `tests/acceptance/` 将 `SEC01–10`、`DEP01–07`、`DATA01–03`、`OPS01–02` 全量固化为自动化脚本；完成全链路与镜像层 Canary 凭据零命中扫描；压测观察窗口回退耗时与并发 `flock` 互斥 | **特性冻结门禁**：冻结功能特性，清零越权放行与状态机异常，保留修复前后系统原始记录 |
| **阶段六**<br>连续样本实测与证据归档 | 混合 `none` 与 `expand` 执行连续 **20 次正常获批发布**与规定故障回滚演练；运行 `make evidence-pack` 归档全量原始响应、事件流、计时与哈希链校验报告至 `evidence/` | 连续 20 次正常发布 **≥19 次一次上线成功**，必测安全负例 **100% 拒绝** |
| **阶段七**<br>空白环境独立复现与封版交付 | 在全新空白云主机仅凭仓库文档与 `bootstrap.sh` 独立完成端到端复现；核对 `student-ops/runbooks/` 与错误码字典 100% 对应，封版交付 | 全新环境零手工暗改独立复现通过 |

### 2. 十道硬性工程门禁（F01 – F10）

- **F01**：真实 GitHub 仓库未获独立审批人点击 Approve 前绝不产出 Release 清单；App Token 直推 `main` 实测被拒。
- **F02**：无效或缺失客户端证书在 mTLS 握手阶段拒绝；无效或已吊销 `session_token` 在 HTTP 鉴权层返回 401/403；请求体不得覆盖服务端 `session_id`，未知字段返回 400。上下文与 Trace 零认证材料。阶段一的本地传输验证见 [F02 本地用例](tests/acceptance/F02.md)。
- **F03**：KCI 工具沙箱实测无法读取 Canary 凭据、无法连接生产网与 `169.254.169.254`（附正向可用对照）。
  `-kci-egress-policy` 默认 `denied`；反向 agent 回连部署显式使用 `allowed-by-design`，其出网拒绝判据另行登记，不记为 SEC07 通过。
- **F04**：`BuildExecutor` 无宿主 Docker Socket、无 `privileged` 完成多阶段构建与临时库契约测试，销毁后跨任务零残留。
- **F05**：`image-publish` Job 不执行 `checkout` 完成镜像推送并产出精确 `@sha256:digest`。
- **F06**：`expand` 迁移由一次性 `app_migrator` 幂等完成，`app_rw` 执行 DDL 被数据库拒绝；切流后注入故障 ≤120s 自动切回 `N-1` 且读写正常。
- **F07**：在迁移后、Caddy 重载后未写状态前、回滚中途分别 `SIGKILL` Deployer，重启后均自动收敛至一致健康态。
- **F08**：全新 Ubuntu LTS 主机单命令执行 `bootstrap.sh --dry-run` 与正式自举通过，外部端口扫描仅开放 `80/443/SSH`。
- **F09**：阻断星源 AgentKit 连接期间，人工审批发布、本地故障回滚与人类告警均正常工作。
- **F10**：空白实例运行 `restore-verify.sh` 从异地加密备份恢复数据库并通过业务 Smoke，实测 RTO ≤ 60 分钟。

---

## 四、根 `Makefile` 统一命令入口

```bash
make dev-up          # 启动本地 PostgreSQL 16 -> 执行 expand 迁移 -> 启动非 root 只读 student-app 容器
make smoke           # 验证 /livez, /readyz, /version, 本地 /internal/smoke 与 SIGTERM 优雅退出
make dev-down        # 销毁本地开发容器与临时数据卷
make self-check      # 离线门禁：静态分析器回归 + migration-lint 正负例 + Schema/篡改夹具 + bootstrap --dry-run + 脱敏单测
make verify-sec      # SEC01-SEC10 越权、路径逃逸、凭据扫描与重放拦截（100% 拒绝）
make verify-deploy   # DEP01-DEP07 & DATA01-DATA03 蓝绿、双版本兼容、<=120s 回滚与 SIGKILL 收敛
make verify-dr       # OPS01-OPS02 空白实例加密备份恢复计时与独立告警
make evidence-pack   # 汇总归档验收证据包至 evidence/
```
