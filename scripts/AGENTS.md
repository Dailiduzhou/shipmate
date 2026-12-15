# scripts/ — 主机自举、门禁配置、SQL 静态检查与异地灾备脚本规范

本目录包含基础设施初始化、GitHub 仓库门禁自动化、SQL Expand-Only 静态检查器及数据库加密备份恢复脚本。

---

## 一、目录归属边界（Subagent Scope）

- **可写范围（Write Scope）**：`scripts/**`
- **契约对齐**：秘密目录权限与容器网络对齐 [`student-ops/AGENTS.md`](../student-ops/AGENTS.md)；SQL 拦截规则与 [`cmd/broker/AGENTS.md`](../cmd/broker/AGENTS.md) 保持一致
- **编码基线**：所有 `.sh` 脚本头部固定 `set -euo pipefail` 并具备重复执行幂等性；Python 脚本使用确定性标准库/锁定依赖，**严禁调用大模型或打印秘密原文**。

---

## 二、脚本规格

### 1. `scripts/bootstrap.sh`（生产/测试云主机一键自举）
- **运行模式**：支持 `--dry-run`（仅执行预检与变更计划打印，零磁盘/网络写入副作用，供 `make self-check` 调用）与正式幂等执行（适配 Ubuntu 22.04 / 24.04 LTS）。
- `--profile postgres-app|web-stateless`、`--mode team|solo` 默认 `postgres-app`、`team`，非法值退出 2。首次生成宿主策略时，任一非默认值会同时写入 `app_profile` 和 `approval_mode`。已有策略由管理员维护。无状态模式跳过 PostgreSQL、数据库秘密、备份脚本及其定时器。
- `--with-controlplane` 在 `/opt/shipmate-rt` 安装启动脚本、生成本机 mTLS 与 Agent 接入文件，并安装两个 systemd 单元。`--app-repo owner/name` 默认仓库名 `student-app`，`--preset name` 默认随档位取 `student-app` 或 `web-generic`。将 `broker`、`buildexecd` 放入 `bin/` 后重跑以设置能力，补齐 `/etc/student-app/broker.env` 和令牌文件。PostgreSQL 模式还需核对 `buildexecd.env` 中的迁移摘要与版本。配置就绪后执行 `systemctl enable --now shipmate-buildexecd.service shipmate-broker.service`。
- BuildExecutor 通过 systemd `LoadCredential` 读取会话池，启动时加载 `buildexecd/*-oci.json` 和 `*-preload.json`（后者须为 buildexecd 可读的 0600 文件）。默认出口允许 `docker.m.daocloud.io`，其他受信源在 `/etc/student-app/buildexecd.env` 用空格分隔的 `EGRESS_ALLOW_HOSTS` 追加。
- **执行流水线**：
  1. **系统预检**：校验 OS 版本、CPU/RAM/磁盘/Inode 余量、系统时钟同步（偏差 `> 30s` 自动触发 `chrony`/`systemd-timesyncd` 校准）；
  2. **网络与镜像源治理**：检测并修复云主机 `systemd-resolved` DNS stub 解析异常；对中国大陆云环境安全合并（保留已有键值，不粗暴覆盖）`/etc/docker/daemon.json` 镜像源配置，并以 `15s` 超时实测 GitHub API 与容器镜像源连通性；
  3. **组件安装**：幂等安装 Docker Engine、Docker Compose v2、`age` 与 Caddy `2.8+`；
  4. **目录与三权分立数据库初始化**：
     - 创建 `/opt/student-app/templates`、`/opt/student-app/scripts`、`/etc/student-app/{config,profile.conf,host-policy.json,backup.env}`、`/var/lib/{student-deployer,student-backup}`；`profile.conf` 落 `tls_mode=http` + `cors_mode=open` 与空的 `external_url`/`cors_origins`，`host-policy.json` 落零值脚手架（`"0"` ID 与空清单），在管理员固化前 Deployer 一律 Fail-Closed；
     - 创建 `/etc/student-app/secrets`（固定 `0700 root:root`），生成密码学随机密码并落盘：`db_app_password`（`0400 10001:10001`）、`db_migrator_password`（`0400 10001:10001`）、`db_backup_password`（`0400 root:root`）；
     - 创建无公网端口映射的内部网络 `student-app-db` 与 PostgreSQL 16 容器，幂等初始化三类账号：`app_rw`（仅业务表 `SELECT, INSERT, UPDATE, DELETE`，显式 `REVOKE CREATE ON SCHEMA public`，每次自举清理迁移账本权限和旧的默认授权，业务表按迁移逐表授权）、`app_migrator`（目标 Schema DDL 与 `schema_migrations` 权限）、`app_backup`（`pg_read_all_data` 只读备份权限）；
  4.1 **Agent 运行时输入**（自托管部署位，不新增数据库与角色）：创建 `/var/lib/student-agent-runtime`（`0700 10001:10001`）与 `/etc/student-app/agent-runtime/`；生成运行时 API Key `agent_runtime_api_key`（`0400 10001:10001`，notifier 的 `agent_engine.auth_token` 取同一文件）；模型 API Key `agent_model_api_key` 只建空占位（`0400 10001:10001`），由管理员填入；向 buildexecd `-sessions` 文件 `bx-sessions.json` 预置 `20` 条密码学随机会话令牌（`0400 10001:10001`，已存在即保持，绝不轮换）；首次安装 `agent-runtime.env`，之后由管理员维护。Broker 接入文件 `broker-ca.pem`、`broker-client-cert.pem`、`broker-client-key.pem`、`broker-admin-token`（`0400 10001:10001`）默认由管理员预置在同一目录，启用 `--with-controlplane` 时自动安装。
  5. **守护与防火墙核验**：注册启用 `student-deployer.timer`（30–60s）、`student-backup.timer`（每日定时）与 `student-alerts.timer`（30s，调用 `notifier drain-deployer`）；安装并启用 `student-agent-runtime.service`（以 `SHIPMATE_AGENT_IMAGE` 指定的镜像运行 Agent 运行时；镜像引用未就绪时只安装不启用；启用后须确认服务保持运行，观察期间没有发生自动重启，否则自举以失败退出）；预置管理员提供的 `/etc/student-app/deployer.env`（私有仓读取令牌）、`notifier.json` 与可选 `notifier.env`（通过 systemd 注入通道配置）；核查 `ufw`/`iptables` 及 `DOCKER-USER` 链，确保外部仅暴露 `80`、`443` 与受限管理 `SSH`，数据库与 `:18080/:18081` 严禁公网可达。

### 1.1 `scripts/generate-oci-spec.py`（BuildExecutor 镜像清单）
- Python 3.11+ 标准库。以 `--reference python --image python@sha256:<64位小写十六进制摘要> --out python-oci.json` 生成 `-oci-image` 输入。单段仓库名自动补 `library/`，仅显式 `--allow-tag` 接受标签。校验清单摘要并按平台解析索引，输出固定摘要的清单、配置和各层 URL。
- `--mirror` 默认 `https://docker.m.daocloud.io`，`--platform` 默认 `linux/amd64`，`--timeout` 默认 30 秒。`--out -` 输出到 stdout，文件以 0644 原子替换。`--self-test` 全程离线。

### 2. `scripts/github-setup.py`（双仓门禁一键配置与套餐预检）
- **`--mode team`（默认）前置硬预检**：调用 GitHub API 实测目标账号/组织在 `student-ops` 仓是否支持配置 `Environment required reviewers` 与 `prevent_self_review`；若套餐或权限不支持（如个人免费私有仓），**立即显式报错非零退出，严禁静默降级为无审批发布**。
- **team 幂等配置**：配置 `student-app` 与 `student-ops` 的 `main` 分支 Ruleset（禁直推、禁强推、禁删除、强制 PR 状态检查通过、新提交自动使旧 Review 失效、`CODEOWNERS` 审查强制生效）、`student-app` 全 Tag 禁建 Ruleset，以及 `student-ops` 的 `production` Environment 独立审批人列表。
- **`--mode solo`** 输出 `MODE[solo]` 提示，拒绝 `--approver`（退出 2），跳过 CODEOWNERS 和 production Environment 预检与配置。双仓 main 要求 PR、0 票、推送后旧评审失效，保留禁删除、禁强推、严格 CI（应用仓默认 `pr-checks`，运维仓按 `--ops-status-check` 指定）、应用仓全 Tag 禁建和运维仓 manifest 发布。仓库模式与宿主 `approval_mode` 需分别配置。

### 3. `scripts/migration-lint.py`（SQL 追加性与 Expand-Only 静态门禁）
- 输入基准分支 `migrations/` 目录与候选分支 `migrations/` 目录，退出码 `0` 为合规，非零退出输出结构化违例定位：
  1. **历史不可变**：基准分支已存在的任何 `.up.sql` 文件被删除、重命名或字节内容发生改变，立即阻断；
  2. **序号连续与命名规范**：新增文件必须匹配 `^\d{4}_[a-z0-9_]+\.up\.sql$`，且版本号紧接基准最高版本连续递增；
  3. **破坏性 SQL 拦截**：屏蔽注释与字面量后，阻断独立 `DROP` 语句、`ALTER TABLE` 的顶层 `DROP` 子动作（含省略 `COLUMN`）、`TRUNCATE`、`ALTER TABLE ... RENAME`、改列类型，以及同一列定义中含 `ADD COLUMN` + `NOT NULL` 但无 `DEFAULT` 的语句。

### 4. `scripts/backup-db.sh` & `scripts/restore-verify.sh`（加密备份与空白恢复计时）
- **`backup-db.sh`**：使用 `app_backup` 只读账号运行 `pg_dump --format=custom --no-owner --no-acl`，流式经 `age` 公钥加密生成 `.dump.age`，校验非空后上传至异地对象存储（保留 7–14 天），并在本地 `/var/lib/student-deployer/last-backup.json` 原子更新备份成功时间戳与 SHA256（供 Deployer 发布前 `expand` 门禁核验）；失败立即调用 `cmd/notifier` 发送独立告警。
- **`restore-verify.sh`**：在隔离空白测试实例拉取最新 `.dump.age`，用受控恢复私钥解密导入全新 PostgreSQL 16 实例，恢复库只创建同名无登录角色，Smoke 使用独立临时口令和业务表授权。自动校验 `schema_migrations` 最高版本、表行数完整性并拉起只读应用容器跑通读写 Smoke，输出实测 `RPO` 与 `RTO` 计时 JSON（验收红线：**RPO ≤ 24h，RTO ≤ 60min**）。
- **`lib/common.sh`**：`backup-db.sh` 与主机侧脚本共用的 `sm_*` 助手（UTC 日志、`sm_fatal` 非零退出、原子写、SQL 字面量/JSON 转义、对象存储 rclone 后端、`age` 加解密流、`sm_send_alert` 告警出口），仅被 `.` 引入，不单独执行。

---

## 四、模块必测验收项

- **门禁与验收用例**：`make self-check`（默认及无状态控制面两种 `bootstrap.sh --dry-run` + `generate-oci-spec.py --self-test` + `migration-lint.py` 全套正负例夹具 + `github-setup.py --self-test`）、`F01`（真实双仓 Ruleset 与 team 的 `production` 独立审批）、`F08`（干净 Ubuntu 主机自举与端口扫描）、`F10` & `OPS01`（空白实例加密恢复实测 RTO ≤ 60min）、`DATA02`。
