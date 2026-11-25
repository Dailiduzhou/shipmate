# agent/ — 星源 AgentEngine 拓扑 B 编排与确定性静态分析器规范

本模块承载 Python `3.11+` 智能体编排工程（运行于金山云星源 `AgentEngine`：`KSADK` + `LangGraph`）及纯确定性仓库静态分析器。

---

## 一、目录归属边界（Subagent Scope）

- **可写范围（Write Scope）**：`agent/graph/**`、`agent/adapters/**`、`agent/skills/**`、`agent/analyzer/**`
- **外部契约对齐**：MCP 四动作协议对齐 [`cmd/broker/AGENTS.md`](../cmd/broker/AGENTS.md)；沙箱能力对齐 [`cmd/buildexecd/AGENTS.md`](../cmd/buildexecd/AGENTS.md)；目标应用改造契约对齐 [`student-app/AGENTS.md`](../student-app/AGENTS.md)
- **禁止修改**：`cmd/**`、`internal/**`、`student-app/**`、`student-ops/**`、`scripts/**`

---

## 二、拓扑 B 运行时铁律

1. **编排进程零不可信执行**：`agent/graph/` 与 `agent/adapters/` 运行在持有模型 API Key 与 Broker mTLS/`session_token` 的受信进程内。**严禁在本模块任何运行时代码中调用 `subprocess`、`os.system`、`pty`、`eval`、`exec`、`importlib` 动态加载目标仓代码，或启用 `local_process` Skill 执行仓库脚本**。
2. **固定双工具面**：大模型仅暴露两个固定工具：
   - `shell`（`adapters/shell_adapter.py`）：仅通过 `SandboxProvider` 远程在禁网无凭据 KCI 工作区沙箱执行命令与读写相对路径文件；
   - `broker_call`（`adapters/broker_mcp_adapter.py`）：由适配器在服务端附加双向 mTLS 证书与短期 `session_token` 调用 `devops-broker` 四动作（`repo.read`、`sandbox.build`、`proposal.submit`、`ci.read`）。模型上下文不可见任何认证头或 `session_id` 覆盖参数。
3. **星源官方接入参考**（阶段一锁定 SDK 与 KCI 沙箱模板版本）：
   - [快速入门](https://docs.ksyun.com/documents/45702) · [运行时接口说明](https://docs.ksyun.com/documents/45551) · [智能体开发](https://docs.ksyun.com/documents/45712) · [沙箱概述](https://docs.ksyun.com/documents/45552) · [创建沙箱模板](https://docs.ksyun.com/documents/45554?type=3)
   - KCI 模板固化前必须清空临时工作区、令牌与日志残留。

---

## 三、子模块实现规范

### 1. `agent/analyzer/`：纯确定性仓库静态分析器
- **零模型调用**：纯规则/AST/正则静态扫描输入目录，输出严格符合 Schema 的 `analysis.json`：
  - `language_stack` 与 `framework`：支持识别 Go、Node.js（Next/Nuxt/Vite/Nest/Express/Koa）、Python（FastAPI/Flask/Django）、Java（Maven/Gradle）、Rust、.NET；
  - `build_command`、`start_command`、`detected_port`；
  - `existing_containers`：识别已有 `Dockerfile` / Compose 文件（**已有 `Dockerfile` 时标记为保留并做合规加固审查，不因存在语言包管理文件而覆盖重写**）；
  - `required_env_keys`：从 `.env.example`、配置加载代码与启动入口提取环境变量**键名数组（严禁读取、存储或输出任何真实环境变量值）**；
  - `contract_gaps`：精确列出缺失项（如 `missing_livez`、`missing_readyz`、`missing_version_endpoint`、`missing_sigterm_handler`、`dockerfile_runs_as_root`、`missing_dockerignore`、`auto_ddl_in_serve`）。
- **离线回归夹具**：内置不少于 11 组多语言代表性迷你夹具，供 `make self-check` 毫秒级回归校验。

### 2. `agent/graph/`：LangGraph 状态图与有界预算控制
- **节点流转**：`fetch_and_analyze` → `implement_changes` → `verify_in_build_executor` → `submit_proposal`（成功后 `interrupt` 挂起并持久化 Checkpoint）→ `ci_self_heal`（由 `cmd/notifier` 验签匹配最新 `head_sha` 后经同 `session_id` / `ksadk_resume` 唤醒）→ `finalize_or_escalate`。
- **硬性预算账本**（存于持久化 State，不可由模型修改）：
  - 最大 CI 自修轮数：`3` 轮
  - 最大 `sandbox.build` 构建次数：`6` 次
  - 最大累计墙钟耗时：`20` 分钟
  - 模型单任务 Token 上限：按配置硬截断
- **止损升级**：达到任一预算上限，或遇到 GitHub Workflow 权限报错、平台不可达、需修改受保护控制路径时，立即停止循环、吊销会话、销毁沙箱并输出结构化人工待办 `human-todo.md`（对受保护文件的修改建议仅写为 `docs/proposals/*.md` 补丁）。

### 3. `agent/skills/`：经审查只读流程规程
- 首版固化两个纯文本只读 Skill：`containerize-go-http`（对齐 `student-app` 多阶段加固、三探针、`SIGTERM`、`expand` 迁移规范）与 `fix-ci-failure`（消费 `ci.read` 诊断并在沙箱修复编译/Lint/单测/迁移兼容报错，严禁弱化测试断言）。
- 仓库自带的脚本或自定义 Skill 一律按不可信代码隔离在沙箱内看待，绝不自动挂载至 `AgentEngine`。

---

## 四、模块必测验收项

- **门禁与验收用例**：`make self-check`（静态分析器多语言夹具回归 + 环境变量仅曝键名单测）、运行时重启后持久化 Checkpoint 恢复测试、预算耗尽自动输出 `human-todo.md` 测试、模型上下文与 Trace Canary 凭据扫描 0 命中（`SEC04`–`SEC07`）。
