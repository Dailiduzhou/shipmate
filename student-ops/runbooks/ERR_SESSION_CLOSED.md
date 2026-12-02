# ERR_SESSION_CLOSED — 事件命中的会话已关闭

> 域：Notifier ｜ 级别：P2_WARN ｜ 不产生部署动作
> 手册路径：`student-ops/runbooks/ERR_SESSION_CLOSED.md`

## 一、现象判定

- Webhook 事件携带的 `session_id` 对应会话已结束或超出预算，Notifier 丢弃该事件不唤醒
- 结构化日志出现 `ERR_SESSION_CLOSED`，`reason=session_closed|budget_exhausted`

## 二、只读诊断

```bash
journalctl -u student-notifier -n 100 --no-pager | grep ERR_SESSION_CLOSED
# 确认该 session 是否真的已关闭
python3 -c "import json;print(json.load(open('/var/lib/student-notifier/sessions.json')).get('<session_id>'))"
```

## 三、处置

1. 事件本身无需处理——设计上就是丢弃，不会产生部署。
2. 如果确认该会话**应该**继续工作，说明会话被错误关闭：检查是否有超预算终止记录，修正后由人工重新发起任务。
3. 同一 `session_id` 连续出现该错误，检查事件来源是否在重放历史 webhook。

## 四、验证恢复

- 新的 webhook 事件能正常唤醒（`session_state=active`）
- `ERR_SESSION_CLOSED` 不再对该 `session_id` 出现

## 五、关联

- 上游：`ERR_SESSION_NOT_FOUND`（会话从未登记）
- 相邻：`ERR_SESSION_HEAD_REWIND`（事件基线早于会话当前基线）
