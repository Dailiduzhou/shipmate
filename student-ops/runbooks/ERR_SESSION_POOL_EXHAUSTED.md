# ERR_SESSION_POOL_EXHAUSTED — 会话令牌池已耗尽

> 域：Agent 运行时 ｜ 级别：P2_WARN ｜ 不产生部署动作
> 手册路径：`student-ops/runbooks/ERR_SESSION_POOL_EXHAUSTED.md`

## 一、现象判定

- `POST /v1/tasks` 返回 `503`，响应体为 `{"error": "ERR_SESSION_POOL_EXHAUSTED"}`
- 运行时日志：`journalctl -u student-agent-runtime`；任务未被受理，没有创建沙箱

## 二、只读诊断

```bash
# 令牌池里的会话条数（自托管固定路径）
python3 -c "import json;print(len(json.load(open('/etc/student-app/agent-runtime/bx-sessions.json'))))"
# 已被占用（已有会话记录）的会话数
python3 -c "import sqlite3;c=sqlite3.connect('file:/var/lib/student-agent-runtime/agent_sessions.sqlite3?mode=ro',uri=True);print(c.execute('select count(*) from agent_sessions').fetchone()[0])"
# 正在运行的任务数
systemctl status student-agent-runtime --no-pager
```

两者相等即令牌池耗尽：每个会话令牌只服务一个会话，会话结束后不回收。

## 三、处置

1. 扩充令牌池：调大 `SHIPMATE_AGENT_TOKENS` 后由管理员在 `bx-sessions.json` 追加新的
   `{session_id: token}` 条目，并以同一文件作为 buildexecd 的 `-sessions` 重启 buildexecd。
2. 同时为新增会话在 `broker-sessions.json` 补一条 Broker 绑定。
3. 重启运行时：`systemctl restart student-agent-runtime`。
4. 不要删除 `bx-sessions.json` 重建：buildexecd 与运行时必须持有同一份令牌，删除后既有绑定全部失效。

## 四、验证恢复

- `POST /v1/tasks` 返回 `202` 与新的 `session_id`
- `ERR_SESSION_POOL_EXHAUSTED` 不再出现

## 五、关联

- 下游：`ERR_AUTH_INVALID`（运行时持有的令牌与 buildexecd `-sessions` 不一致）
- 相邻：`ERR_WAKE_DELIVERY_FAILED`（会话挂起后唤醒失败）
