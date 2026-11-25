# ERR_MIGRATION_BUNDLE_MISMATCH — 迁移树哈希与清单不符（退出码 41）

> 域：Migrate ｜ 退出码：`41` ｜ 告警：`P1_HIGH` 必达，`release_id` 进隔离列表
> 手册路径：`student-ops/runbooks/ERR_MIGRATION_BUNDLE_MISMATCH.md`

## 一、现象判定

- 一次性 `migrator` 容器（`compose.migrate.yaml`）返回退出码 `41` 后即被销毁；
- `deploy-events.jsonl` 出现 `step = run_expand_migration, status = failure,
  err_code = ERR_MIGRATION_BUNDLE_MISMATCH`；该 `release_id` 写入 `failed_release_ids`；
- 含义：镜像内 `/app/migrations/*.up.sql` 树 SHA256 ≠ `manifest.json` 的
  `migrations_sha256`；**线上旧槽位零变更**（迁移在任何切流动作之前被阻断）。

## 二、只读诊断（生产宿主）

```bash
# 1) 事件定位与时间线
tail -n 30 /var/lib/student-deployer/deploy-events.jsonl | jq -c 'select(.err_code == "ERR_MIGRATION_BUNDLE_MISMATCH")'

# 2) 本轮清单与请求绑定字段（release 资产 + 不可变 ops_commit 反查）
gh api "repos/<owner>/student-ops/releases" --jq '.[0] | .tag_name'   # 取最新 release-prod-*
gh api "repos/<owner>/student-ops/releases/latest/assets" | jq -r '.[0] | .browser_download_url'
jq '{image, migrations_sha256, ops_commit, build_run_id}' <manifest.json 路径>

# 3) 三方哈希对照（离线、不动生产库）：candidate.json 的树哈希 vs 清单
gh api "repos/<owner>/student-app/actions/runs/$(jq -r .build_run_id <manifest.json>)/artifacts" \
  --jq '.artifacts[] | select(.name == "candidate.json") | .id'
# （下载 candidate.json 后）jq '{image, migrations_sha256, highest_migration_version}'

# 4) 离线复算镜像内迁移树哈希（同一 digest，隔离环境执行，禁止连生产库）
sudo docker run --rm --entrypoint /app/app "$(jq -r .image <manifest.json>)" \
  migrate --migrations-dir=/app/migrations --target-version=0 2>&1 | head -5   # 期望报出树哈希不符
```

## 三、恢复步骤

1. 定位漂移源头，三选一：
   - **请求陈旧**（最常见）：`student-app` 在 `image-publish` 之后又产出新构建，发布请求
     引用了旧 `build_run_id`/旧 digest —— 维护者以最新 `candidate.json` 重提
     `requests/prod.json`（新 `generation`、新审批）；
   - **审批后的清单被替换**：核对 `approval_run_id` 与 `ops_commit` 绑定不再一致 ——
     按 `ERR_MANIFEST_UNAUTHORIZED` 处理（安全事件）；
   - **镜像被重打同 tag**：`image-publish` 为 digest 绑定不可变，此情形即上述第 (1) 类。
2. 修正后的请求须再次通过 `verify-candidate` 反查与独立审批后签发。
3. 确认失败 `release_id` 停留在 `state.failed_release_ids`，Timer 不会重复拉起。

## 四、禁止操作

- 禁止手工改 `requests/prod.json` 或 `manifest.json` 的 `migrations_sha256` 去"对上镜像"；
- 禁止在生产宿主对生产库执行任何 `migrate` 子命令或手工 DDL 补数；
- 禁止把 `failed_release_ids` 清空后让 Timer 重试同一 release；
- 禁止跳过发布前备份门禁（备份元数据 `/var/lib/student-deployer/last-backup.json` 校验）。
