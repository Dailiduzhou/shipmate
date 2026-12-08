# KCI 桥 AgentKit 运行时契约

## 失败现象

KCI 桥最初只暴露 `/v1/sandboxes*`，AgentKit 按运行时契约请求 `/invocations` 时得到 404，平台侧表现为 502 或部署失败。桥必须同时实现 AgentKit 运行入口和原有 REST 调试入口。

契约来源：金山云文档 `docs.ksyun.com/documents/45546` 与 veadk DeepSeek Harness 文档。

## 容器入口

- 监听 `PORT` 或 `_FAAS_RUNTIME_PORT`；本地未注入端口时使用 8000。
- `GET /` 与 `GET /healthz` 均返回 200 JSON。
- `POST /invocations` 接收直接操作对象，或 `{"input":"<op json>","session_id":"..."}`。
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

`cn-beijing-6.instance.sandbox.ksyun.com` 在 ks 与平台运行时内均 DNS 失败，e2b SDK 的 exec/file 无法到达 envd。反向通道让沙箱内 agent 主动连接桥的 `/agent/*` 端点，桥不再依赖 envd 执行操作。

- `EXEC_MODE=reverse` 为默认模式；`EXEC_MODE=envd` 保留原 SDK 直连路径。reverse 创建时开启沙箱出站供 agent 回连，`network_mode` 字段保留既有 Go REST 形状。
- agent 启动后发送 `POST /agent/hello`，随后以 `POST /agent/task` 长轮询任务，`204` 表示空转；执行后通过 `POST /agent/result` 回传 `exit_code`、base64 输出、截断标记与错误文本。
- Create 在空闲 agent 队列中按 hello FIFO 绑定首个 agent；无可用 agent 时最多等待 `AGENT_BIND_TIMEOUT_SECONDS`（默认 30 秒），超时返回 504 并销毁新建沙箱。每个沙箱独占一个 agent，hello 不携带沙箱身份，因此该绑定只按到达顺序成立；桥日志记录同一限制。
- 每个 agent 同时只允许一个长轮询和一个在途任务；重复轮询或任务结果不匹配返回 409。任务响应在传输中丢失时，agent 下一次轮询携带 `recover=true` 重新获取当前任务；过期在途任务由桥后台回收。exec 等待结果使用请求中的 `budget_seconds`，超时返回 504。
- `read`、`write` 的文件路径必须位于 `HOME`；agent 通过目录文件描述符、`O_NOFOLLOW` 和同目录原子替换落实边界。`write` 只接受 base64 内容。
- agent 只校验 argv 的形状，不维护命令白名单；具体命令是否允许由调用方负责。`agent_id` 与 `task_id` 是随机标识，agent 端点按这两个标识匹配在线通道与在途任务。
- `export` 在 reverse 模式下先通过 exec 枚举 `HOME` 下的普通文件，再逐文件排队读取并生成 tar；`delete` 销毁沙箱并清除反向绑定。

## 部署落地（2026-12-08 实测）

| 组件 | 位置 | 说明 |
| --- | --- | --- |
| 沙箱模板 | `13763f74-c8c9-4975-acf5-1fedbc9a5f08` | 自定义工具模板，镜像 `hub.kce.ksyun.com/shipmate/kci-agent:v3` |
| 反向 agent 镜像 | `kci-agent:v3` | `python:3.12-slim` + `useradd -u 1000 -d /home/dev`，内置 `BRIDGE_URL` |
| 桥镜像 | `kci-bridge:v11` | 同时提供 `/agent/*`、`/invocations` 与 `/v1/sandboxes*` |
| 桥部署 | ks `/etc/systemd/system/kci-bridge.service` | `docker run --env-file /etc/kci-bridge/bridge.env`，8080->8000 |
| 桥配置 | ks `/etc/kci-bridge/bridge.env`（0600） | `BRIDGE_TOKEN`、`KCI_TEMPLATE_ID`、`KCI_API_KEY`、`EXEC_MODE=reverse` |

ks 侧端口放行：云防火墙 8080 已开，系统 `ufw allow 8080/tcp`。

buildexecd 对应参数：

```bash
-sandbox-backend kci \
-kci-base-url http://<bridge-host>:8080 \
-kci-token-file /etc/shipmate/kci-token \   # 0400，内容为 BRIDGE_TOKEN
-kci-template shipmate=13763f74-c8c9-4975-acf5-1fedbc9a5f08 \
-kci-sandbox-home /home/dev \
-kci-sandbox-uid 1000
```

### 实测证据

`internal/sandbox/kci_live_test.go`（`KCI_LIVE=1 KCI_TOKEN=...`）真机结果：

```
instance=9c3e58d0-55a8-48d3-9a3f-0e4dfb97c01a
exec stdout="uid=1000(dev) gid=1000(dev) groups=1000(dev)\n" exit=0
observe uid=1000 gid=1000 egress="denied" docker_absent=true violations=[]
PASS（60.14s，含冷启动）
```

### 与官方路径的差异

- 数据面**不走 envd**：`cn-beijing-6.instance.sandbox.ksyun.com` 在 ks 与平台运行时内均 `gaierror`，e2b SDK 只能建/删沙箱，`exec`/文件读写不可用；反向通道是当前环境下唯一可用的执行路径。
- 未做镜像二次改造：自定义镜像从 `python:3.12-slim` 起，不继承 `sandbox-entrypoint.sh`，因此沙箱内没有官方 envd/ksadk；本项目不需要它们。
- 模板绑定按 hello FIFO，单并发创建场景成立；并发创建需平台提供沙箱身份注入（`envVars` 已在控制面记录，但未验证是否进入容器环境）。

## 托管到任意宿主（含 mac）

桥不依赖 ks：任何能出网、能被沙箱回连的机器都能跑。仓库自带脚本：

```bash
# 容器方式（有 docker 的机器；ks 当前即此方式）
sudo install -d -m 700 /etc/kci-bridge
sudo tee /etc/kci-bridge/bridge.env >/dev/null <<'EOF'
BRIDGE_TOKEN=<与 buildexecd 的 kci-token 一致>
KCI_TEMPLATE_ID=13763f74-c8c9-4975-acf5-1fedbc9a5f08
KCI_API_KEY=<KCI API Key>
EXEC_MODE=reverse
EOF
sudo chmod 600 /etc/kci-bridge/bridge.env
tools/kci-bridge/deploy.sh docker start     # 容器带 --restart unless-stopped，随 docker 起

# venv 方式（mac 未装 docker）
ENV_FILE=$HOME/.config/kci-bridge/bridge.env tools/kci-bridge/deploy.sh native start
```

换宿主只需两步：在沙箱模板的 agent 镜像里改 `BRIDGE_URL`（或在模板环境变量中注入），并确保 8080 可从公网回连。mac 上运行时记得路由器/防火墙放行该端口，且 `BRIDGE_URL` 用公网地址。

更新 agent 镜像后需在控制台把模板指向新 tag：`tools/kci-agent/build-and-push.sh <tag>`。
