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
# go.dev 在国内常不可达；用阿里云镜像（同一官方 tarball）
curl -fsSL https://mirrors.aliyun.com/golang/go1.23.4.linux-amd64.tar.gz -o /tmp/go.tgz
tar -C /usr/local -xzf /tmp/go.tgz && rm -f /tmp/go.tgz && export PATH=/usr/local/go/bin:$PATH
```

拉取源码并构建四个二进制：

```bash
# github.com 直连 TLS 不稳时用镜像 tarball（与 git clone 等价）
mkdir -p /opt/shipmate-src
curl -fsSL "https://ghfast.top/https://github.com/Dailiduzhou/shipmate/archive/refs/heads/main.tar.gz" \
  | tar -C /opt/shipmate-src --strip-components=1 -xz
# 或直连：git clone https://github.com/Dailiduzhou/shipmate.git /opt/shipmate-src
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

## 7. 受限网络的环境前提（实测记录）

空白主机在受限网络下需要这些前置，否则对应步骤会失败。它们属于**环境前提**，
不是流程暗改：

| 现象 | 原因 | 处理 |
| --- | --- | --- |
| `go build` 超时 | `proxy.golang.org` 不可达 | `export GOPROXY=https://goproxy.cn,direct` |
| docker 拉镜像失败 | `registry-1.docker.io` 不可达 | 配镜像加速器或 `HTTPS_PROXY` |
| Deployer 拉 manifest 超时 | `release-assets.githubusercontent.com` / `raw.githubusercontent.com` 不可达 | `SHIPMATE_EGRESS_PROXY` 传入代理；bootstrap 会把 `HTTP(S)_PROXY` 与 `NO_PROXY` 写入 `deployer.env` |
| 切流后复验超时并冻结自动化 | 外部探活 `external_url` 被代理劫持 | `NO_PROXY` 必须包含 `profile.conf` 的 `external_url` 主机（bootstrap 自动追加，见下） |

`NO_PROXY` 由 bootstrap 从 `profile.conf` 的 `external_url` 自动提取主机名追加，
因此 `profile.conf` 要**先**写 `external_url` 再带 `SHIPMATE_EGRESS_PROXY` 重跑
bootstrap（幂等，只会补 `deployer.env`）。

## 8. 备份恢复验证（OPS01 等价）

```bash
AGE_IDENTITY_FILE=/etc/student-app/secrets/backup_age.key \
RESTORE_BACKUP_PATH="$(ls -t /var/lib/student-backup/remote/*.dump.age | head -1)" \
RESTORE_APP_IMAGE="$(python3 -c 'import json;print(json.load(open("/var/lib/student-deployer/state.json"))["active_image"])')" \
RESTORE_APP_CONFIG=/etc/student-app/config/prod-cfg-v1.yaml \
  scripts/restore-verify.sh
```

恢复实例是集群级空白 PG：脚本会按宿主 `secrets/` 先建三权账号，再做
`pg_restore`，最后以只读应用容器跑 `/readyz` 与业务 Smoke。默认库名
`student_app`（与 `bootstrap.sh` 一致）。红线：RTO ≤ 3600s、RPO ≤ 86400s。

## 9. 独立告警通道

`notifier.json` 的 `channels` 支持 feishu / dingtalk / wecom / smtp，任一通道
启用后 `student-notifier alert --severity ... --err-code ... --summary ...` 即向
该地址投递（载荷含 `err_code` 与 `runbook_path`）；未配置通道时告警落盘到
`/var/lib/student-deployer/alerts-undelivered/`，不会静默丢失。
severity 取值固定为 `P0_CRITICAL` / `P1_HIGH` / `P2_WARN`。

## 10. 端口占用（务必避让）

蓝绿双槽固定占用宿主回环 `18080` 与 `18081`，Caddy 只反代当前活跃槽位。
任何运维侧的本地监听（告警接收端、调试代理、隧道）都不要使用这两个端口，
否则下一次发布启动候选槽位会因端口占用失败。本清单示例统一使用 `19081`
作为告警接收端。

## 11. 幂等与告警留痕（验收证据要求）

- `bootstrap.sh` 的幂等复跑必须落盘，复跑判据是日志末行 `changes=0`：

  ```bash
  SHIPMATE_EGRESS_PROXY=... scripts/bootstrap.sh > /var/log/shipmate-bootstrap-rerun.log 2>&1
  tail -1 /var/log/shipmate-bootstrap-rerun.log   # 期望 changes=0
  ```

- `student-notifier alert` 的投递结果（含 `alert_id`）默认只打到 stderr，验收时
  必须重定向留痕，否则告警 ID 无法事后核对：

  ```bash
  student-notifier alert --severity P1_HIGH --err-code ERR_BACKUP_FAILED \
    --app-id student-app --environment production --summary "..." \
    >> /var/log/student-notifier-alerts.log 2>&1
  ```

## 12. acceptance 套件的宿主前提（实测记录）

harness 只跑用例，不负责起 SUT 与工具链。跑 SEC/DEP/DATA/OPS 前宿主需要：

| 组件 | 用途 | 获取 |
| --- | --- | --- |
| `uidmap`（`newuidmap`/`newgidmap`，需 setuid） | rootless BuildKit 的 UID 映射 | `apt install uidmap` |
| `runc` | BuildKit OCI worker 运行时 | `apt install runc` |
| `buildkitd` / `buildctl` | 构建执行 | 官方 release 解包到 `/usr/local/bin`（受限网络可走镜像） |
| `gitleaks` | SEC05 秘密扫描门禁 | 官方 release 解包到 `/usr/local/bin` |
| `buildexecd` 专用账号 + subuid | 沙箱与 rootless 构建 | `useradd --system buildexecd`；`usermod --add-subuids 100000-165535 --add-subgids 100000-165535 buildexecd` |
| `cap_net_admin` 文件能力 | 宿主侧 veth 装配 | `setcap cap_net_admin=+ep <bin>/buildexecd` |
| ufw 放行 `sbxE+` | 沙箱到宿主代理的回环流量 | 由 `bootstrap.sh` 写入 `before.rules` |

套件运行必须显式声明契约模式并隔离宿主路径：

```bash
export SHIPMATE_STAGE_DIR=/opt/acc-stage
export SHIPMATE_HOST_CONF_DIR=$SHIPMATE_STAGE_DIR/conf
export SHIPMATE_DEPLOYER_STATE_DIR=$SHIPMATE_STAGE_DIR/deployer
export SHIPMATE_DEPLOYER_LOCK=$SHIPMATE_STAGE_DIR/deployer/deployer.lock
export SHIPMATE_BIN_DIR=$SHIPMATE_STAGE_DIR/bin
export SHIPMATE_SKIP_BUILD=1
export SHIPMATE_RELEASE_MODE=fixture
export SHIPMATE_ALLOWLIST_HOST=goproxy.cn
export SHIPMATE_BUILDEXECD_TEMPLATE_SRC=/bin
```

`stage` 阶段构建应用镜像需要可达的 Go 模块源：`SHIPMATE_APP_BUILD_GOPROXY=https://goproxy.cn,direct`。
