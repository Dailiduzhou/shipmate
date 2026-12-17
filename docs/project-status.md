# 同舟（Shipmate）项目现状与新手友好度评估

> 基线版本：`main` 分支 `c64b068`（阶段 A 全链路实机跑通、阶段 B 新手工作流改造、阶段 C 离线多语言依赖与一键工具链已全部合入并完成实机验收）。

---

## 一、一句话结论

- **工程交付度**：同舟已完成“Agent 改码提 PR → 隔离断网构建与契约探测 → PR CI → 独立审批发版 → 主机单向拉取蓝绿切流与秒级回滚”全链路实机闭环，同时覆盖 `postgres-app` 与无数据库 `web-stateless`、`team` 严格双人审批与显式 `solo` 单人模式，支持 Go、Python（含第三方 PyPI wheel 离线预下载）和 Node.js 22。
- **新手友好度**：
  - **已有平台时的日常使用（开发 / 发版 / 排障 / 回滚）**：**已经友好**。提供统一引导式 CLI [`shipmate`](../cmd/shipmate/main.go)（7 个子命令）、[Python](../examples/python-starter/README.md) 与 [Node.js 22](../examples/node-starter/README.md) 对照示例（均含练习版与完整版）、无状态免数据库配置、显式 `solo` 单人模式和 7 类中文排障建议。
  - **从空主机从零搭建整套控制面**：**门槛显著降低但仍需基础运维能力**。阶段 C 新增了 [`scripts/generate-oci-spec.py`](../scripts/generate-oci-spec.py)、`scripts/bootstrap.sh --profile web-stateless --mode solo --with-controlplane`、`shipmate init --apply` / `--slot-ports` 与 `shipmate preload`，但独立上线仍需自行准备 Linux 主机、Docker、两个 GitHub 仓库、GitHub 令牌与模型 API Key；当前没有 Web UI。

---

## 二、当前能力矩阵（截至 `c64b068`）

| 模块 | 代码入口 | 已实现能力 | 当前使用条件与边界 |
| --- | --- | --- | --- |
| **引导式 CLI** | [`cmd/shipmate/`](../cmd/shipmate/main.go) | 8 个子命令：`doctor`（工具与连通性诊断）、`init`（7 项契约扫描、脚手架生成、`--apply` 自动提双仓接入 PR、`--slot-ports` 同机多应用隔离）、`preload`（`pip` / `npm` 锁定依赖解析并写入 `0600` SHA-256 预下载清单）、`host install`（root 安装或升级控制面二进制并写入运行时镜像引用，已在真实宿主完成一次安装）、`deploy`（自动解析仓库/基线并流式跟踪 Agent 与 CI）、`release`（校验 `candidate.json` 并生成/提交 `requests/prod.json`）、`status`（中文看板）、`rollback`（二次确认回滚）。 | `deploy` 与 `status` 异常时自动输出 7 类中文排障建议，不改变 `status --json` 结构。 |
| **CLI 预编译分发** | [`.github/workflows/release-cli.yaml`](../.github/workflows/release-cli.yaml) | 推送 `v*` 标签触发 `go vet` + `-race` 测试，交叉编译 macOS / Linux 的 `amd64` / `arm64` 静态二进制与 `SHA256SUMS`，同时构建 Linux `amd64` / `arm64` 的控制面安装包（`broker`、`buildexecd`、`student-deployer`、`student-notifier` 与 `manifest.json`），并把 Agent 运行时镜像以 `linux/amd64` 与 `linux/arm64` 多平台索引推送到 GHCR、把索引摘要写入 `runtime-image.txt`；独立发布 Job 禁 `actions/checkout`，校验 `sha256sum -c` 后创建 Release。 | 已本地验证四平台交叉编译、归档与 `actionlint`；首个线上 Release 待推送 `v*` 标签触发。 |
| **隔离构建与离线依赖** | [`cmd/buildexecd/`](../cmd/buildexecd/main.go)、[`internal/builder/`](../internal/builder/predownload.go) | `rootlesskit --net=none` 断网构建；预下载代理支持流式大层下载、SHA-256 持久化缓存与私网/元数据拨号阻断；支持 `-preset-mode postgres\|stateless` 及通用命名 OCI 镜像绑定（`GOLANG_IMAGE` / `PYTHON_IMAGE` / `NODE_IMAGE`）；支持 Go（`GOPROXY_URL`）、PyPI（`PIP_FIND_LINKS`）、npm（`NPM_TARBALL_DIR`，作用域包自动扁平化防冲突）三类离线依赖物化，同名异摘要 Fail-Closed。 | 离线依赖须使用精确版本锁与适配 `RUN --mount=type=bind,target=/workspace,ro` 的 Dockerfile；npm 默认跳过开发依赖（可加 `--include-dev`）。 |
| **受限 Broker** | [`cmd/broker/`](../cmd/broker/main.go)、[`internal/gitops/`](../internal/gitops/workspace.go) | 仅暴露 4 动作（`repo.read`、`sandbox.build`、`proposal.submit`、`ci.read`）；内存 Git Data API 构树与二次复验；支持 `BROKER_REPO_FULL_NAME` 管理任意仓库名；工作区白名单覆盖 Go / Python / Node / TS 与静态资源，硬拦截 `.github/**`、`CODEOWNERS`、`policies/**`、`.env*`、`secrets/`。 | 单实例管理单一目标应用仓；受保护控制路径变更必须由人工审查合入。 |
| **Agent 运行时** | [`agent/`](../agent/adapters/runtime_host.py)、[`agent/skillruntime/builtin.py`](../agent/skillruntime/builtin.py) | 自托管与云托管双后端；内置 4 个只读容器化/自修技能（Go / Python / Node / CI 自修，含离线 `PIP_FIND_LINKS` / `NPM_TARBALL_DIR` 约定）；支持 `auto_skills` 与动态 `build_preset`；Broker 400 补丁拒绝返回结构诊断并在步内重试；提供鉴权只读端点 `GET /v1/tasks` 与 `GET /v1/tasks/<session_id>`。 | 需预先配置模型 API Key、Broker mTLS 客户端证书与 `buildexecd` 会话令牌池。 |
| **生产 Deployer** | [`cmd/deployer/`](../cmd/deployer/main.go)、[`internal/releaseauth/`](../internal/releaseauth/verifier.go)、[`internal/statemachine/`](../internal/statemachine/machine.go) | 单向拉取 ops 仓不可变 `manifest.json`，复验审批链与 `ops_commit` 绑定；支持 `approval_mode`（默认 `team` / 可选 `solo`）与 `app_profile`（默认 `postgres-app` / 可选 `web-stateless`）；WAL 崩溃收敛、90s 观察窗口、Caddy `/internal/* -> 403` 封禁与蓝绿秒级回滚。 | `team` 模式强制独立审批零降级；`solo` 模式仍校验 ops 工作流与 `requests/prod.json@ops_commit` 并在事件流与 `shipmate status` 显式标注 `[单人模式]`。 |
| **自举与运维工具** | [`scripts/bootstrap.sh`](../scripts/bootstrap.sh)、[`scripts/generate-oci-spec.py`](../scripts/generate-oci-spec.py)、[`scripts/github-setup.py`](../scripts/github-setup.py) | `generate-oci-spec.py` 自动解析多架构/单架构 Registry v2 清单并兼容 Ubuntu 22.04 Python 3.10+；`bootstrap.sh` 新增 `--profile web-stateless`、`--mode solo` 与 `--with-controlplane`（生成 mTLS PKI、启动脚本与 Broker/`buildexecd` systemd 单元，无状态模式跳过 PostgreSQL 与备份）；`github-setup.py` 支持 `--mode solo\|team`。 | 控制面单元安装后需放妥二进制、GitHub 令牌与基准 SHA 再启动服务。 |
| **新手示例应用** | [`examples/python-starter/`](../examples/python-starter/README.md)、[`examples/node-starter/`](../examples/node-starter/README.md) | 均提供零第三方依赖的完整服务、多阶段加固 Dockerfile（`USER 10001:10001`、真实 `@sha256:` 摘要、`/livez` `/readyz` `/version`、`SIGTERM` 排空）以及只保留首页的 `raw-beginner/` 练习版。 | 两者均已在真实 Linux 宿主通过离线 `rootlesskit --net=none` 构建与全部 5 项契约检查。 |

---

## 三、已完成的验收记录（阶段 A / B / C）

### 3.1 全仓离线门禁（`make self-check`）

全部 **14/14** 门禁通过（`go vet ./...`、`git diff --check`、`go.mod`/`go.sum` 零变更、`actionlint` 均通过）：

- Go 全包 `-race`（含 `internal/builder` 57 项、`cmd/shipmate` 16 顶层 + 13 子测试、全套 Control Plane 与 `tests/acceptance` Go 测试）
- `student-app` 单测
- Python `agent/{analyzer,adapters,graph,tests}` 共 218 项 + 静态分析器 14/14 多语言夹具
- `scripts/migration-lint.py --self-test`、`scripts/github-setup.py --self-test`（33/33）、`scripts/generate-oci-spec.py --self-test`（6/6，已实测兼容 Python 3.10 与 3.12+）
- `tests/acceptance` Python 单元套件（84/84）
- `bash -n` 语法检查 + `bootstrap.sh --dry-run`（默认 `postgres-app` + `team`）+ `bootstrap.sh --dry-run --profile web-stateless --mode solo --with-controlplane`

### 3.2 真实 Linux 宿主实机验证

1. **阶段 A — `team` + `postgres-app` 端到端交付闭环**：
   - 在真实云主机 + 双 GitHub 仓库完整跑通 Agent 任务 → 模型改码 → 离线 `buildexecd` 构建与 PG16 契约探测 → Broker 提 PR → PR CI → 独立审查合并 → 无 checkout 推 GHCR 签发 `candidate.json` → ops 仓双人审批与 `production` Environment → 主机 Deployer 蓝绿切流。
   - 外部入口实测 `/livez`、`/readyz`、`/version` 返回 `200`，`/internal/smoke` 返回 `403`，业务读写接口正常，容器运行态加固全部达标。
2. **阶段 B — `solo` + `web-stateless` 蓝绿发布与秒级回滚**：
   - 离线 `buildexecd -preset-mode stateless -preset web-generic` 构建 [Python Starter](../examples/python-starter/app.py) 通过 `hardening` / `livez` / `readyz` / `version` / `sigterm` 全部 5 项检查，零 PostgreSQL 依赖。
   - 隔离 Deployer 在无数据库、无 `backup-db.sh` 条件下完成 v1→v2 蓝绿切换，容器加固实测 `10001:10001` + 只读根文件系统 + `cap_drop=ALL` + `no-new-privileges` + `init`；事件流与 `shipmate status` 显式标注单人模式；`shipmate rollback` 约 140ms 完成路由回切，`/internal/*` 保持 `403`。
3. **阶段 C — 真实第三方 PyPI 依赖与 Node 22 离线构建 + 宿主控制面升级**：
   - `scripts/generate-oci-spec.py` 实测从镜像源解析生成 `python`（4 层）与 `node`（4 层）OCI 清单，并在 Ubuntu 22.04 Python 3.10 实机通过 `--self-test`（6/6）。
   - `shipmate preload --ecosystem pip` 对接真实 PyPI 解析第三方包（`bottle==0.13.2`）生成 `0600` SHA-256 清单；隔离 `buildexecd` 在 `rootlesskit --net=none` 断网环境通过 `PIP_FIND_LINKS` 安装并运行导入该第三方包的 Python 应用，5/5 契约检查全部通过。
   - [Node Starter](../examples/node-starter/server.js) 通过 `NODE_IMAGE=node` 在 Node 22 Alpine 断网构建并全部通过 5/5 契约检查。
   - 宿主控制面已原地升级至 `c64b068`，`shipmate doctor` 与 `shipmate status` 实测连通真实 Runtime 与 Deployer，线上 `student-app` 全程未中断。

---

## 四、新手上手评估与残留门槛

### 4.1 已有平台时的典型上手路径

1. **检查与对照缺口**：按[快速上手](../README.md)获取 `shipmate`，先运行 `shipmate doctor`，再对 [Python 练习版](../examples/python-starter/raw-beginner/app.py) 或 [Node 练习版](../examples/node-starter/raw-beginner/server.js) 执行 `shipmate init`，直接查看缺失的 7 项生产契约。
2. **双仓自动接入**：运行 `shipmate init --apply --profile web-stateless --mode solo`（或团队默认的 `--mode team`），审查合并双仓接入 PR，按生成的 `NEXT_STEPS.md` 补全工作流 ID 与仓库保护规则；同机多应用增加 `--app-id` 与 `--slot-ports`。
3. **依赖预下载与日常发版**：有第三方依赖时用 `shipmate preload --ecosystem pip|npm` 生成 `0600` 清单交给 `buildexecd`；日常通过 `shipmate deploy` 跟踪改造 PR 与 CI，用 `shipmate release` 发版，`shipmate status` / `rollback` 查看健康与回滚，失败时按 CLI 输出的中文排障建议处理。

### 4.2 剩余门槛与未验证项

| 项目 | 当前状况 |
| --- | --- |
| **基础设施前提** | 从零独立上线仍需 Linux 主机、Docker、Caddy、两个 GitHub 仓库、GitHub 令牌与模型 API Key；命令行客户端与控制面安装包由同一个发布工作流产出。 |
| **复杂项目依赖** | Python 源码包（sdist）在断网阶段若需本地编译，镜像还须包含编译工具链；npm 构建若依赖 devDependencies 需显式加 `--include-dev`。 |
| **待补实机验证** | 尚未在全新空白 Ubuntu 主机上完整实跑一次 `bootstrap.sh --profile web-stateless --mode solo --with-controlplane`（当前通过 `--dry-run` 预演）；尚未实测带第三方 npm 依赖的 `package-lock.json` 断网构建；尚未推送首个 `v*` 标签验证线上 Release 归档（控制面安装包与运行时镜像的发布也依赖这次触发）。 |
| **同机多应用运维** | `shipmate init --slot-ports` 已生成隔离 `host/deployer.env`，但多应用的 systemd 单元注册与 Caddy 多域名入口仍由管理员手工维护。 |
| **交互界面** | 暂无 Web UI；任务进度与中文排障在 CLI 查看，代码审查、CI 与发布历史在 GitHub 查看。 |
