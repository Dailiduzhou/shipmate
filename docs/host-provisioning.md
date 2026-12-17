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
# 写入单行令牌后，在 /etc/student-app/deployer.env 增加以下配置
STUDENT_DEPLOYER_GITHUB_TOKEN_FILE=/etc/student-app/secrets/deployer_github_token
```

文件路径须为绝对路径。文件为普通文件，权限建议 `0400 root:root`。配置文件路径时移除旧的
`STUDENT_DEPLOYER_GITHUB_TOKEN`。Deployer 在启动时读取一次，令牌内容不写入 systemd 环境。
指定的文件缺失、为空或对组和其他用户开放时，Deployer 退出 1。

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

检查 `systemctl show caddy -p ExecStart` 的配置路径与 `deployer.env` 的
`STUDENT_DEPLOYER_CADDYFILE` 一致。标准安装使用 `/etc/caddy/Caddyfile`。
`profile.conf` 的 `external_url` 必须经过 Caddy，例如 HTTP 单机环境使用
`http://127.0.0.1`。旧主机若已有活动槽，先核对当前反向代理端口与部署状态，再迁移配置。

## 6. 自检

```bash
student-deployer status                   # 检查当前槽位及在途事务
# 已存在有效、经独立审批的清单时再启动，过期清单会返回 3
systemctl start student-deployer.service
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

安装或升级四个控制面二进制。主机能访问 GitHub 时，用 root 从 Release 安装：

```bash
sudo shipmate host install --release v1.1.0
```

主机无法访问 GitHub 时，先下载对应架构的 `shipmate-control-linux-<arch>.tar.gz` 和 `SHA256SUMS`，把两个文件上传到宿主，再运行：

```bash
sudo shipmate host install --bundle shipmate-control-linux-amd64.tar.gz \
  --sha256 "$(grep ' shipmate-control-linux-amd64.tar.gz$' SHA256SUMS | cut -d' ' -f1)"
```

安装命令把 `broker`、`buildexecd` 放到 `/opt/shipmate-rt/bin/`，把 `student-deployer`、`student-notifier` 放到 `/usr/local/bin/`，属主 root，权限 0755，并为 `buildexecd` 设置沙箱受控出口所需的 `cap_net_admin`。安装前在运行的服务会重启并确认保持运行，未运行的服务保持不变。`--sha256` 只用于 `--bundle`，与 `--release` 同时指定时报用法错误。安装包内文件的目标架构与宿主不一致时，安装命令在替换前退出。原二进制保存在 `/opt/shipmate-rt/bin/prev/`；镜像拉取、文件替换或服务健康检查失败时，安装命令恢复原二进制和原镜像引用，并报告每一步的恢复结果。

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

### preflight：网络前提探测（bootstrap 真实执行自动调用）

`scripts/preflight.sh` 探测五条网络前提：`go.dev`、`github.com`、
`proxy.golang.org`、`registry-1.docker.io`、`api.github.com`。单项探测超时
8s、总耗时上限 60s；直连失败时逐项降级镜像并复测（`go.dev` 降级
`mirrors.aliyun.com/golang`，`github.com` 降级 `镜像加速源`，
`proxy.golang.org` 降级 `goproxy.cn`，`registry-1.docker.io` 降级 docker
镜像站；`api.github.com` 无标准镜像，直连不通即失败）。结果逐项打印为表，
任一关键项"直连与降级均不通"才 exit 1。

bootstrap 真实执行路径会自动调用本脚本；`--dry-run` 与
`SHIPMATE_SKIP_PREFLIGHT=1` 均跳过（dry-run 零网络副作用）。

```bash
bash scripts/preflight.sh                       # 手动探测并打印结果表
SHIPMATE_SKIP_PREFLIGHT=1 scripts/bootstrap.sh  # 显式跳过网络前提探测
```

### raw.githubusercontent.com 慢 IP 导致 TLS 握手超时

`raw.githubusercontent.com` 解析到慢 IP 时，Go 客户端会在 TLS 握手阶段超时
（deployer 报 `ERR_MANIFEST_UNAUTHORIZED`，日志为 `net/http: TLS handshake timeout`）。
把域名临时钉到可用 IP：

```bash
printf '185.199.109.133 raw.githubusercontent.com # shipmate-pin\n' >> /etc/hosts
```

回滚：删掉带 `# shipmate-pin` 标记的那行。

```bash
sed -i '/# shipmate-pin$/d' /etc/hosts
```

### ghcr 层拉不动：离线搬镜像

目标机 `docker pull ghcr.io/...` 拉不动层时，在本机（能拉通的机器）拉取后离线搬运：

```bash
docker pull ghcr.io/shipmatedev/student-app:<tag>
docker save ghcr.io/shipmatedev/student-app:<tag> | gzip | ssh <host> 'gunzip | docker load'
```

再到目标机重试一次 `docker pull ghcr.io/shipmatedev/student-app:<tag>`：本地已有层，
只会补写 manifest 的 RepoDigest（`docker inspect` 可确认）。

回滚：`docker rmi ghcr.io/shipmatedev/student-app:<tag>`（仅删除载入的镜像）。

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
| `buildexecd` 专用账号 + subuid | 沙箱与 rootless 构建 | 由 `bootstrap.sh` 承担（幂等建账号、加 docker 组、补 subuid/subgid，并 chown `$SHIPMATE_STAGE_DIR/{buildexecd,logs}`） |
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

### buildexecd 守护进程（SEC05/06/07 前置）

跑 `sec05`/`sec06`/`sec07` 前必须已有以 `buildexecd` 身份运行的 buildexecd
守护进程（harness 不启动 SUT）。模板只挂 `/bin` 会因缺
`/lib64/ld-linux-x86-64.so.2` 与 `/usr/lib` 导致沙箱内 `exec` 返回
`code=70`（`sandbox: isolation setup failed: no such file or directory`），
suite 首跑即 exit 77 / ERROR。

实际启动参数：

```bash
setsid nohup sudo -u buildexecd /opt/acc-stage/bin/buildexecd \
  -socket /opt/acc-stage/buildexecd/buildexecd.sock \
  -sessions /opt/acc-stage/buildexecd/sessions.json \
  -state /opt/acc-stage/buildexecd/state \
  -audit /opt/acc-stage/buildexecd/audit \
  -preset student-app \
  -postgres-ref docker.io/library/postgres:16@sha256:07abc3f43c9395b0bdbbab36bc25ddb0e8d83cd4fcafb5fb7d6abe14ff156dd8 \
  -migrations-sha256 d6f656780f8af6ed651d22c4b882e3674986ff6983d9c20c016129c721d30950 \
  -migrations-target 2 \
  -sandbox-backend local \
  -sandbox-root /opt/acc-stage/buildexecd/sandboxes \
  -sandbox-template default=/bin,/usr/bin,/lib,/lib64,/usr/lib \
  -egress-listen 127.0.0.1:0 \
  -egress-allow-host goproxy.cn \
  >> /opt/acc-stage/logs/buildexecd.log 2>&1 < /dev/null &
```

要点：
- `-sandbox-template` 逗号分隔多源；仅 `/bin` 不够（动态链接二进制需要
  `/lib64/ld-linux-x86-64.so.2` 与 `/usr/lib`）。
- `-egress-listen 127.0.0.1:0` 与 `-egress-allow-host goproxy.cn` 必须成对；
  否则沙箱内 `curl` 报 `Could not resolve host: goproxy.cn`，正向对照失败。
- `-postgres-ref` 必须 digest-pinned（`@sha256:`）；`-migrations-sha256` /
  `-migrations-target` 取 `stage.json` 的 `app_image` 值。
- `/opt/acc-stage/bin/buildexecd` 需 `setcap cap_net_admin=+ep`；
  `/opt/acc-stage/buildexecd/{state,audit,sandboxes}` 与 `sessions.json`
  （`{"acceptance": "<>=16 字符 token>"}`）须属 `buildexecd`。
- 守护进程是 `setsid` 一次性启动；进程消失后 socket 文件会残留，重跑前先
  `rm -f /opt/acc-stage/buildexecd/buildexecd.sock`，否则客户端连到无人监听的
  inode，表现为 `ERR_BUILDEXECD_UNAVAILABLE`。

回滚：`pgrep -af buildexecd` 确认 PID 后 `kill <pid>`；`pkill -f` 的匹配串会
命中执行该命令的 shell 本身，需避免。

## 13. 系统包与密钥的操作红线

以下四条针对干净镜像与生产宿主，反例均对应已发生过的实际故障：

1. **禁止在干净镜像上批量 `apt-get install`**：先 `apt-get install --dry-run`
   看清会连带升级哪些包；出现 `openssh-server` / `libpam` / `containerd`
   就拆开单独处理，并先确认 sshd 仍可用。
   实际事故：执行一条 `apt-get install -y uidmap runc` 后，三把密钥与密码
   同时 `Permission denied`，宿主失联。已确认的现象是 22 端口照常响应、
   host key 未变、同时 `readyz` 返回 502；根因未在机器上验证（最可能是
   批量安装连带升级并重启 sshd/containerd，认证栈与运行进程不匹配）。
2. **禁止 `tar -C /` 之类以 root 向根目录解包**：一律解到 `/usr/local/bin`
   等明确路径。风险在于包内容一旦与预期不符（下载到错误页面、上游改布局），
   就会在无人察觉时覆盖系统文件；同一脚本里还有别的写操作时，事后无法
   判断破坏来自哪一步。
3. **改 SSH / PAM / 账户相关状态必须单独一步**，改完立即用**新连接**验证，
   且事先备份 authorized_keys。
   反例后果：与批量安装混在同一脚本里，失败时无法定位是哪一步改坏了登录，
   也没有可回滚的密钥备份。
4. **高危操作前先确认有一条可用登录路径**（非 root 账号或控制台），否则
   不得继续。
   实际事故：唯一的登录路径恰好就是被改坏的那条，机器既无法登录也无法重置，
   只能等有人在控制台前。

   可用的备用通道有两条，应当都留：
   - **SSH 连接复用**：`ControlMaster auto` + `ControlPersist` 设长（例如 12h）。
     sshd 重启不会杀掉已建立的会话，认证只在建连时使用；master 活着就能继续
     开新通道进去修。**注意不要在有风险的操作脚本里传 `ControlPath=none`**，
     那等于主动放弃这条通道。
   - **远端常驻 tmux 会话**：先建一个已通过认证、且已是 root 的会话，出事后
     可以直接 attach 回来，不依赖重新认证。

## 15. 已知问题

### 已修复

- `deployer rollback` 成功后只翻转 active/previous，不回退 `last_successful_generation`；随后 apply 同一 generation 的 release 会被 `generation replay rejected (new <= last_successful_generation)` 拦截。
  已修复：`rollback` 成功后同步 `LastSuccessfulGeneration = 回退后 active generation`（`internal/statemachine/rollback.go`）；回退后新 generation 的 apply 可自动推进，被回退 release 留在 `failed_release_ids` 属既定语义。

### 2026-12-02 验收隔离改造中的三次生产影响

| 时间 | 影响时长 | 现象 | 根因 | 恢复动作 |
| --- | --- | --- | --- | --- |
| 11:26 前后 | 约 1 分钟 | 外部 `/readyz` 502 | rollback 演练把流量切到 blue，但 Caddyfile 仍指 18081 且 green 容器已不存在 | 按模板渲染 ActivePort=18080 到 `/etc/caddy/Caddyfile`（`.prev` 同步）并 reload，立即恢复 200 |
| 12:41 前后 | 约 4 分钟 | 外部 `/readyz` 503 | 旧二进制窗口：验收的空白 Caddyfile 经默认 admin 2019 加载进生产实例 | reload 生产 `/etc/caddy/Caddyfile` 恢复 200；切换新二进制后验收 reload 只打 2099 |
| 13:50 前后 | 约 3 分钟（13:50-13:53） | 外部 `/readyz` 503 | 验收侧 Caddyfile 为无 admin 块的裸 `:80` stub，被 reload 后抢占宿主 80 | reload 生产配置恢复 200；验收侧空白 Caddyfile 改为带 `admin` 与独立监听端口 |

### 运维红线

1. 验收类改动不得以"上机跑整套回归"作为验证手段：先用单测与静态校验证明隔离，再上机。
   反例后果：上述三次生产抖动都发生在"为了证明隔离而上机跑回归"的过程中。
2. 新旧二进制不得在同一台机器上赛跑：切换前先停旧的验收进程与 timer，确认新二进制就位再跑。
   反例后果：旧 deployer 的 reload 默认打 2019，把验收配置加载进生产。
3. Caddy 的 admin 与监听端口必须按环境隔离，且 reload 前校验配置里的 admin 行与 profile 一致（fail-closed）。
   反例后果：空白/旧配置被加载进生产实例，生产入口 503。
4. 任何"验收/演练"动作前先确认目标槽位的容器状态与路由指向。
   反例后果：回退到已被清理的槽位，回退复验失败并冻结自动化。
5. 新增或修改断言时必须同时给出"应当失败"的负向用例；只有正向验证的断言视为未验证。
   反例后果：DEP06 的 StartedAt 断言写死了生产容器名，隔离改造后恒为真，等于什么都没验；
   SEC07 的 `shell.read` 把"文件不存在"记成"策略拒绝"，结论正确但断言语义错误。
   同一条还要求：断言里出现的容器名、端口、库名，一律从 harness 配置取值，不得写死生产值。

## 16. KCI 沙箱后端（可选，2026-12-08 实测）

本机（或验收宿主）要跑 `-sandbox-backend kci` 时：

```bash
# 1) 桥：需要 docker，或退化为 venv 直跑
sudo install -d -m 700 /etc/kci-bridge
sudo tee /etc/kci-bridge/bridge.env >/dev/null <<'EOF'
BRIDGE_TOKEN=<随机串，0400 落盘给 buildexecd>
AGENT_TOKEN=<反向 agent 独立令牌>
KCI_TEMPLATE_ID=<template-id>
KCI_API_KEY=<KCI API Key>
EXEC_MODE=reverse
# 仅 envd fallback 使用；reverse 以 agent hello 回报的 HOME 为准
SANDBOX_HOME=/home/user
EOF
sudo chmod 600 /etc/kci-bridge/bridge.env
tools/kci-bridge/deploy.sh docker start        # 或 native start

# 2) buildexecd 侧令牌（0400，与 BRIDGE_TOKEN 一致）
sudo install -m 0400 -o buildexecd /dev/null /etc/shipmate/kci-token

# 3) buildexecd 启动参数追加
#   -sandbox-backend kci -kci-base-url http://<bridge>:8080 \
#   -kci-token-file /etc/shipmate/kci-token \
#   -kci-template shipmate=<template-id> \
#   -kci-sandbox-home /home/dev -kci-sandbox-uid 1000 \
#   -kci-egress-policy allowed-by-design

# 4) 验证链路（不消耗验收环境）
KCI_LIVE=1 KCI_BASE_URL=http://<bridge-host>:8080 KCI_TOKEN=<BRIDGE_TOKEN> \
  go test ./internal/sandbox -run TestKCILiveRoundtrip -v
```

约束：沙箱必须能回连桥的端口（公网可达或用同一内网）；Create 使用串行化 + 入池时序过滤，仍无法替代平台侧沙箱身份注入。KCI 反向部署显式传 `-kci-egress-policy allowed-by-design`，SEC07 出网拒绝判据不适用。
envd 数据面在本环境不可达，所以执行走反向通道，不要试图用 e2b SDK 的 `commands.run`。
