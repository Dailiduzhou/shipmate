# templates/ — 宿主安装固定模板

本目录模板由基础设施管理员安装至生产主机 `/opt/student-app/templates/`（`0444 root:root`，
随目录 `0555`）。Deployer 按槽位场景引用，**远端 `manifest.json` 严禁内联覆盖任一模板结构**
——该约束由三处共同成立：`manifest` 严格 Schema `additionalProperties: false`（无 `command`
/`volumes` /`secret_path` 等执行字段）、Deployer 至 `internal/schema` 单点严格解码、以及
`cmd/deployer` 只按固定文件名读取本目录。

## 一、模板清单与输入变量

| 模板 | 消费方 | 必填变量（缺失即中止） |
| --- | --- | --- |
| `compose.slot.yaml` | Deployer 拉起蓝/绿槽位（`docker compose -f compose.slot.yaml up -d`） | `APP_IMAGE`（含 `@sha256:` 摘要）、`SLOT_PORT`（`18080` 或 `18081`）、`CONFIG_REVISION`（host-policy 允许且 `/etc/student-app/config/` 下已存在） |
| `compose.stateless.yaml` | `web-stateless` 蓝绿槽位，沿用镜像 CMD/ENTRYPOINT | `APP_IMAGE`、`SLOT_PORT`、`CONFIG_DIR`、`CONFIG_REVISION` |
| `compose.migrate.yaml` | Deployer 仅 `migration_mode == "expand"` 时 `docker compose run --rm migrator` 一次性执行并即毁 | `APP_IMAGE`、`MIGRATION_TARGET_VERSION`、`MIGRATIONS_SHA256`、`RELEASE_ID`、`CONFIG_REVISION` |
| `student-agent-runtime.service.tmpl` | `scripts/bootstrap.sh` 渲染后安装为 `/etc/systemd/system/student-agent-runtime.service`（Agent 运行时容器，镜像引用未就绪时只安装不启用；启用后自举确认服务保持运行） | `@ENV_FILE@`、`@IMAGE_FILE@`、`@STATE_DIR@`、`@SOCKET_DIR@`、`@AGENT_DIR@`、`@SECRETS_DIR@`（bootstrap 以本机固定路径渲染） |
| `agent-runtime.env.tmpl` | bootstrap 首次安装为 `/etc/student-app/agent-runtime.env`，经 `docker --env-file` 注入运行时 | 无（自托管取值固定；`OPENAI_BASE_URL` / `OPENAI_MODEL_NAME` 由管理员填写） |
| `agent-services.caddy` | 云托管部署位：管理员替换占位符后 `import` 进 `/etc/caddy/Caddyfile` | `__AGENT_SERVICES_HOST__`、`__SOCKET_DIR__` |
| `Caddyfile.tmpl` | Deployer `Switching` 阶段由 `internal/caddyctl` 渲染（Go text/template，数据契约见文件头） | `TLSMode`、`CorsMode`、`ActivePort`、`AllowedOriginPattern`（仅 `allowlist` 档，由渲染器生成）、`ServerName`（仅 `auto` 档） |

宿主 `host-policy.json` 的 `app_profile` 默认 `postgres-app`，使用 `compose.slot.yaml`。`web-stateless` 只允许 `migration_mode=none` 和 `migration_target_version=0`，无需数据库网络、密码或备份脚本。镜像须监听 8080，提供 `/readyz` 和含 `source_sha` 的 `/version`。两种模板均由 Caddy 封禁公网 `/internal` 与子路径。

独立的 `approval_mode` 默认 `team`，可显式设为 `solo`。该字段只控制审批校验，不参与模板选择。

## 二、宿主前置事实（由 `bootstrap.sh` 产出，模板直接依赖）

- 仅 `postgres-app` 需要 `/etc/student-app/secrets/` 目录 `0700 root:root`；`db_app_password` 与
  `db_migrator_password` 为 `0400 10001:10001`，`db_backup_password` 为 `0400 root:root`；
- `/etc/student-app/config/${CONFIG_REVISION}.yaml` 只读挂载为 `/run/config/app.yaml`；
- 仅 `postgres-app` 需要预建 Docker 外部网络 `student-app-db`，仅容纳应用容器与 PostgreSQL；
- 槽位回环端口默认 `127.0.0.1:18080`（blue）/ `127.0.0.1:18081`（green），公网不可达。

## 三、变更纪律

- 模板属受保护运维契约：任何变更走 PR，`team` 要求独立维护者评审，与
  [`cmd/deployer/AGENTS.md`](../../cmd/deployer/AGENTS.md)、[`student-ops/AGENTS.md`](../AGENTS.md)
  的模板块同步更新，禁止在主机上直接修改 `/opt/student-app/templates/` 内容绕过评审。
- 安装/更新动作：管理员在本仓评审合入后，于主机执行原子拷贝（临时文件 → `sync` → `rename`），
  权限固定 `0444 root:root`。
- UID 固定为 `10001:10001`。秘密路径、槽位端口与数据库网络名由宿主提供，发布清单不得覆盖。
