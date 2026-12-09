# 文档索引

按「第一次进来读什么」排序。

| 文档 | 读它解决什么 |
| --- | --- |
| [`delivery.md`](delivery.md) | 交付总入口：交付了什么、验收结论、怎么复现、残留风险。**从这里开始** |
| [`acceptance-report.md`](acceptance-report.md) | 验收结论与证据边界：22 套用例、阶段六七、KCI 后端补验、哪些是实测哪些是推理 |
| [`handoff.md`](handoff.md) | 接手与运维：环境拓扑、怎么跑验收、已知的坑、待办、凭据 |
| [`host-provisioning.md`](host-provisioning.md) | 宿主搭建与运维红线（隔离、沙箱守护、备份恢复、断言纪律） |
| [`kci-runtime-contract.md`](kci-runtime-contract.md) | KCI 沙箱后端契约：反向通道、envd 不可达的绕行、SEC07 适用性 |
| [`kci-backend-results.md`](kci-backend-results.md) | KCI 后端实测台账：11 套用例、DEP07、F03、A2/F02、未验证项 |
| [`kci-agentengine-verification.md`](kci-agentengine-verification.md) | AgentEngine（托管运行时）逐项核对：端点、会话、审计、观测 |
| [`verification-plan.md`](verification-plan.md) | 验证计划与判据来源，对应 PRD 条目 |
| [`archive/`](archive/) | 历史接手说明，仅作溯源 |

## 写作红线

本仓库公开，文档里不写：内网/公网地址与端口、账号与子账号标识、实例与仓库 ID、宿主绝对路径、
凭据与口令（含示例）、他人可见的项目/组织名。需要举址一律用 `<bridge-host>`、`<account-id>`
这类占位符，复现脚本从环境变量取值。
