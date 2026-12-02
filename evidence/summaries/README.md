# 验收证据摘要（2026-12-02）

本目录只放**每套用例最新一次运行的 `summary.json` 摘要**（逐条 `checks[]` 与判定结果），
用于让克隆仓库的人能核对结论。完整的 run 目录（含 wire/proc 记录、控制台日志、生产探针日志、
事故现场存档，约 72M）不入库，`.gitignore` 已排除 `evidence/` 与 `evidence-pack/`，需要时向验证方索取。

- 结论与边界：`docs/acceptance-report.md`
- 判据定义：`docs/verification-plan.md`
- 环境搭建与运维红线：`docs/host-provisioning.md`

| 类别 | 套件 |
| --- | --- |
| 安全 | sec01–sec10 |
| 破坏性注入 | dep01–dep07 |
| 数据 | data01–data03 |
| 运维 | ops01–ops02 |

所有 run 目录名中的时间戳均为 UTC，且均产生于 2026-12-02（验收环境隔离改造之后）。
