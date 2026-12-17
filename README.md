# 同舟（Shipmate）

> **Agent-in-the-Loop 最小权限容器化交付与持续运维系统**
> 在零生产秘密暴露、零越权变更通道的前提下，让 AI Agent 完成真实容器化改造、隔离构建与有界 CI 自修，并由人类掌舵代码审查与生产审批，实现受控向后兼容（`expand`）数据库迁移、Caddy 蓝绿无损切流与 ≤120s 故障自愈。

---

## 初学者快速上手（`shipmate` CLI）

本地试跑可选 [Node.js 22 示例](examples/node-starter/) 或 [Python 示例](examples/python-starter/)，都只用标准库。

从 GitHub Releases 下载对应平台的 `shipmate-<os>-<arch>.tar.gz`，用同一版本的 `SHA256SUMS` 核对摘要，解压后把 `shipmate` 放入 `PATH`。也可在同舟根目录运行 `go build -o shipmate ./cmd/shipmate` 和 `export PATH="$PWD:$PATH"`。

### 接入双仓

准备两个有 `main` 分支的仓库，将应用仓和运维仓的完整名称分别存入 `APP_REPO` 和 `OPS_REPO`。将示例推到应用仓根目录，用 `GITHUB_TOKEN` 或 `--token-file` 提供 GitHub 令牌。在同舟根目录运行以下命令。

```bash
set -euo pipefail
shipmate doctor
shipmate init --apply --dir examples/node-starter --app-repo "$APP_REPO" \
  --ops-repo "$OPS_REPO" --profile web-stateless --mode solo
```

`--apply` 为有变更的仓库分别创建接入 PR，去掉它可先在本地检查缺口、生成模板。按 `shipmate-init/NEXT_STEPS.md` 审查合并、绑定发布工作流并配置宿主策略。同机多应用需分别指定 `--app-id` 和 `--slot-ports "${BLUE_PORT}:${GREEN_PORT}"`，让各自的部署器加载生成的 `host/deployer.env`。

### 首次搭建宿主

在 Linux 主机上用 `scripts/bootstrap.sh --profile web-stateless --mode solo --with-controlplane --app-repo "$APP_REPO" --dry-run` 预览，核对后去掉 `--dry-run` 执行。

自举完成后，在宿主上用 root 安装或升级控制面二进制。`sudo shipmate host install --release v1.1.0` 从 GitHub Release 下载与主机架构对应的控制面安装包，核对摘要后替换 `broker`、`buildexecd`、`student-deployer` 和 `student-notifier`，并写入运行时镜像引用；安装前在运行的服务会重启并确认保持运行，未运行的服务保持不变。安装包里每个文件的目标架构必须与宿主一致，否则在替换前退出。安装全程持有宿主级锁，另一个安装正在进行时直接退出。主机无法访问 GitHub 时，先把安装包上传到宿主，再运行 `sudo shipmate host install --bundle <安装包> --sha256 <发布页上的摘要>`。加上 `--dry-run` 只打印安装计划。

用 [`scripts/generate-oci-spec.py`](scripts/generate-oci-spec.py) 生成基础镜像清单。第三方依赖用 `shipmate preload --ecosystem pip` 或 `shipmate preload --ecosystem npm`，通过 `--input` 指定锁定版本的依赖文件，`--out` 指定输出清单。将清单交给 `buildexecd` 预下载，详见 [Node 示例](examples/node-starter/README.md)。

### 改造与发布

配置 `SHIPMATE_RUNTIME_URL` 和 `SHIPMATE_RUNTIME_API_KEY_FILE` 后，用 `deploy` 提交改造任务。完整示例已有成功的主分支构建时，直接从 `release` 开始。

```bash
set -euo pipefail
shipmate deploy --app-repo "$APP_REPO" --preset web-generic --title "补齐容器化和健康检查契约"
# 审查并合并应用 PR，等待 main 的 image-publish.yaml 成功后再发起发布。
shipmate release --app-repo "$APP_REPO" --ops-repo "$OPS_REPO" --mode solo
```

单人模式输入 `DEPLOY` 确认合并。团队项目在初始化、自举和发布时统一用默认的 `--mode team`，由独立审查人合并发布 PR，再批准 `production` 环境。在宿主执行 `shipmate status` 查看健康状态和回滚目标，需要切回上一版时运行 `shipmate rollback` 并输入 `ROLLBACK`。

---

## 一、端到端系统拓扑

```mermaid
flowchart LR
  subgraph Z1["1. 受信编排与隔离执行区"]
    DEV["开发者发起任务"] --> AE["AgentEngine (KSADK + LangGraph)"]
    AE -- "shell" --> SB["KCI 工作区沙箱\n(禁网 / 零凭据)"]
    SB -- "冻结不可变快照" --> BE["独立 BuildExecutor\n(无特权构建 + 契约 Smoke)"]
  end

  subgraph Z2["2. 提案边界与有界自修"]
    AE -- "mTLS + 四动作" --> BK["Proposal Broker\n(纯 API Git Tree + 哈希链审计)"]
    BK --> PR["student-app: agent/* PR"]
    PR --> CI["PR CI + N/N-1 迁移兼容测试"]
    CI -- "失败(<=3轮)" --> NT["notifier 验签去重唤醒"]
    NT --> AE
  end

  subgraph Z3["3. 双仓可信构建与独立审批"]
    CI -- "人工审查合并 main" --> MB["可信构建 + 无 checkout 隔离推 GHCR"]
    MB --> OPS["student-ops 发布请求 + 独立人工审批"]
    OPS --> MF["签发不可变 manifest.json"]
  end

  subgraph Z4["4. 生产主机单向拉取与蓝绿自愈"]
    MF --> DP["Deployer 出站轮询 + 多重来源绑定核验"]
    DP --> MIG["发布前备份门禁 + 一次性 Expand 迁移"]
    MIG --> BG["非活跃槽位启动 + readyz/Smoke"]
    BG --> CAD["Caddy 原子切流 + 60-120s 观察窗口"]
    CAD -- "版本故障" --> RB["<=120s 自动切回 N-1 + 独立告警"]
  end
```

---

## 二、目录结构与模块化文档地图（Subagent-Ready）

仓库已按**零写冲突边界**建立完整模块目录并将规范拆分至各模块专属 `AGENTS.md`，支持多 Subagent 按模块并行开发：

### 1. 全局文档

| 文档 | 内容定位 |
| --- | --- |
| [**AGENTS.md**](./AGENTS.md) | 全局工程姿态（反保守叠甲）、**10 模块 Subagent 并行写边界矩阵**、编码基线与八条硬边界 |
| [**PRD.md**](./PRD.md) | 产品需求（FR-01–08）、核心 JSON 数据契约（`manifest` / `candidate` / `requests/prod` / `journal` / `deploy-events`）与验收矩阵 |
| [**implementation.md**](./implementation.md) | 三仓拓扑集成、全局凭证归属表、统一错误码字典、七阶段推进路线与十道硬门禁（`F01–F10`） |

交付与验收入口（先读索引）：

| 文档 | 内容定位 |
| --- | --- |
| [**docs/README.md**](./docs/README.md) | 文档索引：按「第一次进来读什么」排序 |
| [**docs/project-status.md**](./docs/project-status.md) | 项目现状与新手友好度评估：阶段 A–C 已实现能力、实机验收结论与剩余上手门槛 |
| [**docs/delivery.md**](./docs/delivery.md) | 交付说明：交付物、验收结论、复现路径、残留风险 |
| [**docs/acceptance-report.md**](./docs/acceptance-report.md) | 验收报告：22 套用例、阶段六七、KCI 后端补验、证据边界 |

### 2. 各模块目录与专属规范

| 模块目录 | 专属文档 | 模块职责概要 |
| --- | --- | --- |
| `internal/` | [`internal/AGENTS.md`](./internal/AGENTS.md) | 严格 JSON/Schema 解码、敏感信息打码、RFC 8785 JCS 哈希链审计与事件底座包 |
| `cmd/broker/` | [`cmd/broker/AGENTS.md`](./cmd/broker/AGENTS.md) | Proposal Broker + `devops-broker` MCP 四动作、mTLS + `session_token`、纯内存 Git Tree 校验 |
| `cmd/buildexecd/` | [`cmd/buildexecd/AGENTS.md`](./cmd/buildexecd/AGENTS.md) | KCI `SandboxProvider` 快照冻结、独立无特权 `BuildExecutor`、防 DNS 重绑定受控代理 |
| `cmd/deployer/` | [`cmd/deployer/AGENTS.md`](./cmd/deployer/AGENTS.md) | 生产 Pull 部署器、`ops_commit` 绑定核验、`flock`、WAL `journal` 崩溃收敛与 Caddy 蓝绿切流 |
| `cmd/notifier/` | [`cmd/notifier/AGENTS.md`](./cmd/notifier/AGENTS.md) | GitHub Webhook 验签去重串行唤醒 + 旁路 AgentKit 的独立人类告警出口 |
| `cmd/shipmate/` | [`cmd/shipmate/main.go`](./cmd/shipmate/main.go) | 面向使用者的引导式 CLI（`doctor` / `init` / `preload` / `deploy` / `release` / `status` / `rollback` / `host install` 与中文排障建议） |
| `examples/` | [`examples/python-starter/`](./examples/python-starter/README.md)、[`examples/node-starter/`](./examples/node-starter/README.md) | 零第三方依赖 Python 与 Node.js 22 无状态示例（各含完整加固版与 `raw-beginner/` 练习版） |
| `agent/` | [`agent/AGENTS.md`](./agent/AGENTS.md) | `AgentEngine`（`KSADK` + `LangGraph`）编排、只读 Skills 与多语言确定性静态分析器 |
| `student-app/` | [`student-app/AGENTS.md`](./student-app/AGENTS.md) | 标杆 Go HTTP + PostgreSQL 16 应用（`serve/healthcheck/migrate`）、Expand 迁移与三阶段隔离 CI |
| `student-ops/` | [`student-ops/AGENTS.md`](./student-ops/AGENTS.md) | 独立生产发布控制仓（固定 Compose/Caddy 模板、秘密挂载权限、`release.yaml` 与 `runbooks/`） |
| `scripts/` | [`scripts/AGENTS.md`](./scripts/AGENTS.md) | `bootstrap.sh`、`github-setup.py`、`migration-lint.py`、`age` 异地加密备份与空白恢复验证 |
| `tests/acceptance/` | [`tests/acceptance/AGENTS.md`](./tests/acceptance/AGENTS.md) | `SEC01–10` / `DEP01–07` / `DATA01–03` / `OPS01–02` 自动化验收套件与证据包生成 |

---

## 三、标准化开发与验证命令（`Makefile` 契约）

当前实现可运行 `make self-check` 与 `make dev-up` → `make smoke` → `make dev-down`。`self-check` 运行 Go 单测、分析器回归、迁移门禁黑盒用例和自举计划，不启动生产服务。`make stage` / `verify-sec` / `verify-deploy` / `verify-dr` / `evidence-pack` 是全链路验收入口，已接入 Makefile，但需要真实宿主、镜像仓库与云沙箱；复现步骤见 [`docs/delivery.md`](./docs/delivery.md) 第四节。

```bash
# 本地无秘密闭环（仅使用 student-app/config/example.yaml）
make dev-up          # 启动本地 PostgreSQL 16 -> 执行 expand 迁移 -> 启动非 root 只读应用容器
make smoke           # 验证 /livez, /readyz, /version, 本地 /internal/smoke 与 SIGTERM 优雅退出
make dev-down        # 销毁本地开发容器与临时数据卷

# 提交前必跑离线快速自检（14 项全量门禁）
make self-check      # Go 全包 -race（含 cmd/shipmate）、student-app、Python agent、分析器回归、migration-lint、github-setup、generate-oci-spec、acceptance 单测与双模式 bootstrap --dry-run

# 测试环境自动化安全与恢复验收
make verify-sec      # SEC01-SEC10 越权、路径逃逸、凭据扫描与重放拦截（要求 100% 拒绝）
make verify-deploy   # DEP01-DEP07 & DATA01-DATA03 蓝绿切流、双版本兼容、<=120s 回滚与 SIGKILL 收敛
make verify-dr       # OPS01-OPS02 空白实例加密备份恢复计时（RPO<=24h, RTO<=60min）与独立告警
make evidence-pack   # 归档全部原始响应、deploy-events.jsonl、timings.json 与哈希链校验报告至 evidence/
```
