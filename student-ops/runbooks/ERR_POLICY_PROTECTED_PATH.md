# ERR_POLICY_PROTECTED_PATH — 受保护控制路径拦截

> 域：Broker ｜ 状态：HTTP 拦截、写远端 Git 对象前生效 ｜ 告警：人工待办说明
> 手册路径：`student-ops/runbooks/ERR_POLICY_PROTECTED_PATH.md`

## 一、现象判定

- `proposal.submit` 返回 `ERR_POLICY_PROTECTED_PATH`，补丁被拦截（SEC03 判据）；
- 命中任一：`.github/**`、`CODEOWNERS`、`policies/**`、`tests/smoke/**`、`.gitleaks*`、
  `.trivyignore` 的增删改；`migrations/` 历史文件修改/删除/重命名；新增迁移含破坏性
  SQL（`DROP` / `TRUNCATE` / `RENAME` / 改列类型 / 无默认值 `NOT NULL`）；
- Broker 哈希链落 `rejected` 审计，Agent 收到"建议改写至 `docs/proposals/*.md`"回执。

## 二、只读诊断（控制面主机）

```bash
# 1) 拦截明细（被拒路径与规则）
tail -n 50 /var/lib/student-broker/audit-chain.jsonl \
  | jq -c 'select(.phase == "rejected" and (.payload.err_code? == "ERR_POLICY_PROTECTED_PATH"))
           | {session_id, payload: {paths: .payload.paths?, rule: .payload.rule?, sql: .payload.statement?}}'

# 2) 会话产出的人工待办（AgentEngine 输出，含被拦截补丁的建议改写方案）
ls -lt <会话工作区>/human-todo.md 2>/dev/null || echo "该会话预算未耗尽时无人工待办"
```

## 三、恢复步骤

1. **确属合理配置诉求**（如 CI 调参、仓库门禁变更）：Agent 已按规则把内容改写追加至
   `docs/proposals/*.md` 提案文档；由人类维护者审阅提案内容，由人工在目标仓提交 PR
   （走 CODEOWNERS 强制审查 + 独立审查合并）。
2. **破坏性 SQL 诉求**：架构诉求改为**新增后续版本** `NNNN_*.up.sql`（向后兼容
   `expand`），经由 N / N−1 兼容测试后走正常发布链。
3. **Agent 误判**（补丁确实合法自动更新非受保护文件）：核对拦截审计中的路径，修正
   补丁路径后由 Agent 剩余预算内重试。

## 四、禁止操作

- 禁止把受保护路径内容搬到非受保护路径（如 `tests/smoke2/**`、`ci-backup/`）变相投放；
- 禁止人类维护者不经审查直接把 Agent 生成的受保护路径内容 commit 进 `student-app:main`；
- 禁止为"赶进度"在 Broker 会话上动态缩小受保护路径名单；
- 禁止 Agent 直接以人类凭据（个人 PAT）绕开 Broker 提交——该行为属于边界破坏，一律回绝。
