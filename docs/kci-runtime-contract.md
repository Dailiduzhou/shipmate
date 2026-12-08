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
