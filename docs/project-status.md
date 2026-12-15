# 同舟（Shipmate）项目现状与新手友好度评估

**阶段 C 已完成 CLI 分发、双仓接入、离线依赖和控制面自举工具。** 已有平台的开发者可以从 [Node.js](../examples/node-starter/) 或 [Python](../examples/python-starter/) 示例开始，先在本地检查项目，再发起改造和发布。首次独立上线仍需准备 Linux 宿主、Docker、两个 GitHub 仓库和 GitHub 令牌，并配置 Agent 与部署器。当前没有 Web UI。

## 一、当前能力

| 模块 | 已实现 | 使用条件与验证范围 |
| --- | --- | --- |
| [CLI 分发](../.github/workflows/release-cli.yaml) | 推送 `v*` 标签后运行 `go vet` 和竞态测试，交叉编译 macOS、Linux 的 amd64 和 arm64 版本。发布任务只下载构建产物，校验后上传四个压缩包与 `SHA256SUMS`。 | 已本地验证交叉编译和归档校验。实际 Release 由标签推送触发。 |
| [双仓接入](../cmd/shipmate/init.go) | `shipmate init` 扫描 7 项契约并生成模板。`shipmate init --apply` 查询 GitHub，对有变更的应用仓和运维仓分别提出接入 PR。 | 需审查合并。运维仓首次添加 `release.yaml` 后，用 `--resolve-github` 重新生成并提交宿主策略。 |
| [同机多应用](../cmd/shipmate/templates.go) | `--slot-ports` 为蓝绿槽位指定两个端口，按应用生成 `host/deployer.env`，隔离状态目录、锁、Compose 项目和配置。可用 `--state-root` 指定状态目录。 | 管理员分配互不冲突的端口和应用标识，为每个部署器加载对应配置并安排入口路由。 |
| [依赖清单](../cmd/shipmate/preload.go)与[离线构建](../internal/builder/predownload.go) | `shipmate preload --ecosystem pip` 解析精确锁定版本的 `requirements.txt`，`--ecosystem npm` 解析 v2/v3 `package-lock.json`。构建器按白名单预下载 PyPI 和 npm 包，校验 SHA-256，通过 `PIP_FIND_LINKS` 或 `NPM_TARBALL_DIR` 注入断网构建。 | 需提供完整的依赖清单和适配离线安装的 Dockerfile。npm 默认跳过开发依赖。 |
| [镜像清单](../scripts/generate-oci-spec.py)与[宿主自举](../scripts/bootstrap.sh) | `generate-oci-spec.py` 解析目标平台的镜像清单、配置和分层摘要。`bootstrap.sh --with-controlplane --profile web-stateless` 生成 mTLS 证书、启动脚本及 Broker 和 buildexecd 的 systemd 单元，跳过 PostgreSQL 和备份任务。 | 需安装服务二进制、提供镜像清单和授权配置，再启动服务。 |
| [新手示例](../examples/) | [Python](../examples/python-starter/README.md) 与 [Node.js 22](../examples/node-starter/README.md) 都提供零第三方依赖的完整服务、多阶段 Dockerfile 和只保留首页的练习版。 | Python 已完成无状态实机发布。Node.js 已在本地验证缺口检测、HTTP 接口和信号排空。 |
| [日常操作](../cmd/shipmate/main.go)与[中文排障](../cmd/shipmate/diagnose.go) | `doctor` 检查工具与连接，`deploy` 跟踪 Agent 任务，`release` 校验候选并提交发布请求，`status` 和 `rollback` 查看及切回版本。 | `deploy` 和 `status` 对只读文件系统、探针失败、排空超时、缺离线依赖、宿主授权错误等给出中文修复建议。 |
| [Agent](../agent/adapters/runtime_host.py) 与 [Broker](../cmd/broker/main.go) | Agent 支持自托管和云托管，按语言选择技能。Broker 只允许读取仓库、隔离构建、提交提案和读取 CI，复验最终 Git Tree 并拦截受保护路径。 | Agent 提交应用改造 PR，工作流和发布策略由维护者审查。 |
| [生产部署](../cmd/deployer/main.go) | Deployer 单向拉取发布清单，复验审批链与提交绑定，记录 WAL，执行蓝绿切流和故障回滚。支持 `postgres-app` 与 `web-stateless`。 | 默认 `team` 采用独立审批。`solo` 仍需确认合并运维 PR，事件与 `shipmate status` 输出明确标注单人模式。 |

## 二、阶段 A、B 的验收记录

阶段 A、B 的 `make self-check` 已通过 Go 竞态测试、应用测试、Agent 测试、分析器夹具、迁移与仓库配置检查、验收套件单测和宿主自举预演。两条实机路径分别验证了以下流程。

- **团队模式与 PostgreSQL 应用**（`team`、`postgres-app`）在 Linux 主机和两个 GitHub 仓库上跑通了 Agent 提案、PR 检查、独立审查、镜像发布、候选生成、运维审批和部署器切流。外部访问 `/livez`、`/readyz`、`/version` 均返回 200，`/internal/smoke` 返回 403。
- **单人模式与无状态应用**（`solo`、`web-stateless`）用 buildexecd 离线构建 [Python 示例](../examples/python-starter/app.py)，通过容器加固、存活、就绪、版本及 SIGTERM 五项检查。在无 PostgreSQL 和备份脚本的环境中完成两个版本的蓝绿发布。事件和状态输出均标注单人模式，`shipmate rollback` 当次约 140 毫秒完成路由回切，`/internal/*` 仍返回 403。

## 三、新手上手评估

### 已有平台时，先做什么

1. **先看应用缺什么。** 按[快速上手](../README.md)安装 CLI。对 [Node 练习版](../examples/node-starter/raw-beginner/server.js) 或 [Python 练习版](../examples/python-starter/raw-beginner/app.py) 运行 `shipmate init`，对照完整版检查 Dockerfile、.dockerignore、非 root 用户、存活与就绪探针、版本接口和信号处理。
2. **首次接入时审查双仓 PR。** 用 `--apply` 提交工作流和策略，按生成的 `NEXT_STEPS.md` 配置仓库权限与宿主。个人练习可在初始化、宿主自举和发布时统一指定 `--mode solo`。同机部署第二个应用时，给它分配独立的槽位与状态目录。
3. **日常发版按构建结果操作。** 需要改造时，运行 `shipmate deploy` 并审查应用 PR。主分支构建成功后，用 `shipmate release --dry-run` 核对候选，再提交发布请求。部署后在宿主用 `shipmate status` 查看健康状态和回滚目标。
4. **按诊断修复失败。** 只读写入错误可将临时文件移到容器临时目录，持久数据应放到外部存储。排空测试失败时，检查收到 SIGTERM 后 `/readyz` 是否立即返回 503，进程是否在排空后以 0 退出。

### 从空主机开始，还要自己完成什么

| 卡点 | 还需要做的工作 |
| --- | --- |
| Linux 和 Docker | 准备宿主、容器环境、Caddy 与隔离构建工具，安装控制面和部署器二进制。CLI 压缩包只包含客户端。 |
| GitHub 与 Agent 授权 | 准备两个仓库、GitHub 令牌和 Agent 连接配置，设置仓库保护、工作流读取权限与审批规则，核对宿主策略。 |
| 真实项目的依赖 | 锁定直接和间接依赖，核对平台兼容性与包源白名单。Python 源码包可能还需编译工具，npm 构建若用到开发依赖要加 `--include-dev`。 |
| 多应用运维 | 每个应用仍要配置独立的服务和路由。CLI 不负责发现空闲端口或自动调度实例。 |
| 操作界面 | 暂无 Web UI。任务进度和修复建议在 CLI 查看，审查、CI 日志和发布记录在 GitHub 查看。 |

**建议新手先在已配置的宿主上完成一次无状态发布和回滚。** 独立搭建时，先用 `bootstrap.sh --dry-run` 检查计划，再逐项验证控制面连接、离线构建和双仓授权。后续验收应覆盖带第三方依赖的 Python 和 Node.js 应用从空主机到发布、回滚的完整流程。
