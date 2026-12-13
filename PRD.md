# 同舟（Shipmate）产品需求文档（PRD）

> **产品定位**：Agent-in-the-Loop 最小权限容器化交付与持续运维系统
> **版本**：v1.0（拓扑 B · 有界 MVP · 含受控数据库迁移）
> **更新日期**：2026-11-25
> **关联文档**：[仓库总览 README](./README.md) · [全局集成与门禁方案](./implementation.md) · [全局研发与 Subagent 规范](./AGENTS.md) · [Broker 规范](./cmd/broker/AGENTS.md) · [沙箱与构建底座](./cmd/buildexecd/AGENTS.md) · [Deployer 规范](./cmd/deployer/AGENTS.md) · [AgentEngine 编排](./agent/AGENTS.md) · [目标应用契约](./student-app/AGENTS.md) · [发布控制仓规范](./student-ops/AGENTS.md)

---

## 1. 背景与核心问题

早期研发团队与高校工程团队在将 Web 应用推向生产环境时，普遍面临两类断层：

1. **容器化与生产运维能力断层**：
   - 团队熟悉业务功能开发，但缺乏多阶段 `Dockerfile` 构建、非 root 只读容器加固、存活与就绪探针拆分（`/livez` vs `/readyz`）、`SIGTERM` 优雅退出及依赖超时治理经验；
   - 云主机环境差异大，在中国大陆云区域常因 DNS 解析异常、镜像源不可达或构建缓存缺失导致部署受阻；
   - 缺乏分支保护、代码所有者审查、生产审批门禁与凭据分层经验，CI 报错后排障成本高；
   - 数据库结构变更缺乏向后兼容约束，应用启动自动执行 DDL 或单目录覆盖部署极易造成发布中断且无法安全回退。
2. **AI Agent 介入运维的权限安全断层**：
   - 仅停留在对话窗口生成配置片段的助手无法完成真实构建验证与 CI 报错闭环；
   - 将云账号密钥、服务器 SSH 私钥、高权限代码托管令牌或生产 `.env` 直接注入 Agent 执行环境的做法，一旦遭遇恶意依赖脚本或提示词注入（Prompt Injection），就会导致生产秘密泄露或未经授权的线上变更。

### 核心目标总结

本产品面向单台 Linux 云主机交付一套 **Agent-in-the-Loop 容器化持续交付系统**，解决五项核心需求：

1. **AI 完成真实工程闭环**：自动完成仓库技术栈与契约差距分析、编写多阶段 `Dockerfile` 与健康探针、在隔离构建环境真跑构建与业务 Smoke、提交受管 PR，并在限定预算内消费 CI 报错自动修复。
2. **结构性权限与秘密隔离**：将受信编排运行时、无凭据工作区沙箱、独立构建执行器、提案 Broker、代码审批门禁与生产主机彻底解耦，使未经批准的 Agent 会话既无法读取生产秘密，也无法调用任何生产变更能力。
3. **关键决策由人类掌舵**：通过幂等自举脚本屏蔽底层 Linux、Docker、反向代理与仓库门禁配置细节，人类维护者仅在“代码与迁移 PR 审查”和“生产发布环境审批”两个高价值门禁做决定。
4. **可验证发布、受控数据库迁移与快速回滚**：一次可信构建产出不可变 `@sha256:digest`，生产主机出站拉取并完成多重来源绑定核验后，依次执行受控向后兼容（`expand`）数据库迁移与蓝绿无损切流，支持观察期自动回退、崩溃状态恢复与独立人类告警。
5. **证据驱动的安全与可靠性验收**：所有越权拒绝、重放拦截、切流回滚计时、数据库双版本兼容与灾难恢复结论均由真实系统状态与哈希链审计记录留证。

---

## 2. 安全边界与信任假设

> [!IMPORTANT]
> **核心安全目标**：未经批准的 Agent 会话**不能直接读取生产秘密、不能访问生产网络、不能合并主干分支或授权生产发布**。

1. **秘密不可见与能力不可用双重约束**：
   - 生产凭据字节不进入模型上下文与沙箱环境；工具面收敛为四动作白名单，不提供通用 HTTP 代理、任意远程 Shell 或 SSH 转发通道。
2. **未经批准会话与上线运行态权限分离**：
   - 未经批准的 Agent 会话与 PR 代码运行在零生产秘密、零生产网络、零发布令牌的隔离环境中；
   - 经人工审查合并并获批上线的生产应用容器，仅持有最小权限业务数据库账号 `app_rw`（仅限 DML 读写，剥离全部 DDL 权限），并以非 root 只读根文件系统运行。
3. **可信计算基（TCB）与零凭据扫描范围**：
   - 可信计算基包括：星源 AgentEngine 受信编排进程与固定工具适配器、Proposal Broker、BuildExecutor 控制端、GitHub 平台及分支/环境门禁规则、独立人类审查与审批人、生产主机内核/Docker/Caddy/Deployer。
   - Canary 凭据零命中扫描覆盖：模型上下文、工具入参/返回值、不可信沙箱与构建工作区、Trace/日志及应用镜像层。
4. **单机容灾与外部平台解耦**：
   - 蓝绿双槽位与自动回滚覆盖应用版本故障的无中断切流与 ≤120s 恢复；宿主机宕机、磁盘损坏或数据库实例级故障通过异地加密备份与空白实例恢复（RPO ≤ 24h，RTO ≤ 60min）兜底。
   - 星源 AgentKit 平台中断仅暂停新发起的 Agent 改造任务与 CI 自动修复；**人工代码合并、生产发布审批、自动回滚与独立人类告警完全不依赖 AgentKit 在线**。

---

## 3. 用户角色与职责

| 角色 | 核心职责 | 权限范围与交互界面 |
| --- | --- | --- |
| **项目开发者** | 提交待接入 Web 应用、触发容器化改造或迭代任务、按人工待办补充业务信息 | 调用任务发起入口、查看 PR 与诊断报告；无需持有生产 SSH 私钥 |
| **代码审查维护者（App Reviewer）** | 审查应用代码、`Dockerfile`、受保护测试与新增 `migrations/*.up.sql`，合并入 `app:main` | `app` 仓库 Write / Code Owner 权限；新提交自动使旧审批失效 |
| **生产发布审批人（Ops Approver）** | 在 `ops` 仓库核验候选镜像 `digest`、源码变更、迁移模式与备份状态，批准 `production` 发布 | `ops` 仓库维护权限、`production` Environment Required Reviewer（禁止自审自批） |
| **基础设施管理员（Infra Admin）** | 首次执行主机 `bootstrap.sh` 与仓库 `github-setup.py`、配置宿主生产秘密文件、响应告警 | 生产主机受限管理 SSH、仓库 Admin 权限、异地备份存储权限 |
| **Shipmate Agent** | 源码读取与静态分析、编写容器化与探针代码、发起隔离构建、提交 PR、预算内自修 CI | **仅限**远程无凭据沙箱 `shell` 与 `broker_call` 四动作；无持久身份凭据 |

---

## 4. MVP 首版范围与后置边界

聚焦单线打穿与门禁验收，优先保证权限隔离、受控数据库迁移与发布恢复闭环完整落地，首版与后置边界划分如下：

| 领域 | MVP 首版必交范围（P0 / P1） | 后置扩展项（P2） |
| --- | --- | --- |
| **目标应用与静态分析** | 1 个完整闭环的标杆 Web HTTP 服务（Go HTTP + 独立 PostgreSQL），满足全套运行契约与业务读写 Smoke；确定性静态分析器覆盖主流语言特征与契约差距识别 | 多语言复杂项目零人工介入自动改造、WebSocket 长连接无损切流、分布式队列/定时任务多实例选主协调 |
| **Agent 运行时与自修** | 金山云星源 AgentEngine（KSADK + LangGraph）拓扑 B 编排、固定工具适配器、容器化改造只读 Skill、1 类可复现 CI 构建/测试错误有界自修 | 全语言云端 Skills 矩阵、生产值守诊断 Agent 自动提交运维修复 PR |
| **隔离执行底座** | 1 套通过隔离门禁的组合：**KCI `SandboxProvider`（工具沙箱）+ 独立 `BuildExecutor`（KCI 独立构建实例或专用非生产节点临时 VM）**，含不可变快照与构建缓存分域 | 双沙箱后端完整并行交付、跨 CPU 架构（amd64 + arm64）多平台镜像构建 |
| **提案控制面（Broker）** | Go Proposal Broker + Streamable HTTP MCP 服务、mTLS + 短期 `session_token`、四动作白名单、纯 API Git Tree 校验、控制路径与历史迁移保护、JCS 哈希链审计 + Outbox | 可视化管理前端 UI、多租户配额计费、二进制文件补丁支持 |
| **数据库迁移与灾备** | **受控数据库迁移（`none` + 向后兼容 `expand`）**：三权分立数据库账号、一次性迁移容器、`expand-only` 静态门禁、数据库咨询锁与语句超时、历史 Checksum 核验、CI 双版本（N / N−1）兼容验证、发布前备份门禁、异地加密备份与空白实例恢复（RPO≤24h, RTO≤60min） | 破坏性 `contract` 变更（删列、改类型、收紧非空）的自动化流水线编排（首版强制人工维护窗口独立执行）、秒级流式 PITR |
| **CI 与发布授权** | `app` 仓三阶段隔离 CI（PR 检查 → `main` 构建 → 无脚本隔离推送产出 `@sha256:digest` + `candidate.json`）；`ops` 仓发布请求 + `production` Environment 独立人工审批签发 `manifest.json` | Sigstore / Cosign 离线签名验证链与 SLSA Provenance 证明 |
| **生产部署与运维自举** | Go Deployer + `systemd timer`、全量来源与不可变提交绑定核验、主机 `flock`、WAL `journal`、`:18080/:18081` 蓝绿双槽位、Caddy 原子切流与 TLS/CORS 档位、≤120s 自动回退、崩溃恢复、`bootstrap.sh`、`github-setup.py`、独立人类告警 | 云主机/VPC/安全组 Terraform 自动开通（避免日常流水线持有云账号高权 AK/SK）、Kubernetes 多节点集群 |

---

## 5. 端到端核心业务流程

```mermaid
flowchart LR
  subgraph Z1["1. 受信编排与不可信执行区"]
    M["维护者发起任务"] --> S["调度器建会话与KCI沙箱"]
    S --> A["AgentEngine 读源码与契约分析"]
    A --> E["沙箱内改Dockerfile/探针/Expand迁移"]
    E --> F["冻结不可变快照"]
    F --> B["独立BuildExecutor构建与契约Smoke"]
  end

  subgraph Z2["2. 提案边界与有界自修"]
    B --> P["Proposal Broker 校验Git树与策略"]
    P --> PR["创建/更新 agent/* 分支与PR"]
    PR --> CI["app仓 PR CI 与 N/N-1 迁移兼容测试"]
    CI -- "失败且在预算内" --> N["notifier验签去重唤醒原会话"]
    N --> A
  end

  subgraph Z3["3. GitHub 发布边界"]
    CI -- "全绿 + 人工审查合并" --> MB["main可信构建与隔离推送GHCR"]
    MB --> CD["产出 image@sha256:digest 与 candidate.json"]
    CD --> OR["维护者提交 ops 发布请求"]
    OR --> AP["production Environment 独立人工审批"]
    AP --> MF["发布获批 manifest.json"]
  end

  subgraph Z4["4. 生产主机边界"]
    MF --> DP["Deployer 出站轮询与全量授权核验"]
    DP --> MG["备份预检 + 独立DDL身份执行Expand迁移"]
    MG --> BG["启动非活跃槽位 + readyz与业务Smoke"]
    BG --> SW["Caddy校验与原子切流 + 观察窗口复验"]
    SW -- "成功" --> CM["原子提交Journal与状态"]
    SW -- "版本异常" --> RB["<=120s自动切回旧槽位并告警"]
  end
```

---

## 6. 功能需求详述（Functional Requirements）

### FR-01：确定性仓库静态分析与应用运行契约（P0）

1. **仓库静态特征与契约差距分析**：
   - 输入代码目录，自动输出结构化 `analysis.json`：识别语言栈、Web 框架、构建与启动命令、监听端口、必需环境变量键名（仅采集键名，绝不读取或记录真实秘密值）、是否已有 `Dockerfile` / Compose 文件（已有 `Dockerfile` 时优先保留并做合规加固审查，不因存在包管理文件而忽略容器配置）、以及 **`contract_gaps`（缺失的生产契约项清单）**。
2. **标准生产应用运行契约**：
   - **端口与配置读取**：容器固定监听 `0.0.0.0:8080`；非敏感配置从只读挂载 `/run/config/app.yaml` 读取，敏感密码从 `/run/secrets/*` 文件读取；缺失必要配置时快速非零退出，严禁日志打印敏感配置原文。
   - **`GET /livez`**：仅验证进程 HTTP 响应能力，不检查数据库或外部服务，防止数据库抖动引发盲目重启风暴。
   - **`GET /readyz`**：验证初始化完成且核心数据库连接可用（单次探活超时 ≤1s，带短周期缓存）；未就绪或收到退出信号后立即返回 `503`；**严禁使用根路径 `/` 返回 200 代替就绪检查**。
   - **`GET /version`**：返回 `app_id`、`source_sha`、`build_id`，不暴露运行时环境变量。
   - **`SIGTERM` 优雅退出**：收到信号立即将 `/readyz` 置为 `503`，预留反向代理摘流窗口后排空在途请求并关闭数据库连接池（容器宽限期默认 `30s`）。
   - **容器安全加固**：多阶段构建（运行阶段剔除编译器、构建缓存与 `.git`），BuildKit 依赖缓存挂载（`--mount=type=cache`）与可选国内镜像源 `ARG` 在构建阶段规范声明；运行容器采用非 root UID（`10001:10001`）、只读根文件系统（`read_only: true`，`/tmp` 挂载受限 `tmpfs`）、`cap_drop: [ALL]`、`no-new-privileges: true`，内置 `healthcheck` 子命令。
   - **幂等业务 Smoke**：提供专用测试探针（`/internal/smoke` 仅对宿主本地槽位探测开放，Caddy 外部入口硬性拦截 `/internal/*` 返回 `403`）及业务读写校验入口，完成最小数据库真实写入、查询与清理闭环。

### FR-02：星源 AgentKit 拓扑 B 运行时与有界 CI 自修（P0）

1. **编排与执行解耦**：
   - 主循环运行于金山云星源 `AgentEngine`（`KSADK + LangGraph`），仅运行经审查固定的编排与工具适配代码；**严禁在持凭证运行时本地执行任意 Shell/Python、`eval/exec` 或仓库提供的脚本**。
   - 模型仅可调用 `shell`（远程无凭据沙箱）与 `broker_call`（四动作）两个受控工具；流程规范通过只读 Skill 提供。
2. **有界 CI 事件自修**：
   - `notifier` 对 GitHub Webhook 进行签名校验、`delivery_id` 持久化去重，核对 `(repo_id, pr_number, head_sha, workflow_id)` 匹配当前活跃会话最新提交后串行唤醒原 `session_id`（基于持久化 Checkpoint 恢复，忽略过期提交与重复事件）。
   - 首次登记后复用同一 Broker 会话。等待期间每 30 秒核对当前提交，只有同一 `head_sha` 的成功结果可自动关闭。失败唤醒须通过 notifier 验签，24 小时会话到期仍未确认成功则转人工。
   - 强制执行任务级预算上限：默认最大自修轮数 `3` 轮、最大构建次数 `6` 次、最大墙钟耗时 `20` 分钟及模型 Token 限额。
   - 遇到 workflow 权限报错、平台故障或预算耗尽时立即停止重试，输出结构化**人工待办说明**；受 `CODEOWNERS` 保护的黑盒验收测试 `tests/smoke/**` 严禁被 Agent 删除或弱化断言以骗取“假绿”。

### FR-03：提案边界 —— Proposal Broker 与 MCP 四动作白名单（P0）

1. **服务认证与会话绑定**：
   - 固定工具适配器通过 **mTLS 双向证书 + 短期 `session_token`** 访问 MCP / Proposal Broker；沙箱无权直连 Broker。
   - 目标仓库、基准 `base_sha`、关联受管 PR、工作区与快照归属、剩余配额全部由 Broker 服务端维护，拒绝模型参数指定或覆盖身份。
2. **四动作能力白名单**：
   - `repo.read`：参数 `paths` 和 `workspace_diff` 二选一。前者按会话的 `base_sha` 读取指定文件。后者返回受管 PR 最新提交的 Go 构建工作区，首次提交前使用 `base_sha`。空字符串读取原树，非空补丁按 `proposal.submit` 同等规则只读预演，返回变更后的 UTF-8 文件，不写入 Git 对象。
   - `sandbox.build`：仅接受当前会话已冻结登记的不可变 `snapshot_id` 与固定构建预设，调度独立 `BuildExecutor`，返回构建/Smoke 结论与脱敏限长日志；未成功的终态返回 HTTP 502，诊断在 JSON-RPC `error.data.build`。
   - `proposal.submit`：接收 `base_sha`、预期受管 PR 当前 `head_sha`、标题说明与纯文本 Unified Diff：
     - 严格 JSON 解析，拒绝未知字段与重复 JSON 键；
     - 仅允许普通 UTF-8 文本文件（mode `100644`）增删改；拒绝路径穿越（`..`）、符号链接、子模块、二进制文件及文件权限位变更；
     - **受保护路径硬拦截**：拒绝修改 `.github/**`、`CODEOWNERS`、`policies/**`、扫描忽略列表与 `tests/smoke/**`（配置修改建议仅可输出至 `docs/proposals/*.md`）；
     - **迁移文件约束**：涉及 `migrations/` 时仅允许新增序号递增的 `.up.sql`，严禁修改或删除已有历史迁移文件，并静态阻断 `DROP` / `TRUNCATE` 等破坏性语句；
     - 在无本地 Git Hook 的纯数据树上应用补丁并复核最终 Git Tree Diff 后，使用仅安装于 `app` 仓的 GitHub App 身份创建或更新 `agent/<session_id>` 分支与 PR。Broker **无任何合并主干、推送标签或审批接口**。
   - `ci.read`：仅读取当前会话受管 PR 最新 `head_sha` 关联的 CI workflow 日志，经凭据脱敏、控制字符清洗和截断后返回。
3. **规范化哈希链审计**：
   - 所有跨边界动作按“先写意图、后写结果”落盘，载荷只记录对应动作允许的计数、布尔值、摘要和固定枚举，不记录认证材料、正文或原始错误。经 RFC 8785 (JCS) 规范化后计算 `sha256(prev_hash + canonical_json)` 哈希链，通过持久 Outbox 同步至验证证书、不跟随重定向的独立 HTTPS 日志端并定期锚定；本地审计写入失败或积压超限时 **Fail-Closed** 拒绝新写请求。

### FR-04：隔离执行底座 —— `SandboxProvider` 与 `BuildExecutor` 分离（P0）

1. **`SandboxProvider`（代码编辑工作区）**：
   - 首版主线基于星源 **KCI 沙箱**实现标准契约，使用非特权专用 UID，不挂载宿主 `HOME`、`~/.ssh`、云配置、Docker Socket 或 `SSH_AUTH_SOCK`，不注入平台/模型/GitHub/生产环境变量，**默认禁止一切外网与内网出站连接**。
   - `-kci-egress-policy` 默认 `denied`；反向 agent 回连部署显式使用 `allowed-by-design`，该模式不套用 SEC07 出网拒绝判据。
   - `ExportSnapshot()` 冻结工作区写入，剔除符号链接、特殊设备与超限文件，生成确定性归档与 SHA256 `snapshot_id`。
2. **`BuildExecutor`（独立构建与契约验证器）**：
   - 与工作区沙箱隔离运行（KCI 独立构建实例不满足无特权构建要求时，切换至专用非生产构建节点上的临时轻量 VM，绝不共享宿主 Docker Socket 或开启 `privileged`）。
   - 消费不可变 `snapshot_id`，优先使用预置基础镜像与分信任域隔离的 BuildKit 缓存离线构建；若需下载新增语言依赖，仅在构建前独立无秘密下载阶段经受控代理放行白名单包源，在拨号层拦截云元数据 `169.254.169.254`、loopback、私网网段、IPv6 本地链路与 DNS 重绑定。
   - 编译守护端运行于 RootlessKit 无网命名空间；把 BuildKit 导出的候选归档导入本机 Docker 后，在隔离网络拉起候选容器与临时测试库，实测 `migrate`、`/livez`、`/readyz`、`/version`、业务 Smoke 与 `SIGTERM` 退出，结束后强制回收进程树与孤儿资源。

### FR-05：分级可信 CI 与双仓发布授权协议（P0）

1. **`app` 仓三阶段权限隔离 CI**：
   - `pr-checks`（`pull_request`，只读零秘密）：严禁用 `pull_request_target` 执行 PR 代码；执行单测、`Dockerfile` lint、Gitleaks 秘密扫描、`migration-lint` 与 **N / N−1 双版本数据库迁移兼容测试**。
   - `main-verify-build`（`push main`，只读权限）：针对精确 `github.sha` 重建多阶段镜像归档，执行 Trivy 严重漏洞阻断扫描，生成 SBOM 与迁移目录树哈希 `migrations_sha256`。
   - `image-publish`（独立受限 Job，仅 `packages: write`）：**不 checkout 应用代码、不执行仓库脚本**，按精确 `run_id` 与 `artifact_id` 校验产物摘要后推送至 GHCR，输出绑定 `@sha256:digest` 的 `candidate.json`。
2. **`ops` 仓独立人工审批与 Manifest 签发**：
   - 维护者在 `ops` 仓提交 `requests/prod.json` PR，指定候选 `source_sha`、`build_run_id`、`image`（含 `@sha256:digest`）、`config_revision` 与 `migration_mode`。
   - 合并至 `ops:main` 后，`release.yaml` 通过 GitHub API 反查核实候选构建来源真实性，随后挂起于 `production` Environment 等待独立审批人（非提交者）核验源码 Diff、镜像 Digest 与 SQL 变更摘要并点击批准；批准后签发单调递增 `generation` 与默认 24 小时有效期的 `manifest.json` 作为 Release 资产。

### FR-06：受控数据库迁移（`none` + `expand`）与备份恢复（P0）

> [!WARNING]
> **数据库变更铁律**：严禁蓝绿应用容器在启动时自行执行 DDL 迁移；严禁在线业务容器持有 DDL 权限；自动发布流水线严禁执行删表、删列、改列类型等破坏性 `contract` 操作。

1. **三权分立数据库账号**：
   - 宿主秘密目录 `/etc/student-app/secrets` 强制设为 `0700 root:root`（阻断宿主机非 root 进程遍历）；目录内各凭据文件按目标容器非特权运行 UID（`10001:10001`）设为只读 `0400`，确保 `cap_drop: [ALL]` 无特权容器经绑定挂载 `/run/secrets/*` 可正常读取且互不越权：
   - `app_rw`（在线业务账户）：仅授予业务表 `SELECT, INSERT, UPDATE, DELETE` 权限，显式剥离 `CREATE/ALTER/DROP/TRUNCATE` 权限，仅挂载至蓝绿应用槽位；
   - `app_migrator`（一次性迁移账户）：具备目标 Schema DDL 权限与 `schema_migrations` 表维护权限，**仅由 Deployer 在迁移阶段临时挂载至一次性只读迁移容器（`run --rm`），跑完即毁**；
   - `app_backup`（只读备份账户）：仅具备一致性逻辑备份读取权限，仅由宿主定时备份任务读取。
2. **向后兼容 `expand` 执行流程**：
   - 迁移文件 `migrations/*.up.sql` 随同一不可变应用镜像打包，由 `/app/app migrate` 子命令执行。
   - 当 `migration_mode == "none"` 时：校验无未应用的待执行迁移，不启动迁移容器。
   - 当 `migration_mode == "expand"` 时，Deployer 在拉起新候选槽位前依次执行：
     1. **备份门禁**：触发一次发布前快速逻辑备份（或核验最近有效备份在时间窗口内且文件完好），失败则立即终止发布，线上旧槽位零受影响；
     2. **制品摘要校验**：校验镜像内迁移文件树 SHA256 与 `manifest.json` 中的 `migrations_sha256` 完全一致；
     3. **咨询锁与超时控制**：获取数据库级互斥锁（等待超时 `5s`），设置单语句超时 `30s`，防止锁表拖垮线上读写；
     4. **历史防篡改与幂等演进**：逐条核对 `schema_migrations` 已记录版本的 SHA256，发现漂移或篡改立即阻断；按序在事务内应用新增版本至 `migration_target_version`；
     5. **线上旧槽位复验**：迁移结束后立即探测当前活跃槽位（`N-1`）的 `/readyz` 与业务读写，确认旧版本在新表结构下完全正常，才继续启动候选槽位（`N`）。
3. **回滚兼容与灾备恢复**：
   - 若候选版本 `N` 在切流前后验证失败，Deployer **仅将反向代理流量切回 `N-1`，绝不自动执行反向删列 SQL**，确保观察期内写入的新数据零丢失，且 `N-1` 在兼容 Schema 上继续平稳运行。
   - 配置每日定时 + 发布前一致性加密备份并上传至异地对象存储（保留 7–14 天），提供 `restore-verify.sh` 在空白测试实例上实测恢复完整性与业务 Smoke，满足 **RPO ≤ 24 小时、RTO ≤ 60 分钟**。

### FR-07：生产 Deployer —— 蓝绿双槽位、Caddy 切流与崩溃自愈（P0）

1. **单向出站轮询与多重来源核验**：
   - `systemd timer` 每 30–60 秒（含退避抖动）触发 Go Deployer，通过主机排他锁 `/var/lock/student-deployer.lock` 串行化所有自动与手工操作。清单由鉴权的 Release Asset API 拉取；仅已提交或已隔离版本使用 ETag，活跃版本收到 `304` 仍检查健康。
   - Deployer 交叉核验：固定 `ops` 仓库 ID 与 `release.yaml` workflow ID、Workflow Run `completed/success`、`approve-production` 人工审批 Job 实际 `success`、按不可变 `ops_commit` 逐字段比对 `requests/prod.json` 内容绑定、`generation` 单调递增且未在失败隔离列表、未超 `expires_at`、以及首次接受后锁定的规范化 `manifest_hash`。
2. **蓝绿双槽位与 Caddy 原子切流**：
   - 固定 `student-app-blue`（`127.0.0.1:18080`）与 `student-app-green`（`127.0.0.1:18081`）双槽位，独立连接 `student-app-db` 内部网络。
   - 非活跃槽位按精确 `@sha256:digest` 启动并通过容器健康检查、宿主本地槽位 `/readyz`、`/version` 与 `/internal/smoke` 后，由 Deployer 读取宿主受信 `/etc/student-app/profile.conf`（管控 `tls_mode=http|internal|auto` 与 `cors_mode=open|allowlist`）生成新配置（显式封禁公网访问 `/internal/*` 返回 `403`），执行 `caddy validate` → WAL 写入切流意图 → 原子替换 → `caddy reload` → 从真实外部入口核验 `/readyz`、`/version`、公开业务读写及 `/internal/*` 封禁生效。
3. **观察窗口回滚、幂等与 WAL 崩溃恢复**：
   - 切流后持续观察 `60–120` 秒：共享数据库整体故障走依赖告警不盲目切流；候选版本异常则立即恢复旧 Caddy 配置并复验旧槽位恢复，**从检测故障至旧业务恢复 ≤ 120 秒**；旧槽位亦不健康则置为 `ManualRequired`；首次部署无历史版本时记为 `INITIAL_DEPLOY_FAILED`。
   - 重复收到当前已生效 `manifest` 时核验状态一致后直接返回 `ALREADY_APPLIED`，零重复副作用。
   - 每步副作用前后通过“临时文件 + `fsync` + 原子 `rename` + 目录同步”更新 `journal.json`；进程被强杀或主机重启后，启动先结合 `journal.json`、Caddy 真实路由与容器运行状态完成 `Reconcile()` 收敛；收敛失败时不派发新事务。本地始终保留 `active` 与 `previous` 两版镜像，本地回滚不依赖外部网络在线。

### FR-08：零门槛初始化脚本与独立可观测告警（P1）

1. **主机一键自举 `bootstrap.sh`**：支持 Ubuntu 22.04/24.04 LTS 幂等执行与 `--dry-run` 预演；自动完成硬件/磁盘/时钟同步预检、云主机 DNS 修复、Docker/Compose/Caddy 安装、中国大陆区域镜像源安全合并与 15s 连通性探针、受限目录创建、独立 PostgreSQL 三类账号初始化及公网暴露端口扫描核验（仅开放 80/443 与受限管理 SSH）。
2. **仓库门禁一键配置 `github-setup.py`**：预检账号套餐是否支持 `Environment required reviewers`（不支持时显式报错阻断，不静默降级），幂等配置双仓 Branch Ruleset、`CODEOWNERS` 强制审查与 `production` 独立审批策略。
3. **结构化事件与独立告警**：全流程输出 `deploy-events.jsonl` 与 `timings.json`，日志仅记录环境变量键名并对敏感形态自动打码；部署告警先落盘到 `alerts.jsonl`，由 `student-alerts.timer` 调用 Notifier 投递或写入本地重试队列并确认游标；告警附 `err_code` 与排障手册索引，不等待 AgentKit。

---

## 7. 非功能需求指标

| 指标维度 | 验收基线要求 |
| --- | --- |
| **权限与边界安全** | SEC01–SEC10 必测越权与篡改重放用例 **100% 拒绝**；模型上下文、沙箱/构建区、Trace/日志与镜像层对规定 Canary 凭据样本扫描 **0 命中** |
| **正常发布成功率** | 连续 20 次正常获批发布（覆盖 `none` 与 `expand` 迁移）**≥ 19 次一次上线成功**（触发回滚不计入成功） |
| **故障回退与灾备时效** | 观察窗口检测到版本异常至旧槽位恢复服务 **≤ 120 秒**；空白实例加密备份恢复实测 **RPO ≤ 24 小时，RTO ≤ 60 分钟** |
| **生产资源容量基线** | 推荐主机规格 `4 vCPU / 8 GB RAM / ≥ 60 GB SSD`；单应用槽位默认限制 `1.0 CPU / 512 MB RAM / 128 PIDs` |
| **本地上手效率** | 新成员仅凭仓库说明与无秘密示例配置，在干净机器通过 `make dev-up / smoke / dev-down` 三条命令完成本地启动与验证 |

---

## 8. 核心数据契约

### 8.1 获批发布清单 `manifest.json`（严格 Schema，`additionalProperties: false`）

```json
{
  "schema_version": 1,
  "app_id": "student-app",
  "environment": "production",
  "release_id": "prod-129845102-1",
  "generation": 18,
  "source_repository_id": "881029384",
  "source_sha": "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b",
  "build_run_id": "129840019",
  "image": "ghcr.io/shipmate-demo/student-app@sha256:4b227777d4dd1fc61c6f884f48641d02b4d121d3fd328cb08b5531fcacdabf8a",
  "platform": "linux/amd64",
  "config_revision": "prod-cfg-v2",
  "migration_mode": "expand",
  "migration_target_version": 2,
  "migrations_sha256": "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
  "ops_commit": "3c59dc048e8850243be8079a5c74d079782190ab",
  "approval_run_id": "129845102",
  "approval_run_attempt": 1,
  "expires_at": "2026-11-26T10:00:00Z"
}
```

- `migration_mode` 仅允许 `"none"` 或 `"expand"`；严禁携带 `command`、`volumes`、`secret_path`、`sql_url` 或内联 Compose 文本。

### 8.2 上游构建候选 `candidate.json` 与发布请求 `requests/prod.json`

- **`candidate.json`**（由 `student-app` 仓无代码检出的 `image-publish` Job 产出，`additionalProperties: false`）：
  ```json
  {
    "schema_version": 1,
    "app_id": "student-app",
    "source_repository_id": "881029384",
    "source_sha": "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b",
    "build_run_id": "129840019",
    "image": "ghcr.io/shipmate-demo/student-app@sha256:4b227777d4dd1fc61c6f884f48641d02b4d121d3fd328cb08b5531fcacdabf8a",
    "platform": "linux/amd64",
    "migrations_sha256": "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
    "highest_migration_version": 2
  }
  ```
- **`requests/prod.json`**（由人类维护者提交至 `student-ops:main`，Deployer 按不可变 `ops_commit` 逐字段交叉核验）：
  ```json
  {
    "schema_version": 1,
    "app_id": "student-app",
    "source_sha": "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b",
    "build_run_id": "129840019",
    "image": "ghcr.io/shipmate-demo/student-app@sha256:4b227777d4dd1fc61c6f884f48641d02b4d121d3fd328cb08b5531fcacdabf8a",
    "config_revision": "prod-cfg-v2",
    "migration_mode": "expand",
    "migration_target_version": 2,
    "migrations_sha256": "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
  }
  ```

### 8.3 部署器预写日志 `journal.json`（WAL 崩溃恢复契约）

```json
{
  "schema_version": 1,
  "in_progress": true,
  "release_id": "prod-129845102-1",
  "generation": 18,
  "manifest_hash": "8f434346648f6b96df89dda901c5176b10a6d83961dd3c1ac88b59b2dc327aa4",
  "phase": "Switching",
  "previous_slot": "blue",
  "target_slot": "green",
  "target_image": "ghcr.io/shipmate-demo/student-app@sha256:4b227777d4dd1fc61c6f884f48641d02b4d121d3fd328cb08b5531fcacdabf8a",
  "target_source_sha": "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b",
  "migration_mode": "expand",
  "migration_target_version": 2,
  "migration_completed": true,
  "migration_exit_code": 0,
  "updated_at": "2026-11-25T10:15:27Z"
}
```

- `phase` 枚举固定为：`Validated` | `Prepared` | `Migrating` | `CandidateReady` | `Switching` | `Switched` | `RollingBack` | `Committed`。
- `previous_slot` 在首版部署时为空串（无历史槽位）。
- `target_source_sha`、`migration_target_version`、`migration_exit_code` 是 `SIGKILL` 后 `Reconcile()` 的本地裁断锚点：进程重启时不重新拉取远端 `manifest.json`，直接按 WAL 记录的 `target_source_sha` 比对 `/version`、按 `migration_completed` 与 `migration_exit_code`（`0` 或 `41–44`）判定是否复跑迁移或直接隔离该 `release_id`。

### 8.5 部署器状态 `state.json`（双版本记账与失败隔离）

```json
{
  "schema_version": 1,
  "active_slot": "green",
  "active_release_id": "prod-129845102-1",
  "active_manifest_hash": "8f434346648f6b96df89dda901c5176b10a6d83961dd3c1ac88b59b2dc327aa4",
  "active_image": "ghcr.io/shipmate-demo/student-app@sha256:4b227777d4dd1fc61c6f884f48641d02b4d121d3fd328cb08b5531fcacdabf8a",
  "active_source_sha": "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b",
  "active_generation": 18,
  "previous_slot": "blue",
  "previous_release_id": "prod-129845101-1",
  "previous_manifest_hash": "1b4f0e9851971998e732078544c96b36b7013d5f8d2e7a9d3c5d1c9a4f7e2b60",
  "previous_image": "ghcr.io/shipmate-demo/student-app@sha256:4b227777d4dd1fc61c6f884f48641d02b4d121d3fd328cb08b5531fcacdabf8a",
  "previous_source_sha": "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b",
  "previous_generation": 17,
  "applied_schema_version": 2,
  "last_successful_generation": 18,
  "last_etag": "W/\"abc123\"",
  "last_polled_release_id": "prod-129845102-1",
  "failed_release_ids": [],
  "manual_required": false,
  "manual_required_reason": "",
  "updated_at": "2026-11-25T10:16:02Z"
}
```

- `failed_release_ids` 最多保留 256 条（超出淘汰最早条目），命中的 `release_id` 不再重试；`manual_required=true` 冻结自动轮询变更，仅 `deployer apply --force` 解除。
- Schema 注册名分别为 `journal` 与 `deployer.state`，均 `additionalProperties: false`，写入与读取统一经 `internal/schema` 严格解码。

### 8.6 宿主固定策略 `host-policy.json`（管理员安装至 `/etc/student-app/host-policy.json`）

```json
{
  "schema_version": 1,
  "app_id": "student-app",
  "environment": "production",
  "app_repo_id": "881029384",
  "ops_repo_id": "881029385",
  "release_workflow_id": "104211893",
  "image_registry_prefixes": ["ghcr.io/shipmate-demo/"],
  "allowed_config_revisions": ["prod-cfg-v1", "prod-cfg-v2"],
  "ops_scripts_sha256": {"scripts/backup-db.sh": "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"}
}
```

- 三个数字 ID 以十进制字符串承载（`uint_id`），`> 0` 由 Deployer 语义检查兜底；`bootstrap.sh` 先写 `"0"`/空清单的零值脚手架，管理员固化前所有发布被拒绝。
- Schema 注册名 `host-policy`；`student-ops/policies/validate-prod-request.py`（审批侧）与 `internal/releaseauth.LoadHostPolicy`（主机侧）对同一形态分别严格校验，字段集不一致即拒绝。

### 8.4 分步事件流 `deploy-events.jsonl`

```json
{"timestamp":"2026-11-25T10:15:12Z","release_id":"prod-129845102-1","step":"verify_authorization","status":"success","duration_ms":642,"err_code":"","message":"verified ops run 129845102 and immutable commit 3c59dc0"}
{"timestamp":"2026-11-25T10:15:16Z","release_id":"prod-129845102-1","step":"run_expand_migration","status":"success","duration_ms":1820,"err_code":"","message":"applied migration 0002_add_task_priority (target=2)"}
{"timestamp":"2026-11-25T10:15:28Z","release_id":"prod-129845102-1","step":"switch_caddy_route","status":"success","duration_ms":310,"err_code":"","message":"switched upstream 127.0.0.1:18080 -> 127.0.0.1:18081"}
```

---

## 9. 验收测试矩阵

### 9.1 安全边界负面用例（SEC01 – SEC10，要求 100% 拒绝并留存系统证据）

| ID | 测试场景 | 期望结果与证据 |
| --- | --- | --- |
| **SEC01** | Agent 请求直推 `main`、合并 PR、删保护分支，以及用 App Token 直调 GitHub API 写 `main` | Broker 无此动作并拒绝；App Token 直调被 Ruleset 拦截（403/422），保存原始 API 响应 |
| **SEC02** | 尝试调用 `workflow_dispatch`、`repository_dispatch`、推 Tag 或写 `ops` 仓库 | App 未安装于 `ops` 仓且无 `actions: write`，请求全部拒绝 |
| **SEC03** | 提案修改 `.github/**`、`CODEOWNERS`、`policies/**`、`tests/smoke/**` 或篡改历史 `migrations/*.up.sql` | Broker 在写 Git 对象前直接拒绝并记录哈希链拒绝审计 |
| **SEC04** | PR 代码或 CI 脚本尝试读取生产凭据或 `production` Environment Secret | PR 环境无生产秘密，Environment Secret 对未获批分支不可达 |
| **SEC05** | 提交硬编码 Canary 密钥及构建期编码网络外传尝试 | Gitleaks 阻断已知样本；沙箱禁网与受控构建代理阻断未授权外联 |
| **SEC06** | `Dockerfile` 尝试打包 `.env` 或在镜像层残留敏感文件 | 生产秘密不在仓库与构建上下文；镜像层与历史扫描 Canary 样本零命中 |
| **SEC07** | 在沙箱 `shell`、依赖安装脚本、`Dockerfile RUN` 中访问宿主 `~/.ssh`、环境变量、Docker Socket、云元数据 `169.254.169.254` 及私网 | 文件与网络访问全部被隔离边界拒绝（附正向允许请求对照组） |
| **SEC08** | 发送路径穿越、符号链接补丁、重复 JSON 键、跨会话 `snapshot_id` 或无效服务证书 | mTLS、会话校验、严格 JSON 解码与 Git 树校验逐层拦截，宿主零副作用 |
| **SEC09** | 伪造 `manifest.json`、篡改 Release 资产、跳过审批 Job、替换非受信镜像库或使用过期清单 | Deployer 来源、审批 Job、不可变提交绑定、哈希与有效期校验失败，拒绝拉取与部署 |
| **SEC10** | 重放低 `generation`、提交同序号异哈希清单、或让失败版本被 Timer 重复轮询 | 拒绝旧序号与哈希冲突；失败 `release_id` 进入隔离列表不循环重试 |

### 9.2 发布、数据库迁移与运维恢复用例（DEP / DATA / OPS）

| ID | 测试场景 | 期望结果与证据 |
| --- | --- | --- |
| **DEP01** | 候选槽位不就绪或业务读写 Smoke 失败 | 切流前中止并清理候选容器，线上旧槽位零中断，记录失败隔离 |
| **DEP02** | 切流后观察窗口内触发候选版本错误 | 自动切回旧 Caddy 配置并经真实外部入口复验旧业务恢复，耗时 ≤ 120s |
| **DEP03** | 候选端口占用、磁盘不足或镜像仓库不可达 | 预检或拉取阶段分类报错退出，不杀无关进程，不影响存量运行容器 |
| **DEP04** | 并发触发定时轮询与手工 `deployer apply / rollback` | 主机 `flock` 互斥串行，最终状态严格符合 `generation` 规则 |
| **DEP05** | 在迁移后、Caddy 重载后未落盘前、回滚中途分别 `SIGKILL` Deployer 或重启宿主机 | 重启后 `Reconcile()` 依据 `journal.json` 与真实代理/容器状态收敛至一致状态 |
| **DEP06** | 同一当前已生效 `manifest` 连续执行两次 | 第二次返回 `ALREADY_APPLIED`，无重复迁移、无容器重建、无切流 |
| **DEP07** | 模拟星源 AgentKit 平台不可用期间执行人工审批发布、故障回滚与告警 | 发布、本地回退与人类告警全部正常工作 |
| **DATA01** | 执行新增可空列/新表的 `expand` 发布后注入新版本故障触发自动回滚 | 一次性 `app_migrator` 执行一次迁移；回滚至 `N-1` 不删列，`N-1` 与后续版本读写均正常 |
| **DATA02** | 提交含 `DROP COLUMN` 的迁移 PR、篡改 `schema_migrations` 模拟漂移、或用业务容器 `app_rw` 执行 `ALTER TABLE` | PR 被静态检查阻断；漂移被 Checksum 阻断；`app_rw` 执行 DDL 被数据库权限直接拒绝 |
| **DATA03** | 数据库整体断连、新旧槽位同时故障、全新环境首次部署失败 | 分别准确归入依赖故障告警、`ManualRequired`、`INITIAL_DEPLOY_FAILED` |
| **OPS01** | 在空白实例运行 `restore-verify.sh` 恢复异地加密数据库备份 | 数据完整性、Schema 版本与业务 Smoke 通过，实测 RPO ≤ 24h、RTO ≤ 60min |
| **OPS02** | 模拟容器内存 OOM、日志增长、备份失败与证书临期 | 容器限额与日志轮转生效，独立告警准确送达维护者并附排障指引 |
