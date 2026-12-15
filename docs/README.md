# 文档索引

| 文档 | 读它解决什么 |
| --- | --- |
| [`delivery.md`](delivery.md) | 交付总入口：交付了什么、验收结论、怎么复现、残留风险 |
| [`project-status.md`](project-status.md) | 项目现状与新手友好度评估：当前已跑通能力、日常使用 vs 冷启动体验拆解、真实卡点与阶段 C 路线图 |
| [`acceptance-report.md`](acceptance-report.md) | 验收结论与证据边界：用例矩阵、阶段六/七、KCI 后端补验 |
| [`kci-runtime-contract.md`](kci-runtime-contract.md) | KCI 沙箱后端契约：反向通道、执行面映射、SEC07 适用性 |
| [`host-provisioning.md`](host-provisioning.md) | 宿主搭建与运维红线 |
| [`dual-backend-plan.md`](dual-backend-plan.md) | 执行方案：自托管与星源云托管双后端的切换点、组件改动、实施顺序与云托管启用条件 |

验收过程记录、环境拓扑、门禁逐条结算等内部材料由交付方单独保存，不随仓库公开。

## 写作红线

本仓库公开，文档里不写：内网/公网地址与端口、账号与子账号标识、实例与仓库 ID、宿主绝对路径、
凭据与口令（含示例）、他人可见的项目/组织名。需要举址一律用 `<bridge-host>`、`<account-id>`
这类占位符，复现脚本从环境变量取值。
