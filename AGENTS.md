# AGENTS.md — 同舟（Shipmate）全局研发规范与 Subagent 调度契约

本仓库是 **同舟（Shipmate）** 工作区，包含控制面主仓（`shipmate-core`）及本地联调协同的两个受管仓目录（`student-app/`、`student-ops/`，线上物理映射为三个权限隔离的独立 GitHub 仓库）。主控 Agent 与所有模块 Subagent 必须严格遵守本文件。

---

## 一、工程姿态与表达校准（首要准则：反保守叠甲）

本项目的安全与可靠性边界已由代码门禁、Schema 和验收用例精确定义。工作时保持**果断、直接、高信息密度**，严禁保守型防御废话与过度工程：

1. **零免责套话（No CYA / Hedging Bloat）**：
   - 在文档、代码注释、Commit/PR 说明与对话回复中，**严禁**输出无工程信息量的免责声明或自我保护式叠甲（如“本方案不宣称物理消除一切泄露/逃逸可能”、“有限负例通过不证明不存在未知漏洞”、“人工审批只是授权而非代码无害证明”、“若可信计算基被攻陷则不在保证范围内”、“密文仅保护静态存储，内存仍接触明文”、“需要注意的是 / 视具体情况而定”）。
   - **正确写法**：直接陈述**谁持有什么权限、拦截什么输入、返回什么状态码/退出码、由哪条测试验证**。
2. **零过度防御编码（No Defensive Over-Engineering）**：
   - **信任边界单次校验**：在跨信任域入口（Broker HTTP/MCP 入口、Webhook 入口、Deployer 清单解析、沙箱快照导入）经 `internal/schema` 完成一次严格校验并转为强类型结构后，**禁止**在内部调用链上层层重复写防御性 `nil`、正则或 Schema 复查。
   - **禁止静默兜底与吞错**：配置缺失、鉴权失败、审计落盘异常、锁超时或依赖不可达时，直接返回明确错误码并终止（**Fail-Closed**）；严禁编写“猜默认值继续跑”或“回退匿名连接”的兜底分支。
3. **主动收敛决策**：契约已在模块文档明确的，直接实现并跑通测试，不反问已知细节，不罗列平庸备选方案把决策推回给维护者。

---

## 二、Subagent 并行拆解与目录写边界矩阵

全仓代码与细粒度规范已按**互不重叠的可写目录（Write Scope）**拆分为 10 个模块。使用 `invoke_subagent` 并行开发时：
- **派发规则**：每个 Subagent 仅需读取本根文件 + 其负责模块的专属 `AGENTS.md`（无需通读其余模块文档），且**严禁跨出自身 `Write Scope` 修改其他模块文件**；
- **根级共享文件管制**：根目录 `go.mod`、`go.sum`、`pyproject.toml`、`Makefile` 统一由主控 Coordinator（或阶段零底座初始化任务）集中维护，并行业务 Subagent 如需新增依赖须在返回报告中声明，不得并发直接改写根级文件。

| Subagent 模块代号 | 模块专属规范入口 | 独占可写范围（Write Scope） | 只读依赖范围 |
| --- | --- | --- | --- |
| **`foundation`** | [`internal/AGENTS.md`](./internal/AGENTS.md) | `internal/{schema,redact,audit,events}/**` | Go 标准库、锁定基础库 |
| **`broker`** | [`cmd/broker/AGENTS.md`](./cmd/broker/AGENTS.md) | `cmd/broker/**`, `internal/{auth,policy,gitops,cifilter}/**` | `internal/{schema,redact,audit,events}` |
| **`sandbox-builder`** | [`cmd/buildexecd/AGENTS.md`](./cmd/buildexecd/AGENTS.md) | `cmd/buildexecd/**`, `internal/{sandbox,builder}/**` | `internal/{schema,redact,events}` |
| **`deployer`** | [`cmd/deployer/AGENTS.md`](./cmd/deployer/AGENTS.md) | `cmd/deployer/**`, `internal/{releaseauth,statemachine,caddyctl}/**` | `internal/{schema,redact,events}`, `student-ops/templates` |
| **`notifier`** | [`cmd/notifier/AGENTS.md`](./cmd/notifier/AGENTS.md) | `cmd/notifier/**` | `internal/{schema,redact,events}` |
| **`agent-engine`** | [`agent/AGENTS.md`](./agent/AGENTS.md) | `agent/{graph,adapters,skills,analyzer}/**` | 对齐 `broker` / `sandbox-builder` / `student-app` 契约 |
| **`student-app`** | [`student-app/AGENTS.md`](./student-app/AGENTS.md) | `student-app/**`（独立 `student-app/go.mod`） | 对齐 `PRD.md` `candidate.json` 与 `scripts/migration-lint.py` |
| **`student-ops`** | [`student-ops/AGENTS.md`](./student-ops/AGENTS.md) | `student-ops/**` | 对齐 `PRD.md` `manifest.json` 与 `implementation.md` 错误码 |
| **`infra-scripts`** | [`scripts/AGENTS.md`](./scripts/AGENTS.md) | `scripts/**` | 对齐 `student-ops` 宿主目录/权限与 `student-app` 迁移规范 |
| **`acceptance`** | [`tests/acceptance/AGENTS.md`](./tests/acceptance/AGENTS.md) | `tests/acceptance/**` | 黑盒调用全仓二进制、脚本与受管仓夹具 |

全局需求与集成门禁参见：[`PRD.md`](./PRD.md)（需求与核心 JSON 契约）、[`implementation.md`](./implementation.md)（全局拓扑、错误码总表与七阶段门禁 `F01–F10`）。

---

## 三、全局技术栈与编码基线

1. **Go `1.23.x`**（`cmd/`、`internal/`、`student-app/`）：
   - 锁定依赖：`google/go-github/v66`、`santhosh-tekuri/jsonschema/v6`、`go-chi/chi/v5`、`jackc/pgx/v5`、`log/slog`；
   - 外部命令统一调用 `exec.CommandContext(ctx, bin, fixedArgs...)`，**严禁拼接 `sh -c` / `bash -c`**；
   - 状态与 WAL 文件统一使用同目录临时文件 + `fsync` + `os.Rename` + 父目录 `Sync` 原子更新。
2. **Python `3.11+`**（`agent/`、`scripts/*.py`）：
   - `agent/` 运行于金山云星源 `AgentEngine`（`KSADK` + `LangGraph`），**严禁**在受信运行时本地调用 `subprocess`、`os.system`、`eval`/`exec` 或加载目标仓脚本；
   - `agent/analyzer/` 与 `scripts/migration-lint.py` 保持纯确定性逻辑，环境变量采集**仅提取键名，绝不读取或输出真实值**。
3. **Shell、GitHub Actions 与容器**：
   - Shell 头部固定 `set -euo pipefail`；GitHub Actions 第三方 Action 固定 **40 位 commit SHA**，默认 `permissions: { contents: read }`，禁 `pull_request_target` 跑 PR 代码，`image-publish` Job 禁 `actions/checkout`；
   - 容器统一多阶段构建、基础镜像固定 `@sha256:digest`、运行态 `user: "10001:10001"`、`read_only: true`、`/tmp` 挂载 `noexec,nosuid,nodev` `tmpfs`、`cap_drop: [ALL]`、`no-new-privileges: true`、`init: true`。

---

## 四、不可逾越的八条架构硬边界

1. **零跨边界凭据注入**：模型 API Key、Broker mTLS 私钥/`session_token`、GitHub App 私钥、云账号 AK/SK 与生产数据库密码绝不进入工作区沙箱、`BuildExecutor` guest、构建上下文、镜像层、Trace 或日志。
2. **Broker 四动作与纯内存 Git Tree**：仅暴露 `repo.read`、`sandbox.build`、`proposal.submit`、`ci.read`；仅接受 `100644` 普通 UTF-8 文本补丁，全程在内存通过 GitHub Git Data API 构造并二次复验最终 Tree，**不在 Broker 本地执行 `git` 命令，不提供合并、推 Tag、触发 Workflow 或通用代理**。
3. **受保护控制路径硬拦截**：拒绝 Agent 修改 `.github/**`、`CODEOWNERS`、`policies/**`、`tests/smoke/**`、`.gitleaks*`、`.trivyignore`（建议仅写至 `docs/proposals/*.md`）；**严禁删改测试或弱化断言骗取 CI 假绿**。
4. **构建底座隔离与拨号阻断**：沙箱默认禁一切外网；`BuildExecutor` 禁挂载宿主 Docker Socket 与 `--privileged`；依赖预下载代理在 `net.Dialer.Control` 层硬阻断 loopback、私网、`169.254.0.0/16`、`100.64.0.0/10` 及 IPv6 本地地址（防 DNS 重绑定），编译期 `buildkitd` 由 `rootlesskit --net=none` 启动，无外部网卡或端口转发。
5. **数据库三权分立与 Expand-Only 迁移**：`serve` 禁自动跑 DDL，`app_rw` 仅具 DML 权限；DDL 仅由一次性 `app_migrator` 容器执行 `/app/app migrate`；`migrations/*.up.sql` 只增不改，静态阻断破坏性 SQL；回滚只切 Caddy 流量回 `N-1`（≤120s），**绝不自动执行逆向删列 SQL**。
6. **非 root 秘密挂载与内部探针封禁**：宿主机 `/etc/student-app/secrets` 目录固定 `0700 root:root`，`db_app_password` 与 `db_migrator_password` 固定 `0400 10001:10001`；Caddy 强制封禁公网 `/internal` 与 `/internal/*`（返回 `403`）。
7. **先审计/WAL 后副作用（Fail-Closed）**：Broker 先 `fsync` JCS 意图哈希链再调外部 API（不可用即返回 `503`）；Deployer 经 `flock` 串行化，每步副作用前后更新 `journal.json`，启动先 `Reconcile()`。
8. **生产控制面脱离 AgentKit 独立运行**：`student-ops` 独立审批、Deployer 拉取切流、本地自动回滚与独立人类告警不依赖星源 AgentKit 在线。

---

## 五、标准验证命令与变更纪律

- **本地闭环**：`make dev-up` → `make smoke` → `make dev-down`
- **提交前离线门禁**：`make self-check`
- **全链路环境验收**：`make verify-sec`、`make verify-deploy`、`make verify-dr`、`make evidence-pack`
- **零漂移要求**：变更任何 JSON Schema、CLI 参数、退出码（`41–44`）或错误码时，同一提交内同步更新 `internal/schema`、对应模块 `AGENTS.md`、[`PRD.md`](./PRD.md) / [`implementation.md`](./implementation.md) 及正负测试用例。
