# 执行方案：自托管与星源云托管双后端

> 日期：2026-12-11。两条路都保留：自托管与星源云托管使用同一份编排代码和同一个运行时产物，靠配置切换后端。
> 云托管路径受当前账号权限限制，不列入交付承诺，启用时间取决于与金山云的确认结果（见第六节）。

## 一、现状

| 可更换点 | 现状 |
| --- | --- |
| 沙箱后端 | 已可切换：`buildexecd -sandbox-backend local\|kci`。本地后端 22 套 / 246 条通过，KCI 后端 11 套 / 134 条通过 |
| 唤醒地址 | 已配置化：`notifier.json` 的 `agent_engine.endpoint` + `resume_path` |
| 运行入口 | `agent/adapters/resume_entry.py` 是 WSGI 应用，同时接受 notifier 词法与平台 `ksadk_resume` 词法；没有承载进程，只在验收 harness 的替身上跑过 |
| 模型接入 | 只有 `KsadkModelAdapter`（绑定 `ksadk==0.8.9` 模型网关） |
| 会话状态 | `State.to_record()` 只能导出，缺 `session_id` 等字段，无法重建 `State`；`agent/` 内没有持久化 |
| 沙箱通道 | `ShellAdapter` 只连 buildexecd 的 unix socket，buildexecd 没有 TCP 监听 |
| 会话令牌 | buildexecd 启动时一次性读取 `-sessions` 文件，仓库里没有签发会话的命令 |
| 真实模型闭环 | 未实测。DEP08 的唤醒闭环跑在替身运行入口与脚本化替身上，不覆盖真实模型传输与 GitHub 侧 Broker |
| 云托管 | Code 与 Container 两种部署可用；会话与图状态写入外部 PostgreSQL 可用（平台出口网段加白后）；平台 `ResumeRun` 不可用 |

## 二、目标形态

一份编排代码，一个运行时镜像，两种部署位置。

```text
自托管（默认）                                   星源云托管
Linux 主机                                       AgentEngine（Container 部署）
  student-agent-runtime.service                    同一运行时镜像
    ModelClient    direct | ksadk                    ksadk（平台模型网关）
    SessionStore   SQLite 状态文件                   平台可访问的 PostgreSQL
    shell          buildexecd unix socket            宿主 Agent 服务入口（mTLS）
  buildexecd -sandbox-backend local | kci         buildexecd -sandbox-backend kci
notifier.json  agent_engine.endpoint = 回环地址    = https://<agent-endpoint>
```

| 可更换点 | 选择方式 | 自托管 | 星源云托管 |
| --- | --- | --- | --- |
| 运行位置 | 部署方式 | `systemd` 单元以容器运行镜像 | AgentEngine Container 部署 |
| 模型接入 | `SHIPMATE_MODEL_BACKEND=direct\|ksadk` | `direct` | `ksadk` |
| 会话状态 | `SHIPMATE_SESSION_STORE=sqlite\|postgres` | `sqlite`（状态目录下的单文件，无额外依赖） | `postgres`（平台注入的 `KSADK_LANGGRAPH_CHECKPOINT_DSN`） |
| 沙箱后端 | `buildexecd -sandbox-backend` | `local`（可选 `kci`） | `kci` |
| 沙箱与会话登记通道 | `SHIPMATE_AGENT_SERVICES=unix\|https` | unix socket | `https://<agent-services-host>` |
| 唤醒地址 | `notifier.json` 的 `agent_engine.endpoint` | `http://127.0.0.1:<port>` | 平台入口 |

选择规则：每个可更换点由一个显式配置决定，取值不在枚举内、或所需文件与变量缺失时，运行时拒绝启动并退出 `2`，不回退到另一个后端。

云托管只支持 KCI 沙箱后端：本地沙箱后端依赖宿主 namespace 与 veth，运行时离开宿主后无法使用。

## 三、组件改动

| 组件 | 改动 | 模块 |
| --- | --- | --- |
| `agent/adapters/model_adapter.py` | 新增 `DirectModelAdapter`：标准库 HTTP 直连 OpenAI 兼容端点，复用 `model_endpoint`、`_turn` 与 `Redactor`。新增 `model_client_from_env()`，按 `SHIPMATE_MODEL_BACKEND` 返回两种适配器之一 | `agent-engine` |
| `agent/graph/state.py` | `to_record()` 补 `session_id`、`repo`、`base_sha`、`expected_head_sha`、`snapshot_id`、`trace_emitted`；新增 `from_record()`，缺键或未知键即报错 | `agent-engine` |
| `agent/adapters/session_store.py`（新） | `SessionStore` 端口与两种实现，均按 `session_id` 读写会话记录。`sqlite` 用标准库 `sqlite3` 写状态目录下的单文件；`postgres` 用平台注入的 DSN 读写 `agent_sessions` 表，表结构由 `session_schema.sql` 提供、库属主一次性执行。存储不可读写或记录解码失败均抛错，入口返回 `500` | `agent-engine` |
| `agent/adapters/shell_adapter.py` | 新增 `from_url()`：`unix://` 走现有连接，`https://` 走 mTLS 连接宿主 Agent 服务入口 | `agent-engine` |
| `agent/adapters/runtime_host.py`（新） | 常驻进程，承载 `ResumeEntry` 并装配全部端口。`resume` 绑定：读取会话记录 → `from_record` → `GraphRuntime.resume` → 写回。新增任务入口 `POST /v1/tasks`：取一条未用的会话令牌，向 notifier 登记，调用 `GraphRuntime.run` | `agent-engine` |
| `tools/agent-runtime/`（新） | 运行时镜像：非 root、只读根文件系统、固定 digest 基础镜像 | `infra-scripts` |
| `scripts/bootstrap.sh` | 预置 20 条会话令牌到 buildexecd `-sessions` 文件；安装并启动 `student-agent-runtime.service`，为其挂载可写的状态目录；模型密钥以 `0400` 文件提供。不新增数据库与角色 | `infra-scripts` |
| `student-ops/templates` | 增加 Agent 服务入口的 Caddy 站点模板与运行时 unit 模板 | `deployer` |
| buildexecd、notifier、Broker、deployer | 代码不变。notifier 的唤醒目标只改配置 | — |

会话令牌沿用现有契约（`-sessions` 文件由调度方预置），buildexecd 不改。令牌池耗尽时 `POST /v1/tasks` 返回 `503` `ERR_SESSION_POOL_EXHAUSTED`。

## 四、实施顺序

| 阶段 | 内容 | 通过判据 |
| --- | --- | --- |
| 1. 直连模型适配器 | `DirectModelAdapter` 与后端选择器 | `test_model_adapter.py` 的契约用例对两种适配器都通过；真实模型一回合返回恰好一个工具调用或最终文本；模型上下文凭据扫描 0 命中 |
| 2. 常驻入口与会话状态 | `from_record`、`SessionStore`（两种实现）、`runtime_host` | 两种实现各跑一遍：进程重启后同一会话可续跑并保有之前的上下文；重复 `delivery_id` 返回 `200` 且状态不变；会话存储不可读写时入口返回 `500` |
| 3. 真实模型完整闭环 | 自托管 + 本地沙箱后端 | 真实模型完成读源码、改代码、隔离构建、提交 PR；CI 失败后被 notifier 唤醒，自修在 3 轮内结束；Trace、日志、沙箱、镜像层凭据扫描 0 命中 |
| 4. 沙箱后端切换实测 | 同一组闭环流程改用 KCI 后端 | 只改 buildexecd 启动参数即可完成同一闭环；SEC07 按 KCI 五类目标口径登记，不记为出网拒绝通过 |
| 5. 自举接入与文档同步 | bootstrap、unit、Caddy 模板；同步 PRD、`implementation.md`、`agent/AGENTS.md`、`docs/delivery.md` | 全新主机 `bootstrap.sh` 后运行时在运行，幂等复跑 `changes=0`；`make self-check` 通过 |
| 6. 云托管启用 | 宿主 Agent 服务入口、运行容器密钥注入、Container 部署；前提是第六节的事项已确认 | 自托管同一组闭环流程在云托管上跑通；F09 在阻断 AgentEngine 连接期间，人工审批发布、回滚与告警照常 |

阶段 1–5 只依赖一台 Linux 主机、GitHub 仓库与模型 API。阶段 6 不在前五个阶段的依赖链上。

## 五、验收口径

- 沙箱出网判据按后端登记：本地后端适用「默认全断」；KCI 反向后端适用 PRD FR-04 的 `allowed-by-design` 口径，只判五类具体目标。
- F03、SEC07 在两种沙箱后端上分别取证，证据不互相替代。
- F09 的阻断对象是「Agent 运行时所在位置」：自托管阻断本机运行时进程，云托管阻断 AgentEngine 连接。
- Checkpoint 导出：自托管从 SQLite 状态文件导出并重建会话；云托管沿用现有记录（图状态已写入 PostgreSQL，平台 `ResumeRun` 记 `77`）。

## 六、云托管路径的启用条件

云托管路径的代码接入点（模型后端选择、`https` 通道、`postgres` 会话存储）随阶段 1–2 交付，与自托管实现共用同一组端口契约测试；它们在平台上的实测放在阶段 6。以下事项在当前账号权限下无法由交付方独立完成，逐项与金山云确认后再启动阶段 6：

| 事项 | 当前状态 | 需要金山云确认 |
| --- | --- | --- |
| 断点恢复开关与状态库 | 开关需平台侧打开；注入的 DSN 要指向平台 pod 可达的库 | 交付方账号能否自行开关；平台是否提供内网 PostgreSQL |
| 平台 `ResumeRun` | `ListSessionCheckpoints` 恒为 0：Code 模式的 `ksadk web` 不产生 harness 的 continuation 事件 | LangGraph 能否运行在 harness 运行时上 |
| 观测查询 | 10 个观测与 checkpoint 控制面动作返回「不合法」 | 子账号开放查询动作，或提供项目级观测密钥 |
| 平台出口 | 仅部分目标可达，按网段加白后可达 | 出网白名单规则与放行申请方式 |
| 运行容器的密钥注入 | 未验证 | Broker mTLS 客户端证书、Agent 服务入口客户端证书、会话令牌池如何进入容器 |
| KCI 沙箱身份 | 现用串行化 + 入池时序过滤 | 创建时由平台注入沙箱身份 |
| 会话并发上限 | 40 并发全部 200，未测到拒绝点 | 平台配额数字 |

云托管部署需要管理员在控制台完成，Agent 不接触云账号。相关实测记录见 [`kci-runtime-contract.md`](kci-runtime-contract.md)。

## 七、不变的部分

- 模型密钥与 Broker 会话令牌只存在于编排运行时，不进入沙箱、构建区、镜像、Trace 与日志。
- Agent 只能调用沙箱与 Broker 四动作，不能合并代码，不能批准发布。
- Agent 运行时所在平台中断时，人工合并、发布审批、自动回滚、告警照常工作。
- 编排图 `agent/graph` 不依赖任何平台；两种后端共用同一组端口假件测试。
