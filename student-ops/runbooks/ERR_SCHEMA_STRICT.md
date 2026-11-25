# ERR_SCHEMA_STRICT — 严格 JSON Schema 拒绝

> 域：Broker ｜ 状态：HTTP 400 ｜ 告警：哈希链 `rejected` 审计（非必达告警）
> 手册路径：`student-ops/runbooks/ERR_SCHEMA_STRICT.md`

## 一、现象判定

- `broker_call` 返回 HTTP `400`，`err_code = ERR_SCHEMA_STRICT`；
- 触发层为四选一：同层级**重复 JSON 键**、**未知字段**（`additionalProperties: false`）、
  请求体超过 **2MB**、或 JSON Schema 类型/枚举违例；
- 审计链 `phase = rejected` 记录命中的具体层与字段名。

## 二、只读诊断（控制面主机）

```bash
# 1) 拒绝明细
tail -n 50 /var/lib/student-broker/audit-chain.jsonl \
  | jq -c 'select(.phase == "rejected" and (.payload.err_code? == "ERR_SCHEMA_STRICT"))' 

# 2) 对照入参 Schema（shipmate-core 仓内嵌片，只读）
grep -n '"additionalProperties": false' /opt/shipmate-core/internal/schema/*.json 2>/dev/null \
  || echo "schema 嵌片随控制面二进制分发，参数形状见 cmd/broker/AGENTS.md 第三节"
```

## 三、恢复步骤

1. **Agent 触发**：在剩余预算内自修——删除未知字段、由适配器以标准库严格序列化重发；
   超过 2MB 的超大 diff 拆分为多次 `proposal.submit` 或改由 `repo.read` 分块。
2. **重复键场景**：检查调用方序列化库是否把注释性字段多次输出；修正后重发。
3. **持续同源拒绝**（同一调用方第三次以上）：判定为调用方实现缺陷，冻结该会话并输出
   人工待办，由维护者修复适配器代码后新会话重试。

## 四、禁止操作

- 禁止上调 2MB 上限、打开未知字段容忍或将 `additionalProperties` 改为 `true`；
- 禁止手工删除审计链 `rejected` 行"清理噪音"；
- 禁止用宽松解析器预清洗请求再转发（掩盖调用方缺陷，属系统级回退）。
