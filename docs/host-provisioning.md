# 宿主投产清单（Deployer / 备份 / 出网）

本文件补齐 `bootstrap.sh` 无法自动完成、且必须由维护者一次性完成的宿主侧动作。
全新空白主机的标准顺序：`scripts/bootstrap.sh` → 本清单 → `scripts/github-setup.py` → 首次发布。

## 1. config revision 文件

`/etc/student-app/config/config-revision.example.yaml` 由 bootstrap 生成。为
`host-policy.json` 的 `allowed_config_revisions` 中每个条目复制一份：

```bash
install -m 0444 /etc/student-app/config/config-revision.example.yaml \
  /etc/student-app/config/prod-cfg-v1.yaml
```

权限必须 **0444**：应用容器以 uid 10001 只读挂载该文件，`0400 root:root`
会导致容器内读取失败，并表现为 `ERR_MIGRATION_DB_UNAVAILABLE`（config load failed）。

## 2. Deployer 的 GitHub 只读令牌

Deployer 复验审批链与拉取 release 资产需要只读令牌。使用 fine-grained PAT，
仅授予两个仓库的 `Contents: Read-only` 与 `Actions: Read-only`。

```bash
install -m 0400 -o root -g root /dev/null /etc/student-app/secrets/deployer_github_token
# 写入令牌内容后，在 /etc/student-app/deployer.env 增加一行（0600）：
#   STUDENT_DEPLOYER_GITHUB_TOKEN=<token>
```

未配置令牌时匿名请求可用，但 GitHub 对单 IP 限流 60 次/小时，deployer timer
每分钟轮询一次会立刻耗尽，表现为 `ERR_MANIFEST_FETCH_FAILED`。

## 3. 出网要求与代理

宿主需可访问 `api.github.com`、`raw.githubusercontent.com`、
`release-assets.githubusercontent.com`。受限网络下用代理：

```bash
SHIPMATE_EGRESS_PROXY=http://proxy.example:3128 scripts/bootstrap.sh
```

bootstrap 会把 `HTTP_PROXY/HTTPS_PROXY/NO_PROXY` 写入 `deployer.env`。
`NO_PROXY` 必须包含 `127.0.0.1,localhost,::1` 与宿主自有公网入口，
否则 Deployer 的健康探测会经代理回环而超时，触发 `ManualRequired` 冻结。

## 4. 备份异地目标

```bash
SHIPMATE_BACKUP_REMOTE=macbackup:/path/to/backups scripts/bootstrap.sh
```

- rclone 远端需事先配置（如 sftp：`rclone config create macbackup sftp host=... port=... user=... key_file=...`）。
- 未指定时 bootstrap 生成 `age-keygen` 密钥对并把公钥写入 `BACKUP_AGE_RECIPIENT`，
  备份即处于可用状态；`BACKUP_REMOTE` 仍为空则备份按时 Fail-Closed 告警。

## 5. host-policy 固化

`host-policy.json` 初始为零值脚手架（Fail-Closed）。投产时写入真实值：
`app_repo_id`、`ops_repo_id`、`release_workflow_id`、`image_registry_prefixes`、
`allowed_config_revisions`、`ops_scripts_sha256`（必须 pin `scripts/backup-db.sh`）。

## 6. 自检

```bash
systemctl start student-deployer.service   # 期望：无 ERR_* 且 readyz 200
scripts/backup-db.sh && echo backup-ok      # 期望退出 0 且产物已上传远端
student-deployer reconcile                  # 期望 journal converged
```

## 0. 源码与二进制（空白主机第一步）

宿主需要 Go 1.23 及以上（`go.mod` 声明 `go 1.23.0`）。Ubuntu 22.04 仓库自带的
Go 版本过低，按官方二进制安装：

```bash
curl -fsSL https://go.dev/dl/go1.23.4.linux-amd64.tar.gz -o /tmp/go.tgz
tar -C /usr/local -xzf /tmp/go.tgz && rm -f /tmp/go.tgz
export PATH=/usr/local/go/bin:$PATH
```

拉取源码并构建四个二进制：

```bash
git clone https://github.com/Dailiduzhou/shipmate.git /opt/shipmate-src
cd /opt/shipmate-src
for c in broker buildexecd deployer notifier; do
  go build -trimpath -o /usr/local/bin/student-$c ./cmd/$c
done
chmod 0755 /usr/local/bin/student-*
# buildexecd 需要宿主侧 CAP_NET_ADMIN 装配沙箱受控出口（veth + 白名单代理）
setcap cap_net_admin=+ep /usr/local/bin/student-buildexecd
getcap /usr/local/bin/student-buildexecd
```

`bootstrap.sh` 只安装 systemd 单元与目录结构；二进制与文件能力由本步骤提供，
缺失时 `student-deployer.timer` 会启动失败并在日志中明确提示。
