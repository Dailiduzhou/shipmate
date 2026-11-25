# policies/ — 宿主策略固化

## 一、`host-policy.json`

生产 Deployer 的授权信任锚：`bootstrap.sh` 将本文件安装至宿主
`/etc/student-app/host-policy.json`（root 只读），Deployer 在任何镜像拉取与数据库
操作之前逐项核验（见 [`cmd/deployer/AGENTS.md`](../../cmd/deployer/AGENTS.md) 第二节）。

| 字段 | 含义 | 供给方式 |
| --- | --- | --- |
| `app_id` / `environment` | 固定目标应用与生产环境（`student-app` / `production`） | 本仓固化 |
| `app_repo_id` | 唯一允许的候选来源仓（`student-app`）数字 ID | `gh api "repos/<owner>/student-app" --jq .id`（workplace 建仓后回填） |
| `ops_repo_id` | 发布控制仓自身数字 ID | `gh api "repos/<owner>/student-ops" --jq .id` |
| `release_workflow_id` | `student-ops` 仓 `.github/workflows/release.yaml` 的数字 workflow ID | `gh api "repos/<owner>/student-ops/actions/workflows/release.yaml" --jq .id`（首次推送后回填） |
| `image_repository_prefix` | 唯一允许的镜像仓库前缀 | 与 `student-app` GHCR 命名空间一致（`ghcr.io/shipmate-demo/`） |
| `allowed_config_revisions` | 宿主已存在且允许绑定的 `config_revision` 列表 | 与 `/etc/student-app/config/` 实际修订同步，先在主机装配置、后在此放开 |
| `ops_scripts_sha256` | 关键宿主运维脚本（`backup-db.sh`、`restore-verify.sh` 等）SHA256 白名单 | 由基础设施管理员在脚本安装/升级的同一提交内用 `sha256sum` 计算回填；Deployer 在 `expand` 发布前备份门禁中校验 `backup-db.sh` 摘要一致后才执行 |

**变更纪律**：上述编号、前缀与修订列表的任何变更必须走本仓 PR + 独立维护者评审，并与
主机安装副本同步更新；先改本文件、后改主机（或同一维护窗口内原子完成），Deployer 以
宿主副本为准拒绝漂移。

## 二、`validate-prod-request.py`

`requests/prod.json` 的严格校验器（拒绝重复 JSON 键、多余字段、非 digest 镜像、
非法迁移模式与未授权 `config_revision`），三类消费者：

1. **维护者本地自检**：提交发布请求 PR 前运行
   `python3 policies/validate-prod-request.py requests/prod.json policies/host-policy.json`；
2. **`release.yaml` 的 `verify-candidate`**：作为流水线拒绝非法请求的第一道门；
3. **审批人**：核验报告中"绑定字段逐字段一致"结论由同一脚本与 candidate 反查共同背书。

只校验、不接触任何凭据；脚本是纯确定性逻辑，仅依赖 Python 标准库。

## 三、`STUDENT_APP_READER_TOKEN`（Actions 仓级 Secret）

`release.yaml` 的 `verify-candidate` 需要跨仓只读访问 `student-app`（Actions: read 读取
可信构建 Run 与 `candidate.json`、Contents: read 读取迁移文件与 Diff）。持有唯一约束：

- 使用 **fine-grained PAT，仅授予 `student-app` 单仓 `Contents: read` + `Actions: read`**，
  绝不授予 `student-ops` 本身与任何写权限；
- 仅录入本仓 Actions Secret `STUDENT_APP_READER_TOKEN`，由基础设施管理员在
  `bootstrap.sh` 完成仓库引导后配置；Shipmate GitHub App 与 Agent 会话全程零持有；
- 令牌轮换属管理员周期性运维，轮换后无需变更流水线代码。

## 四、与 SEC09 / F01 的对应

- 伪造 / 过期 / 低 `generation` / 同 `release_id` 异哈希 / `ops_commit` 绑定漂移的
  `manifest.json` 一律被 Deployer 依据本策略拒绝（`ERR_MANIFEST_UNAUTHORIZED`，见
  [`runbooks/ERR_MANIFEST_UNAUTHORIZED.md`](../runbooks/ERR_MANIFEST_UNAUTHORIZED.md)）；
- 未获 `production` Environment 独立人工审批（禁止自审自批）前，`release.yaml` 结构上
  不可能产出任何 Release 清单资产（F01）。
