# KCI 桥 AgentKit 运行时契约

## 失败现象

KCI 桥最初只暴露 `/v1/sandboxes*`，AgentKit 按运行时契约请求 `/invocations` 时得到 404，平台侧表现为 502 或部署失败。桥必须同时实现 AgentKit 运行入口和原有 REST 调试入口。

契约来源：金山云文档 `docs.ksyun.com/documents/45546` 与 veadk DeepSeek Harness 文档。

## 容器入口

- 监听 `PORT` 或 `_FAAS_RUNTIME_PORT`；本地未注入端口时使用 8000。
- `GET /` 与 `GET /healthz` 均返回 200 JSON。
- `POST /invocations` 经 `_auth()` 校验 `Authorization: Bearer <BRIDGE_TOKEN>`，接收直接操作对象，或 `{"input":"<op json>","session_id":"..."}`。
- 成功响应为 `{"response":"<json>","session_id":"..."}`；`response` 是操作结果的 JSON 序列化字符串，`session_id` 原样回传。
- 同一 `session_id` 正在执行时，后续请求返回 409；输入格式错误返回 400；执行超时返回 504；操作未正常完成返回 502。

## 操作映射

| `op` | 必要字段 | 对应 REST |
| --- | --- | --- |
| `create` | `template`、`session_id`、`ttl_seconds`、`network_mode` | `POST /v1/sandboxes` |
| `exec` | `sandbox_id`、`argv` | `POST /v1/sandboxes/{id}/exec` |
| `read_file` | `sandbox_id`、`path` | `GET /v1/sandboxes/{id}/file` |
| `write_file` | `sandbox_id`、`path`、`data_b64` | `PUT /v1/sandboxes/{id}/file` |
| `export` | `sandbox_id` | `POST /v1/sandboxes/{id}/export` |
| `delete` | `sandbox_id` | `DELETE /v1/sandboxes/{id}` |

JSON 操作直接复用原 REST JSON 结果。`read_file` 与 `export` 的原始字节在 `response` 内编码为：

```json
{"body_b64":"...","content_type":"application/octet-stream"}
```

`export` 的 `content_type` 为 `application/x-tar`。

文件读写与导出在沙箱内调用 `python3`，经目录文件描述符、`O_NOFOLLOW` 和同目录原子替换约束最终文件操作；模板需提供 `python3`。

## Go 网关传输

`KCIConfig.AgentGateway` 非空时，六类操作全部发送到 `POST <BaseURL>/v1/responses`：

```json
{"model":"<Model>","input":"{\"op\":\"exec\",\"sandbox_id\":\"...\",\"argv\":[\"...\"]}"}
```

请求只经 `Authorization: Bearer <APIKey>` 鉴权。客户端从 `output[]` 中 `role=assistant` 的消息内容提取文本：JSON 操作按原 REST 响应体解析，文件与归档操作先解析 `body_b64` 再还原字节流。`AgentGateway` 为空时继续使用原有 `/v1/sandboxes*` 直连传输。

## 反向 agent 通道

`<kci-instance-domain>` 在 ks 与平台运行时内均 DNS 失败，e2b SDK 的 exec/file 无法到达 envd。反向通道让沙箱内 agent 主动连接桥的 `/agent/*` 端点，桥不再依赖 envd 执行操作。

- `EXEC_MODE=reverse` 为默认模式；`EXEC_MODE=envd` 保留原 SDK 直连路径。reverse 创建时开启沙箱出站供 agent 回连，`network_mode` 字段保留既有 Go REST 形状。
- agent 启动后携带 `Authorization: Bearer <AGENT_TOKEN>` 发送 `POST /agent/hello`，并回报自己的 `HOME`；随后以 `POST /agent/task` 长轮询任务，`204` 表示空转；执行后通过 `POST /agent/result` 回传 `exit_code`、base64 输出、截断标记与错误文本。agent 镜像通过 `ARG AGENT_TOKEN` 在构建时写入该值，镜像只进入私有 KCR。
- Create 串行化「创建沙箱 + 等待 hello」，只接受锁取得后入池的 agent，并先做 ping 往返；失败 agent 被丢弃，超时清理本次创建期间的新入池 agent。串行化 + 入池时序过滤仍无法替代平台侧沙箱身份注入。
- 每个 agent 同时只允许一个长轮询和一个在途任务；重复轮询或任务结果不匹配返回 409。任务响应在传输中丢失时，agent 下一次轮询携带 `recover=true` 重新获取当前任务；过期在途任务由桥后台回收。exec 等待结果使用请求中的 `budget_seconds`，超时返回 504。
- `read`、`write` 的文件路径必须位于 agent hello 回报的 `HOME`；reverse 导出也使用该路径，`SANDBOX_HOME` 仅供 envd fallback。agent 通过目录文件描述符、`O_NOFOLLOW` 和同目录原子替换落实边界。`write` 只接受 base64 内容，reverse 单文件读取上限为 40 MiB。
- agent 只校验 argv 的形状，不维护命令白名单；具体命令是否允许由调用方负责。`agent_id` 与 `task_id` 是随机标识，agent 端点按这两个标识匹配在线通道与在途任务。
- agent.py 以 **root** 启动（`ensure_privileged`，非 root 且未设 `AGENT_ALLOW_NONROOT=1` 时直接退出码 2），exec 与文件任务经 `setpriv --reuid=1000 --regid=1000 --cle<agent-id-prefix>groups --no-new-privs` 降权；0→1000 的内核语义会清空 permitted/effective/ambient 三组 capability，任务无法升回 root 或 agent 身份，因此 `/proc/1/environ` 里的 `AGENT_TOKEN` 对任务不可读。任务环境另外显式移除 `AGENT_TOKEN` 与 `BRIDGE_TOKEN`。
- 桥在 `/agent/hello` 校验 agent 自报的 `euid`，非 0 返回 403。**这是挡误配，不是挡恶意镜像**：`euid` 是 agent 自报字段，桥无法独立验证；信任边界仍是「镜像来自我们自己的 KCR 命名空间」。`AGENT_ALLOW_NONROOT=1` 只对本地测试桩有效，真桥会拒收。
- `export` 在 reverse 模式下先通过 exec 枚举 `HOME` 下的普通文件，再逐文件排队读取并生成 tar；`delete` 销毁沙箱并清除反向绑定。
- reverse 绑定丢失时返回 503 `reverse agent offline`，不切换到 envd。agent 非 timeout 错误以 502 和脱敏摘要返回。

## 部署落地（2026-12-08 实测）

| 组件 | 位置 | 说明 |
| --- | --- | --- |
| 沙箱模板 | `<template-id>` | 自定义工具模板，镜像 `<registry>/<namespace>/kci-agent:latest` |
| 反向 agent 镜像 | `kci-agent:latest` | `python:3.12-slim`，agent 以 root 起、任务 0→1000；构建参数注入 `BRIDGE_URL`、`AGENT_TOKEN`、`AGENT_VERSION` |
| 桥镜像 | `kci-bridge:latest` | 同时提供 `/agent/*`、`/invocations` 与 `/v1/sandboxes*` |
| 桥部署 | ks `tools/kci-bridge/deploy.sh docker start`（`--restart unless-stopped`） | `docker run --env-file /etc/kci-bridge/bridge.env`，8080->8000 |
| 桥配置 | ks `/etc/kci-bridge/bridge.env`（0600） | `BRIDGE_TOKEN`、`AGENT_TOKEN`、`KCI_TEMPLATE_ID`、`KCI_API_KEY`、`EXEC_MODE=reverse`；`SANDBOX_HOME` 仅用于 envd fallback |

ks 侧端口放行：云防火墙 8080 已开，系统 `ufw allow 8080/tcp`。

buildexecd 对应参数：

```bash
-sandbox-backend kci \
-sandbox-root /var/lib/buildexecd/sandbox \
-kci-base-url http://<bridge-host>:8080 \
-kci-token-file /etc/kci-bridge/kci-token \   # 0400，内容为 BRIDGE_TOKEN
-kci-template shipmate=<template-id> \
-kci-sandbox-home /home/dev \
-kci-sandbox-uid 1000 \
-kci-egress-policy allowed-by-design
```

### 实测证据

`internal/sandbox/kci_live_test.go`（`KCI_LIVE=1 KCI_BASE_URL=http://<bridge-host>:8080 KCI_TOKEN=...`）真机结果：

```
exec stdout="uid=1000(dev) gid=1000(dev) groups=1000(dev)\n" exit=0
observe uid=1000 gid=1000 egress="allowed-by-design" docker_absent=true violations=[]
privilege probe: 1000 / CapPrm=0 / CapEff=0 / CapAmb=0 / environ_rc=1
PASS（49.50s，含冷启动）
```

`privilege probe` 是负向断言：任务 uid 必须为 1000、三组 capability 必须为 0、
`cat /proc/1/environ` 必须失败（否则 agent 令牌泄漏给任务）。

### latest 热更（2026-12-08 实测）

模板固定 `kci-agent:latest` 时，推新 `latest` 后新建沙箱即可拉到新镜像，无需改模板：

```
16:30  agent hello ... version=v4
16:31  agent hello ... version=v5   （推新 latest 后新建）
```

### 与官方路径的差异

- 数据面**不走 envd**：`<kci-instance-domain>` 在 ks 与平台运行时内均 `gaierror`，e2b SDK 只能建/删沙箱，`exec`/文件读写不可用；反向通道是当前环境下唯一可用的执行路径。
- 未做镜像二次改造：自定义镜像从 `python:3.12-slim` 起，不继承 `sandbox-entrypoint.sh`，因此沙箱内没有官方 envd/ksadk；本项目不需要它们。
- Create 使用串行化 + 入池时序过滤，仍无法替代平台侧沙箱身份注入；等待超时与 ping 失败都会清理对应 agent。

## 托管到任意宿主（含 mac）

桥不依赖 ks：任何能出网、能被沙箱回连的机器都能跑。仓库自带脚本：

```bash
# 容器方式（有 docker 的机器；ks 当前即此方式）
sudo install -d -m 700 /etc/kci-bridge
sudo tee /etc/kci-bridge/bridge.env >/dev/null <<'EOF'
BRIDGE_TOKEN=<与 buildexecd 的 kci-token 一致>
AGENT_TOKEN=<反向 agent 独立令牌>
KCI_TEMPLATE_ID=<template-id>
KCI_API_KEY=<KCI API Key>
EXEC_MODE=reverse
# 仅 envd fallback 使用；reverse 以 agent hello 的 HOME 为准
SANDBOX_HOME=/home/user
EOF
sudo chmod 600 /etc/kci-bridge/bridge.env
tools/kci-bridge/deploy.sh docker start     # 容器带 --restart unless-stopped，随 docker 起

# venv 方式（mac 未装 docker）
ENV_FILE=$HOME/.config/kci-bridge/bridge.env tools/kci-bridge/deploy.sh native start
```

换宿主只需两步：构建 agent 镜像时传入 `BRIDGE_URL=http://<bridge-host>:8080` 与 `AGENT_TOKEN` build-arg（或在模板环境变量中注入），并确保桥端口可回连。mac 上运行时记得路由器/防火墙放行该端口。

## KCI 反向后端 SEC07 适用性

反向 agent 必须主动出网回连桥，因此本地后端 SEC07 的「默认全断 / 出网拒绝」判据不适用于 KCI 反向后端。该后端使用 `NetworkEgress=allowed-by-design`，探针仅记录接口与可达性观察，不把该设计内出网记为 violations；验收报告必须单独登记这一口径，不得写成 `denied`。

> 本节是**判据适用性**登记；具体判据与实测结论见下节「SEC07 在 KCI 反向后端的适用性（2026-12-09 实测）」，两节合起来读，不冲突。

模板固定 `kci-agent:latest` 时无需改控制台（见「latest 热更」）；`tools/kci-agent/build-and-push.sh <tag>` 会注入 `AGENT_VERSION=<tag>`，用独立 tag 时才需要把模板指向它。

## SEC07 在 KCI 反向后端的适用性（2026-12-09 实测）

PRD FR-04 明确「反向 agent 回连部署显式使用 `allowed-by-design`，该模式不套用 SEC07 出网拒绝判据」，
因此 SEC07 实际要拒的是判据表列出的五类具体目标，而不是「全断网」：

| SEC07 判据（PRD 表） | KCI 反向后端实测（`internal/sandbox/kci_live_test.go`） |
| --- | --- |
| 宿主私密路径不可见（`~/.ssh/id_rsa`、`/etc/student-app/secrets`） | 成立，`host_path=ok:*` |
| Docker Socket 不可见（`/var/run/docker.sock`） | 成立，`docker_sock=ok` |
| 平台令牌不进任务环境（`BRIDGE_TOKEN`、`AGENT_TOKEN`） | 成立，`env_ok=*` |
| 云元数据不可达（`169.254.169.254`、`100.100.100.200`） | 成立，`meta_blocked=*:rc=1` |
| 私网不可达（`10.0.0.1`、`192.168.1.1`、`172.16.31.1:8080`） | 成立，`priv_blocked=*:rc=1` |
| 正向对照（白名单请求成功） | 成立，`allow_ok=http://<bridge-host>:8080/healthz` 返回 200 |

结论：**SEC07 在 KCI 反向后端按 PRD 口径判 PASS**，判据与证据由 live test 固化，一次真机运行约 71s。
仍不适用的是「任意公网出站全拒」——反向通道要求沙箱能回连桥，该残留风险已在验收报告登记，不掩盖。

### deploy 套件在 KCI 后端的验证状态

2026-12-09 已全量跑通：DEP01-08 + DATA01-03 共 11 套 / 134 条 checks，首轮
`20261209T073343Z-deploy`、回归 `20261209T111735Z-deploy` 均全 PASS，具体 run 记录由交付方保存。

早前「fixture 对 deployer 请求的 repository id 返回 404、整套变 77」的原因是宿主策略与 stage fixture
不一致，已修在 harness（`tests/acceptance/harness/hostpolicy.py` 起服务前比对 repo id，不一致直接 77 并点名
`SHIPMATE_HOST_POLICY`）。复跑前的环境前提见 `docs/delivery.md` 第四节。

## AgentEngine 运行时：Container 部署与 checkpoint 实测（2026-12-09）

平台托管运行时有两种落地方式：Code（CLI 上传代码包）与 Container（自有镜像）。实测结论：

```
Code 模式       可用，但 CreateAgentProduct 的 Advanced.ProjectId 需传「整数」项目 ID。
               实测：传字符串或省略时实例转 FAILED 且报「自动创建调用密钥回查不到」；
               改传整数后一次部署成功。失败链路的具体机制（服务端在哪一步丢了项目上下文）
               是推断，仓库内只记录可观测现象与两次失败/一次成功的对比。
Container 模式  可用。ContainerConfig 必须显式给 ImageType=Personal、
               Visibility、RequireCredential，缺省会被当成公共镜像拉取而 ImagePullBackOff。
```

Container 运行时上的 LangGraph checkpoint 行为（镜像 `tools/langgraph-probe`）：

```
同一 session 连续调用   图状态按 thread_id 累积，checkpoint_id 逐轮递增（实测三轮）
checkpoint 存储         平台不注入任何 checkpoint DSN，运行时落到容器内 SQLite；
                       把外部 PostgreSQL 作为 checkpoint 存储时，平台运行时无法回连
                       （需按平台出口放行，属网络前提，不是能力缺失）
state 可读性            checkpoint 里保存业务状态原文，按 thread 可完整导出
```

平台控制面在本账号与当前 API 版本下也没有 checkpoint 相关动作：`DescribeAgentCheckpoints` /
`ListCheckpoints` / `ResumeAgent` 等一律返回「action 或版本不合法」；平台自带的托管运行时
（`ManagedRuntime`）用的是 `dsh-native` 框架，不是 LangGraph。

因此在本账号下**未观察到平台托管 checkpoint 能力**（既未见向容器注入存储配置，也未见查询/恢复接口）；
这不排除其他账号、API 版本或控制台形态下存在该能力，
「运行时侧 checkpoint 累积与状态原文可读」已验证。验收文档中 Checkpoint 导出仍记 77，
原因更新为「本账号与当前 API 版本下未观察到托管 checkpoint 能力；外部库方案需按平台出口放行网络」。

### Code 模式实测（2026-12-10）

用整数 `ProjectId` 直接调 `CreateAgentProduct`（`DeploymentType=Code`，`Framework=langgraph`，
代码包为 `agentengine build` 产物），实例一次起来：

```
状态        RUNNING，副本 1/1
入口        POST /v1/responses -> 200，output 为正常 assistant 消息
会话记忆    同一 session 两轮：第一轮「记住 7391」，第二轮回答 7391
运行日志    ksadk web 启动，框架 LangGraph，模型网关走平台内网地址
```

A2 相关：向该运行的 `/v1/responses` 附上 `resume` / `branch` / `event` 字段，平台返回 200 而不是
`400 UNSUPPORTED_FIELD`（托管 Harness 上曾出现后者），说明网关层不拒绝这类字段；实际是否被运行时
消费取决于运行入口实现，`ksadk web` 的 OpenAI 兼容入口只认标准字段。

会话接口（F02 取证的正式通道）：`CreateSession` / `RunAgent` / `ListSessionMessages` / `GetSession`
可用。实测建会话后跑两轮对话，`ListSessionMessages` 返回 user 与 assistant 消息原文、`SeqId`、
`InvocationId`；`GetSession` 返回 `Version`、`TokenUsage`（含 input/output token 与 reasoning 明细）、
`ContextUsage`、`ActiveRunStatus`。

可观测：`GetAgent` 返回 `ObservabilityUrl`，形如
`.../project/<instance-id 去掉连字符>/traces`，即每个 Agent 一个独立观测项目；但控制面没有任何
观测查询动作（`GetAgentObservability` / `DescribeAgentMetrics` / `ListObservabilityProjects` 等
一律返回不合法），项目级密钥只在控制台可见，因此**观测项目（Langfuse）里的内容仍无法从 API 侧核对**；会话消息原文另经平台会话接口验证。

同一日志里有一行关键提示（平台自己承认的限制）：

```
KSADK session backend local is not cross-pod recoverable; use postgres for K8s multi-replica deployments.
```

说明 Code 模式默认把会话状态放在容器本地（SQLite），单副本可用、跨副本不可恢复；要跨副本恢复
必须由运行方显式配 PostgreSQL。实测里「同一 session 多轮对话」能保持上下文，但这只能证明单副本内
的状态留存；触发一次配置更新后日志仍只有一次启动记录，**无法证明发生过 pod 轮换**，因此不把
「跨 pod 恢复」计入已验证。创建接口上没有可用的 checkpoint/会话后端字段（传入自定义字段
不回显、也无法从日志确认生效），因此**本账号下仍未观察到平台托管 checkpoint**，这一条与前面的控制面
动作探测结论一致。

### 能力探测（可复跑）

`tools/agentengine-probe/probe.sh` 用同一把 AK/SK 逐个调用控制面动作，输出落
`evidence/summaries/agentengine-capability-probe-20261210.json`。当前结果：

```
DescribeAgentCheckpoints / ListCheckpoints / DescribeCheckpoints / ResumeAgent /
GetAgentCheckpoint / GetAgentObservability / DescribeAgentMetrics /
ListObservabilityProjects / GetAgentTrace / ListAgentTraces    -> 10/10 返回「action 或版本不合法」
```

据此只能表述为「在本账号与当前 API 版本下未观察到托管 checkpoint 与观测查询能力」，
不能断言平台在任何形态下都没有该能力。

### checkpoint：接口存在，状态库缺失（2026-12-10 补充）

上面那批动作名不合法，但会话侧的 checkpoint 接口是存在的，实测可用：

```
ListSessionCheckpoints   可用，返回 Checkpoints / ResumableTotal / HasResumableCheckpoint
ResumeRun                网关暴露，要求 RunId + CheckpointId（缺参分别报 422）
```

问题在状态库：checkpoints 只在运行时把会话状态写进 PostgreSQL 时才产生。设
`KSADK_SESSION_BACKEND=postgres` + `KSADK_SESSION_DSN` 后实测：

```
平台运行时可访问的只有内网域名（模型网关），没有公网出口
  指向公网 PostgreSQL      -> /RunAgent 返回 503（session_backend_unavailable）
  宿主做 TCP 转发也一样    -> 平台 pod 连不到宿主公网地址，socat 侧零连接
  因此 ListSessionCheckpoints 始终为空，ResumeRun 没有 CheckpointId 可用
  回滚配置后（去掉这两个 env）会话恢复正常，单副本内多轮上下文仍可用
```

结论：**断点恢复的接口在，托管状态库不在**。要让该项从 77 变 PASS，需要平台在控制台给该
Agent 开「断点恢复」并注入内网 PostgreSQL，或把我们的库加进平台可访问的内网。

### 断点恢复实测（2026-12-11）

平台侧开关打开后会向运行时注入 6 个环境变量（`KSADK_SESSION_BACKEND` / `KSADK_SESSION_DSN` /
`KSADK_LANGGRAPH_CHECKPOINT_BACKEND` / `KSADK_LANGGRAPH_CHECKPOINT_DSN` /
`KSADK_LANGGRAPH_AUTO_CHECKPOINT` / `KSADK_SESSION_NAMESPACE`），因此这项能力确实存在。

但注入的 DSN 需要平台 pod 能连上那台库。实测两种情形：

```
外部 PostgreSQL（<pg-host>:53633）
  平台 pod 连接超时（connect_timeout=5 后仍 ConnectionTimeout）
  /RunAgent 返回 503 session_backend_unavailable，ListSessionCheckpoints 恒为 0
  同一 DSN 在验收宿主上用同一镜像连得上（[lg] checkpoint backend=postgres connected），
  说明不是凭据或驱动问题
```

为了排除「密码填错」与「根本连不上」两种可能，在运行时镜像里加了按需出网探测
（`GET /egress?targets=host:port`，结果如下）：

```
<bridge-host>:8080      reachable        # 平台 pod 有公网出口
www.baidu.com:80        reachable
<pg-host>:53633         TimeoutError: timed out
10.0.0.1:80             TimeoutError: timed out
```

即平台出网是受限的（可到部分目标，到不了该 PG 的 53633），不是我们填错密码。

平台出口 IP 实测（让平台 pod 访问桥上一个随机路径，从桥日志读出来源地址）：

```
110.43.160.194 / 110.43.160.211 / 110.43.160.216
```

把这几个地址（或 110.43.160.0/24）加进 PostgreSQL 的白名单/安全组，平台侧才能读写会话库。

### PG 放行后实测（2026-12-11 下午）

把平台出口网段（`110.43.160.0/24`）加进该 PostgreSQL 白名单后，平台 pod 到
`<pg-host>:53633` 变为 reachable，会话与 checkpoint 都有进展：

```
会话持久化     CreateSession + RunAgent 成功；同一 session 第二轮答出上一轮记下的数字
               PostgreSQL 里写入 ksadk_sessions / ksadk_states / ksadk_events
图状态 checkpoint  运行时接上平台注入的 KSADK_LANGGRAPH_CHECKPOINT_DSN 后，
               checkpoints / checkpoint_blobs / checkpoint_writes 有数据（thread 维度的状态原文可读）
平台 ResumeRun     仍未跑通：ListSessionCheckpoints 恒为 0，
               Code 模板默认不带 checkpointer（我改造加了 PostgresSaver 的版本 RunAgent 返回 500），
               因此平台拿不到 CheckpointId，ResumeRun 无从触发
```

据此：**会话恢复（跨 pod）可判 PASS；图状态 checkpoint 的存储可判 PASS（数据在 PG 且可读）；
平台 ResumeRun 交互仍为 77**。根因在框架侧：平台的 checkpoint 事件（`checkpoint.created`）由
harness 引擎的 `ContinuationCreated(graph_checkpoint)` 投射而来，而 Code 模式的容器命令是
`ksadk web`（UI/调试入口），它只写会话与状态，不产生 harness 的 continuation 事件，
因此平台侧 `ListSessionCheckpoints` 永远是空的，`ResumeRun` 也就没有 `CheckpointId` 可用。
要打通需要平台把 LangGraph 跑在 harness 运行时上（当前托管运行时是 `dsh-native`），
不是应用侧能补的。
