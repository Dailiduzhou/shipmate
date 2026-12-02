# ERR_SESSION_HEAD_REWIND — 事件基线早于会话当前基线

> 域：Notifier ｜ 级别：P2_WARN ｜ 不产生部署动作
> 手册路径：`student-ops/runbooks/ERR_SESSION_HEAD_REWIND.md`

## 一、现象判定

- Webhook 事件的 `head_sha` 早于会话已记录的基线（回退、重放或分支被改写）
- Notifier 丢弃该事件并记录 `ERR_SESSION_HEAD_REWIND`，不唤醒编排

## 二、只读诊断

```bash
journalctl -u student-notifier -n 100 --no-pager | grep ERR_SESSION_HEAD_REWIND
# 对照该会话当前基线
python3 -c "import json;d=json.load(open('/var/lib/student-notifier/sessions.json'));print(d.get('<session_id>',{}).get('head_sha'))"
# 对照事件里的 head_sha 与仓库当前 main
git ls-remote https://github.com/<owner>/<repo> refs/heads/main
```

## 三、处置

1. 若是**重放/乱序**投递：忽略，属正常保护。
2. 若是**分支被 force-push 回退**：确认代码状态是否符合预期；需要继续工作时由人工重新发起任务，让基线重置。
3. 不要手工改 `sessions.json` 的 `head_sha` 来"让它通过"——那会绕过重放防护。

## 四、验证恢复

- 后续事件 `head_sha` 不早于基线时可正常唤醒
- 同一 `session_id` 不再重复出现该错误

## 五、关联

- 相邻：`ERR_SESSION_CLOSED`（会话已关闭）
- 上游成因常见于 `git push --force` 与 webhook 重投
