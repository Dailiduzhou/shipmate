# requests/ — 生产发布请求

本目录是维护者向生产发布提请的唯一入口：`requests/prod.json`（一张请求 = 一次发布）。
请求 PR 合并进 `student-ops:main` 即触发 [`release.yaml`](../.github/workflows/release.yaml)：
`verify-candidate` 反查核验 → `approve-production` 独立人工审批 → `publish-manifest`
签发不可变 `manifest.json` Release 资产。

## 一、提交规约

1. **候选来源**：六个绑定字段（`source_sha`、`build_run_id`、`image`、
   `migrations_sha256` 及 `app_id`、`migration_target_version`）必须与 `student-app`
   仓 `image-publish` Job 产出的 `candidate.json` 逐字段一致；`verify-candidate`
   会按 `host-policy.json` 固化的 `app_repo_id` 反查该 `build_run_id` 验真，不一致即拒绝。
2. **字段形状**：与 [PRD §8.2](../../PRD.md) 完全一致，`additionalProperties: false`
   语义 —— 严禁携带 `command`、`volumes`、`secret_path`、`sql_url`、内联 Compose 文本
   等任何执行能力字段。
3. **`migration_mode` 判定**：
   - `none`：`migration_target_version` 必须等于 candidate 的
     `highest_migration_version`（镜像内不得存在未应用的待执行迁移）；
   - `expand`：`0 < migration_target_version ≤ highest_migration_version`，且对应
     `student-app` PR 已通过 N / N−1 双版本兼容测试。
4. **`config_revision`**：必须是宿主 `/etc/student-app/config/` 已安装并被
   `policies/host-policy.json` 允许的修订；先装配置、后提请求。
5. **本地自检**（提交 PR 前必跑）：
   ```bash
   python3 policies/validate-prod-request.py requests/prod.json policies/host-policy.json
   ```
6. **审批人纪律**：请求提交人不得在 `production` Environment 审批面板点击 Approve
   （Required Reviewers + prevent self-reviews 已由 `github-setup.py` 强制）。

初始仓不含 `prod.json`：`prod.json.example` 仅为字段形状样例，直接复制后须替换为
真实刚产出的 `candidate.json` 数值。任何时点仓内至多存在一个待审批的发布请求。

## 二、提交后链路（对 F01 / SEC09 / SEC10 的含义）

| 环节 | 结果 |
| --- | --- |
| 合并触发 `release.yaml` | `verify-candidate` 反查构建 Run（`ci.yaml`、push `main`、head_sha 绑定、completed/success）与 `candidate.json` 逐字段一致，产出源码 Diff + SQL 摘要的审批人核验报告 |
| `approve-production` | 挂起于 `production` Environment，非提交人的维护者人工审批 |
| `publish-manifest` | 签发 `generation = github.run_number`、`ops_commit = github.sha`、默认 24h 有效的 `manifest.json`，上传为不可覆盖的 GitHub Release 资产 |
| 生产主机 | Deployer 每 30–60s 轮询拉取，独立复验审批链、绑定与时效后执行备份门禁 → 迁移 → 蓝绿切流 |

攻击面结论：伪造请求在 `verify-candidate` 即死；绕过审批签发的伪造 Release 在
Deployer 端审批链复验处死（`ERR_MANIFEST_UNAUTHORIZED`）；重放旧 `generation` 或
失败 `release_id` 在 Deployer 幂等与隔离规则处死（SEC10）。
