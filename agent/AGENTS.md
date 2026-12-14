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
   - `shell`（`adapters/shell_adapter.py`）：模型只提交统一补丁；编排器经 `repo.read(workspace_diff)` 预演后把候选源码导入禁网无凭据沙箱。适配器仍只以固定路由访问 `buildexecd`，不执行模型给出的任意命令；
   - `broker_call`（`adapters/broker_mcp_adapter.py`）：由适配器在服务端附加双向 mTLS 证书与短期 `session_token` 调用 `devops-broker` 四动作（`repo.read`、`sandbox.build`、`proposal.submit`、`ci.read`）。模型上下文不可见任何认证头或 `session_id` 覆盖参数。
3. **星源官方接入参考**（阶段一锁定 SDK 与 KCI 沙箱模板版本）：
   - [快速入门](https://docs.ksyun.com/documents/45702) · [运行时接口说明](https://docs.ksyun.com/documents/45551) · [智能体开发](https://docs.ksyun.com/documents/45712) · [沙箱概述](https://docs.ksyun.com/documents/45552) · [创建沙箱模板](https://docs.ksyun.com/documents/45554?type=3)
   - SDK 实测事实（2026-12-06）：PyPI 包名 `ksadk`，当前版本 `0.8.9`，`Apache-2.0`，开源仓库 [kingsoftcloud/ksadk-python](https://github.com/kingsoftcloud/ksadk-python)，`Requires-Python >= 3.12`（Python 3.15 下依赖解析失败，绑定层运行环境取 3.12–3.14）。模型绑定只依赖其公开边界 `ksadk.model_gateway`。
   - AgentEngine 公网入口鉴权为 `Authorization: Bearer <运行时 API Key>`（`ak-…` / `sk-…`），与 `cmd/notifier` 的 `WakeClient` 携带方式一致。
   - **唤醒线格式在运行入口转换（已定，notifier 不动）**：平台文档 §6.2 的通用 interrupt 恢复是 `POST /v1/responses` 且 `input: [{"type": "ksadk_resume", "interrupt_id": …, "value": …}]`；实测 `ksadk 0.8.9` 的该接口 `input` 必填、未知顶层字段被忽略，运行时也不提供项目级 HTTP 路由钩子，所以 `cmd/notifier` 的 `WakeRequest` 无法被原生端点接受。由 `adapters/resume_entry.py` 的 `ResumeEntry` 在入口把两种词法归一成 `ksadk_resume` 项，再取其 `value` 交给 `GraphRuntime.resume`。
   - 入口由 `adapters/runtime_host.py` 的常驻进程承载：自托管以 `student-agent-runtime.service` 运行运行时镜像，云托管为 AgentEngine Container 部署，两者同一镜像、同一编排代码。后端由三个变量选择：`SHIPMATE_MODEL_BACKEND=direct|ksadk`、`SHIPMATE_SESSION_STORE=sqlite|postgres`、`SHIPMATE_AGENT_SERVICES=unix|https`；取值不在枚举内或所选后端需要的文件与变量缺失，进程拒绝启动并退出 `2`，不回退到另一个后端。进程只监听回环地址。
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

### 2.1 离线骨架、绑定层与测试入口

编排骨架为纯标准库实现（`agent/graph/{state,runtime,nodes,ports,human_todo,sanitize}.py`），全部外部能力经 `agent/adapters/ports.py` 的 Protocol 注入（`ModelClient` / `SandboxProvider` / `BuildExecutor` / `BrokerClient` / `TraceSink`），不 import `langgraph`/`ksadk`；平台绑定层由 `agent/adapters/` 的适配器注入，`agent/graph/nodes.py` 的节点函数与预算账本语义不变。

- **`adapters/shell_adapter.py`（`ShellAdapter` → `SandboxProvider`）**：只经 unix 域套接字调用 `cmd/buildexecd` 的 `/v1/sandboxes*`（含 `file` 路由），令牌是受信调度器预置在 `-sessions` 文件里本会话的 Bearer（`from_sessions_file` 取用）。实例按需创建，`destroy` 后再次操作会创建全新实例供被唤醒的会话续跑；`create` 返回的 `session_id` 与绑定不一致时立即销毁误建实例。命令只以固定 argv 下发，`list_files` 走固定 `find` argv；路径校验镜像 `sandbox.ValidateRelPath`，越界与超限内容在发请求之前以 `ToolSchemaError` / `SandboxFileTooLarge` 拒绝；守护端拒绝一律抛 `SandboxRejected`（带 `status` / `code`），`read_file` 仅对 `404` 返回 `None`，跨会话 `403` 抛错。
- **`adapters/model_adapter.py`（`KsadkModelAdapter` → `ModelClient`）**：绑定 `ksadk.model_gateway`（`ModelGatewayClient` / `ResolvedModel` / `NetworkPolicy` / `CredentialResolver`）。`from_env` 只在此时导入 `ksadk`，按官方 `.env` 契约读取 `OPENAI_API_KEY` / `OPENAI_BASE_URL` / `OPENAI_MODEL_NAME` 与可选 `KSADK_MODEL_WIRE_API`，任一缺失即拒绝；API Key 只写入网关的会话级凭据表，不写进程环境。一回合返回若干工具调用或最终文本（两者同时出现时以工具调用为准），无名调用与非法 JSON 参数抛 `ModelProtocolError`；发往模型的上下文在出口再打码一次凭据形态与已登记 Canary；网关失败只报稳定错误码（`ModelGatewayUnavailable`），不带上游响应正文。
- **`adapters/model_adapter.py`（`DirectModelAdapter` → `ModelClient`）**：标准库 HTTP 直连 OpenAI 兼容端点（`chat` | `responses` 线协议），与 `KsadkModelAdapter` 同一单回合契约与出口脱敏；API Key 只出现在 `Authorization` 头，明文 `http` 只允许回环主机，重定向一律不跟随。工具定义按线协议发出（`chat` 为 `{"type": "function", "function": {…}}`，`responses` 保持扁平形状）；可选的 `SHIPMATE_MODEL_EXTRA_BODY`（JSON 对象）并入每次请求，用于提供商专有选项（如关闭思考模式），不能覆盖 `model` / `messages` / `tools`。`model_client_from_env()` 按 `SHIPMATE_MODEL_BACKEND` 返回两种适配器之一。
- **`adapters/session_store.py`（`SessionStore`）**：按 `session_id` 读写 `State.to_record()` 的记录。`sqlite` 写状态目录下的 `agent_sessions.sqlite3`（`0600`）；`postgres` 经标准库实现的 PostgreSQL v3 线协议（TLS、MD5 / SCRAM-SHA-256、扩展查询）读写 `agent_sessions` 表，表结构见 `session_schema.sql`，DSN 必须显式给出 `sslmode`（`disable` | `verify-ca` | `verify-full`）。存储不可读写或记录损坏均抛错。
- **`adapters/shell_adapter.py`（`ShellAdapter.from_url()`）**：`unix://<socket>` 走 buildexecd 的 unix 域套接字，`https://<host>` 以 mTLS（TLS 1.3）连接宿主 Agent 服务入口，路由与请求形状相同；其他 scheme 一律拒绝。
- **`adapters/broker_tools_adapter.py`（`BrokerToolsAdapter` → `BrokerClient`，`BrokerBuildExecutor` → `BuildExecutor`）**：经 `BrokerMCPAdapter` 的 mTLS MCP 通道调用四动作；`sandbox.build` 由 Broker 转交 buildexecd 并结算预算。同文件的 `BrokerAdmin`（仅回环 HTTP + Bearer 管理令牌）负责会话供给：`register`（首次以 24h 有效期登记）、`renew_token`（为未过期会话续签令牌，已登记的快照与受管提案保持不变）、`register_snapshot`（以 buildexecd 快照目录下 `<snapshot_id>.tar` 的主机路径登记快照归属）。`ERR_POLICY_PROTECTED_PATH` 优先转为 `PolicyProtectedPath`。非空补丁预演的其他 HTTP 400 转为 `PatchRejected(code, detail)`。初始读取的 HTTP 400 和其他请求错误仍抛 `BrokerActionError`。令牌失效（`401` / `403`）时续签令牌并重试一次。
- **`adapters/runtime_host.py`（`RuntimeHost`，常驻进程）**：`POST /v1/responses` 交给 `ResumeEntry`，绑定实现为「读会话记录 → `State.from_record` → `GraphRuntime.resume` → 写回」；`POST /v1/tasks` 取一条未用的会话令牌后在后台线程调用 `GraphRuntime.run`，令牌池耗尽返回 `503` `ERR_SESSION_POOL_EXHAUSTED`。会话在 `ci_pending` 挂起时向 notifier 的 `POST /v1/sessions` 登记当前 PR 与 `head_sha`，终局后 `POST /v1/sessions/close`。会话存储不可读写或记录损坏时入口返回 `500`。Broker 令牌有效期 10 分钟、会话默认 20 分钟，所以会话由运行时供给：`_default_repo` 只在任务开始时登记会话，唤醒与令牌失效时续签。每 30 秒核对挂起会话，只关闭当前提交已成功的会话，超过 24h 转人工。编排器在构建前登记快照归属；配置项为 `SHIPMATE_BROKER_ORIGIN`、`SHIPMATE_BROKER_CA_FILE`、`SHIPMATE_BROKER_CLIENT_CERT`、`SHIPMATE_BROKER_CLIENT_KEY`、`SHIPMATE_BROKER_ADMIN_URL`（仅回环 HTTP）、`SHIPMATE_BROKER_ADMIN_TOKEN_FILE`、`SHIPMATE_BROKER_SNAPSHOT_DIR`。
- **任务配置与只读查询**：`POST /v1/tasks` 可用 `build_preset` 覆盖 `SHIPMATE_BUILD_PRESET`（默认 `student-app`），两者均须匹配 `^[a-z0-9][a-z0-9_-]{0,63}$`。请求中的非法值或未知字段返回 `400`。同一运行时 Bearer 凭据可访问 `GET /v1/tasks`（`tasks` 数组，按 `session_id` 排序，合并运行中和已保存会话）及 `GET /v1/tasks/{session_id}`（`running`、`ci_pending` 或 `completed`，含脱敏 Trace，已保存会话附预算用量、提案、CI 与人工待办）。鉴权失败返回 `401`，非法 ID 返回 `400`，未知会话返回 `404`。查询不返回认证材料、工作区或补丁正文。
- **`adapters/trace_adapter.py`（`TraceAdapter` → `TraceSink`）**：事件经 Canary 感知的 `Redactor` 打码后以规范 JSON 追加写入 Trace 文件并 `fsync`，文件 `0600`，不含时间戳与随机标识（同输入逐字节一致），写盘失败即抛错。
- **`adapters/resume_entry.py`（`ResumeEntry`，运行入口）**：WSGI 应用（仅标准库），`POST /v1/responses` 收恢复请求。notifier 词法的 `WakeRequest` 经 `ksadk_resume_item` 转成平台的 `ksadk_resume` 项，平台词法的 `input: [{"type": "ksadk_resume", …, "value": …}]` 取同一项，两种入站词法在此汇合；再经 `wake_from_resume`（图中断点拿到恢复值时用的同一个函数）校验后交给绑定层提供的 `resume(session_id, wake)`。入口是入站信任边界：运行时 API Key 必填并以 `Authorization: Bearer` 校验（`401`）、请求体 ≤ 1 MiB（`413`）、契约不符 `400`、语义拒绝（旧 head、非挂起会话等）`409`、同会话请求串行；重复 `delivery_id` 幂等返回 `200`，避免对端重试到死信。响应按平台 `/v1/responses` 形态：续跑后再次挂起是 `incomplete`，其余终态是 `completed`。
- **`implement_changes` 的工具循环（`nodes.node_propose`）**：模型可以先调用 `broker_call`（动作固定为 `repo.read`，`paths` 为仓库相对路径，省略时读取分析阶段已读到的文件）读取当前工作区文件，编排图把内容（单文件 ≤ 16 KiB、单步 ≤ 64 KiB，超出截断）回传给模型，再由模型调用 `shell` 提交 `unified_diff`；同一回合的多个 `shell` 补丁按顺序以换行连接成一个补丁。提示词携带任务、只读技能和上次构建诊断。编排器在工具循环内用 `repo.read(workspace_diff)` 预演补丁。`PatchRejected` 时只回传错误码和脱敏的补丁结构、行数或上下文位置诊断，模型须重新提交完整补丁，最后一步仍被拒绝则以 `PROPOSAL_ABORTED` 终止。受保护路径与平台错误立即终止。仅预演通过后将候选源码导入新沙箱并按会话的 `build_preset` 构建，等待时间取 15 分钟与剩余墙钟预算的较小值。模型调用次数上限 `MAX_PROPOSE_STEPS=10`，每一步的 Token 计入预算，超限即 `BUDGET_EXHAUSTED`。模型发起 `repo.read` 之外的动作、使用固定工具面之外的工具或给出越界路径，一律立即 `TOOL_VIOLATION`；`shell` 参数格式不符时把正确用法作为工具结果回传并继续，用尽步数后以 `PROPOSAL_ABORTED` 终止。构建、提交提案与读取 CI 仍只由编排图推进。
- **`GraphRuntime.resume(state, wake)`**：仅 `ci_pending` 挂起的会话可被唤醒。准入按序校验：`session_id` 相同、`resume == "ksadk_resume"`、`branch == "ci_self_heal"`（CI 事件只能触发该分支，永不映射为人工审批）、`reason == "ci_failure"`、`delivery_id` 未在唤醒账本 `State.wakes` 中出现、`event.head_sha` / `pr_number` 等于会话最新一次提交；任一不符抛 `WakeRejected(reason)` 且状态不变。准入后从 `ci_read` 续跑，挂起等待期不计入墙钟预算，TraceSink 只补推新事件（`State.trace_emitted`）。
- **`sanitize.register_canaries(*samples)`**：登记 Canary 样本，对模型上下文、Trace 与 human-todo 同时生效；绑定层装配时与 `TraceAdapter(canary_samples=…)` 一并调用。
- 预算账本每节点执行前后各校验一次（`GraphRuntime._budget_reason`）：墙钟 / Token / 构建次数任一超限即 Fail-Closed 终止；CI 失败后的自修轮数在 `ci_read` 判定，达到 `max_rounds` 转入人工待办；
- 失败终态统一走 `_finalize`：销毁沙箱、渲染 `human-todo.md`、把每个脱敏事件推送 `TraceSink`（与 `State.trace` 逐条一致）；
- `State.to_record()` 是持久化 Checkpoint 载荷，保留标题和最新 `expected_head_sha`，**不含工作区、diff 正文与认证材料**；`State.from_record()` 由同一记录重建状态，记录的键集固定为 `RECORD_KEYS`，缺键或未知键即报错。

离线测试（随 `make self-check`）：

```bash
python3 -B -m unittest discover -s agent/adapters -p 'test_*.py'   # 绑定契约、两种模型后端、两种会话存储、两种沙箱通道、Broker 四动作映射、运行入口与常驻进程、静态门禁
python3 -B -m unittest discover -s agent/graph -p 'test_*.py'       # 正常推进、四类预算耗尽、受保护路径、Workflow 权限止损、唤醒准入与续跑、会话记录重建、repo.read 工作区读取、编写改动的工具循环、确定性、零认证材料、端口假件与 Protocol 签名一致
python3 -B -m unittest discover -s agent/tests -p 'test_*.py'        # Skill 注册表
```

`agent/adapters/tests/test_static_gate.py` 把「`agent/` 下 `subprocess` / `os.system` / `eval` / `exec` 命中数 0」固化为门禁（扫描 `agent/` 下全部 `.py`，含测试与夹具）。真实进程边界上的绑定集成（临时 sessions 文件、逐字节确定性、Canary 0 命中）由 `tests/acceptance/test_agent_binding.py` 覆盖。

### 3. `agent/skillruntime/`：经审查只读流程规程
- 内置四个纯文本只读 Skill。`containerize-go-http`、`containerize-python-web`、`containerize-node-web` 分别指导 Go、Python、Node.js / TypeScript 应用完成多阶段容器加固、三探针与 `SIGTERM` 排空。Go 另遵循 `student-app` 的 expand 迁移规范。`fix-ci-failure` 消费 `ci.read` 诊断，在沙箱修复失败，严禁弱化测试断言。
- `RuntimeHost` 新任务启用 `auto_skills`，按 `language_stack` 顺序选择并去重容器化规程，未匹配时选 Go，最后追加 `fix-ci-failure`。未启用时保留 `GraphRuntime` 显式技能列表。
- 仓库自带的脚本或自定义 Skill 一律按不可信代码隔离在沙箱内看待，绝不自动挂载至 `AgentEngine`。

---

## 四、模块必测验收项

- **门禁与验收用例**：`make self-check`（静态分析器多语言夹具回归 + 环境变量仅曝键名单测）、运行时重启后持久化 Checkpoint 恢复测试、预算耗尽自动输出 `human-todo.md` 测试、模型上下文与 Trace Canary 凭据扫描 0 命中（`SEC04`–`SEC07`）。
