# 验收证据摘要（2026-12-02）

本目录只放**每套用例最新一次运行的 `summary.json` 摘要**（逐条 `checks[]` 与判定结果），
用于让克隆仓库的人能核对结论。完整的 run 目录（含 wire/proc 记录、控制台日志、生产探针日志、
事故现场存档，约 72M）不入库，`.gitignore` 已排除 `evidence/` 与 `evidence-pack/`，需要时向验证方索取。

- 结论与边界：`docs/acceptance-report.md`
- 判据定义：验证计划由交付方保存，不随仓库公开
- 环境搭建与运维红线：`docs/host-provisioning.md`

| 类别 | 套件 |
| --- | --- |
| 安全 | sec01–sec10 |
| 破坏性注入 | dep01–dep08 |
| 数据 | data01–data03 |
| 运维 | ops01–ops02 |

所有 run 目录名中的时间戳均为 UTC，且均产生于 2026-12-02（验收环境隔离改造之后）。

## 字段语义（重要）

`checks[].observed` 在多数用例中是实测值，但 `DEP08` 唤醒闭环沿用
`res.require(name, condition, expected, failure_note)` 的写法：第 4 个参数是**条件不成立时的说明文案**，
不是实测值。因此该用例的 `observed` 会出现「状态机被推进」「运行时 API Key 出现」这类语句，
判定一律以 `ok` 字段为准，不要按字面理解成失败。

目录内另有 2026-12-09 的 `dep08-*`（KCI 后端全量 run 中的唤醒闭环 44 条）
与 2026-12-10 的 `f10-remote-restore-*`（异地备份恢复计时与 app_smoke 结果）。
