# 验收证据摘要（2026-12-02）

本目录放**每套用例最新一次运行的 `summary.json` 摘要**（逐条 `checks[]` 与判定结果），
另有三类附加入库物：F04 构建链的 run 记录、平台能力探测结果、以及扁平的 `dep08-*` 摘要（取自全量 run），
用于让克隆仓库的人能核对结论。完整的 run 目录（含 wire/proc 记录、控制台日志、生产探针日志、
事故现场存档，体量随用例数变化）不入库，`.gitignore` 已排除 `evidence/` 与 `evidence-pack/`，需要时向验证方索取。

- 结论与边界：`docs/acceptance-report.md`
- 判据定义：验证计划由交付方保存，不随仓库公开
- 环境搭建与运维红线：`docs/host-provisioning.md`

| 类别 | 套件 |
| --- | --- |
| 安全 | sec01–sec10 |
| 破坏性注入 | dep01–dep08 |
| 数据 | data01–data03 |
| 运维 | ops01–ops02 |

除下段列出的 `dep08-*` / `f10-remote-restore-*` / `sec07-20261210*` 外，其余 run 目录名中的时间戳为 UTC，
且产生于 2026-12-02（验收环境隔离改造之后）。

## 字段语义（重要）

`res.require(check_id, ok, expected, observed, detail="")` 的第 4 个位置参数就是 `observed`。
失败时会立刻抛 `CaseFailure` 中止用例，所以每条 check 的判定看 `ok`。
`DEP08` 唤醒闭环有部分调用把**条件不成立时的说明文案**塞进了 `observed` 槽位，因此该用例的
`observed` 里会出现「状态机被推进」「运行时 API Key 出现」这类否定语句，同时另一些调用记录的是真实
测量值（如 `termination=ci_pending rounds=0 builds=1`）。判定一律以 `ok` 为准，不要按字面理解。

目录内另有 2026-12-09 的 `dep08-*`（KCI 后端全量 run 中的唤醒闭环 44 条，命名沿用 UTC 时间戳）
与 `f10-remote-restore-*`（异地备份恢复计时与 app_smoke 结果，文件名用本地日期，
JSON 内的 `restore_id` 才是 UTC）。其中 `dep08-local-*` 是本地后端补跑，`dep08-20261209T073343Z-*` 取自 KCI 全量 run；
`sec07-20261210T005744Z-sec` 是 12-10 修正宿主路径判据后的重跑（25 checks）。
