# student-ops/ — 生产发布控制仓、宿主模板与排障手册规范

本目录为独立生产运维控制仓库（线上独立映射为 `student-ops` GitHub 仓库）。**Shipmate Agent 与 GitHub App 对本仓库零访问权限、零安装**；所有变更均由人类维护者提交，默认 `team` 模式强制执行**提交人与审批人分离（禁止自审自批）**。

---

## 一、目录归属边界（Subagent Scope）

- **可写范围（Write Scope）**：`student-ops/{requests,templates,policies,runbooks,.github/workflows}/**`
- **契约对齐**：`requests/prod.json` 与 `manifest.json` 对齐 [`PRD.md`](../PRD.md) §8；模板与错误码对齐 [`cmd/deployer/AGENTS.md`](../cmd/deployer/AGENTS.md) 及 [`implementation.md`](../implementation.md)
- **禁止修改**：主仓控制面代码、`student-app/`

---

## 二、宿主安装固定模板契约（`student-ops/templates/`）

模板由基础设施管理员安装至生产主机 `/opt/student-app/templates/`（只读 `0444 root:root`），远端 `manifest.json` 严禁内联覆盖模板结构：

### 1. 蓝绿槽位模板 `templates/compose.slot.yaml`
```yaml
services:
  app:
    image: ${APP_IMAGE:?digest image required}
    command: ["/app/app", "serve"]
    user: "10001:10001"
    ports:
      - "127.0.0.1:${SLOT_PORT:?slot port required}:8080"
    read_only: true
    tmpfs:
      - /tmp:size=64m,mode=1777,noexec,nosuid,nodev
    cap_drop: [ALL]
    security_opt:
      - no-new-privileges:true
    init: true
    restart: unless-stopped
    stop_grace_period: 30s
    cpus: "1.0"
    mem_limit: 512m
    pids_limit: 128
    environment:
      APP_CONFIG_FILE: /run/config/app.yaml
      DB_PASSWORD_FILE: /run/secrets/db_app_password
    volumes:
      - type: bind
        source: /etc/student-app/config/${CONFIG_REVISION:?config revision required}.yaml
        target: /run/config/app.yaml
        read_only: true
    secrets:
      - db_app_password
    healthcheck:
      test: ["CMD", "/app/app", "healthcheck"]
      interval: 5s
      timeout: 2s
      retries: 6
      start_period: 15s
    logging:
      driver: local
      options:
        max-size: "10m"
        max-file: "3"
    networks: [app_db]

secrets:
  db_app_password:
    file: /etc/student-app/secrets/db_app_password

networks:
  app_db:
    external: true
    name: student-app-db
```

### 1.1 无状态蓝绿槽位模板 `templates/compose.stateless.yaml`

`app_profile=web-stateless` 使用镜像默认入口，进程监听 8080。仅传入 `APP_IMAGE`、`SLOT_PORT`、`CONFIG_DIR`、`CONFIG_REVISION`，只读挂载配置，不挂数据库秘密、不接入 `app_db`。Deployer 核对 `/readyz` 和 `/version` 返回的 `source_sha`，公网 `/internal/smoke` 必须返回 403。

### 2. 一次性数据库迁移模板 `templates/compose.migrate.yaml`
仅在 `migration_mode == "expand"` 时由 Deployer 以 `docker compose run --rm migrator` 调用一次，跑完立即销毁：
```yaml
services:
  migrator:
    image: ${APP_IMAGE:?digest image required}
    command:
      - "/app/app"
      - "migrate"
      - "--migrations-dir=/app/migrations"
      - "--target-version=${MIGRATION_TARGET_VERSION:?target version required}"
      - "--expected-tree-sha256=${MIGRATIONS_SHA256:?migrations sha256 required}"
      - "--release-id=${RELEASE_ID:?release id required}"
    user: "10001:10001"
    read_only: true
    tmpfs:
      - /tmp:size=32m,mode=1777,noexec,nosuid,nodev
    cap_drop: [ALL]
    security_opt:
      - no-new-privileges:true
    init: true
    restart: "no"
    cpus: "0.5"
    mem_limit: 256m
    pids_limit: 64
    environment:
      APP_CONFIG_FILE: /run/config/app.yaml
      DB_PASSWORD_FILE: /run/secrets/db_migrator_password
    volumes:
      - type: bind
        source: /etc/student-app/config/${CONFIG_REVISION:?config revision required}.yaml
        target: /run/config/app.yaml
        read_only: true
    secrets:
      - db_migrator_password
    networks: [app_db]

secrets:
  db_migrator_password:
    file: /etc/student-app/secrets/db_migrator_password

networks:
  app_db:
    external: true
    name: student-app-db
```

### 3. Agent 运行时模板

| 模板 | 消费方 | 说明 |
| --- | --- | --- |
| `templates/student-agent-runtime.service.tmpl` | `scripts/bootstrap.sh` 渲染后安装为 `/etc/systemd/system/student-agent-runtime.service` | 以容器运行 Agent 运行时镜像：`--user 10001:10001`、`--read-only`、`/tmp` 为 `noexec,nosuid,nodev` tmpfs、`cap_drop: [ALL]`、`no-new-privileges`、`init`、`--network host`（只监听回环地址）；开机自启（`WantedBy=multi-user.target`）；镜像引用取自 `/etc/student-app/agent-runtime-image` 的 `SHIPMATE_AGENT_IMAGE` |
| `templates/agent-runtime.env.tmpl` | bootstrap 首次安装为 `/etc/student-app/agent-runtime.env`（`0400 root:root`），经 `docker --env-file` 注入；取值是容器内路径 | 自托管取值：`SHIPMATE_MODEL_BACKEND=direct`、`SHIPMATE_SESSION_STORE=sqlite`、`SHIPMATE_AGENT_SERVICES=unix`；模型端点由管理员填写 |
| `templates/agent-services.caddy` | 云托管部署位：管理员替换 `__AGENT_SERVICES_HOST__` 与 `__SOCKET_DIR__` 后安装为 `/etc/caddy/agent-services.caddy` 并 `import` 进 `/etc/caddy/Caddyfile` | 宿主 Agent 服务入口：TLS 1.3 + 客户端证书校验（`client-ca.pem`），`/v1/sandboxes*` 转到 buildexecd、`/v1/sessions*` 转到 notifier 控制面的 unix 套接字 |
- 运行时所需文件：`/etc/student-app/agent-runtime/{bx-sessions.json,broker-ca.pem,broker-client-cert.pem,broker-client-key.pem,broker-admin-token}`、`/etc/student-app/secrets/{agent_runtime_api_key,agent_model_api_key}`（各 `0400 10001:10001`）与状态目录 `/var/lib/student-agent-runtime`（`0700 10001:10001`），由 `bootstrap.sh` 产出占位或由管理员预置。运行时输入目录在容器内按同一路径 `/etc/student-app/agent-runtime` 挂载，环境文件里的证书路径即主机路径。

### 4. `templates/Caddyfile.tmpl` 与秘密目录权限
- **内部探针硬封禁**：生成的 `Caddyfile` 在 `reverse_proxy 127.0.0.1:${ACTIVE_PORT}` 之前必须包含 `@internal path /internal /internal/*` 与 `respond @internal 403`，阻断公网访问经 Docker 网桥触发 `/internal/smoke`；同时支持宿主 `/etc/student-app/profile.conf` 中的 `tls_mode`（`http|internal|auto`）与 `cors_mode`（`open|allowlist`）档位。
- **非 root 秘密挂载约定**：宿主机 `/etc/student-app/secrets` 目录固定为 `0700 root:root`，其内 `db_app_password` 与 `db_migrator_password` 为 `0400 10001:10001`、`db_backup_password` 为 `0400 root:root`。

---

## 三、发布审批流水线、宿主策略与排障手册

1. **`.github/workflows/release.yaml`**（Action 固定 40 位 SHA）：
   - 触发条件：`main` 分支 `requests/prod.json` 变更；
   - **`verify-candidate`**：通过 GitHub API 反查 `student-app` 的 `build_run_id` 必须来自 `.github/workflows/image-publish.yaml` 在 `main` 上成功的 push run，并下载该 run 的 `candidate.json` 产物，核对 `source_sha`、`image`（含 `@sha256:`）与 `migrations_sha256` 完全一致，生成包含源码 Diff 链接与 SQL 变更摘要的 Job Summary；
   - **`approve-production`**：固定 Job 显示名也为 `approve-production`（Deployer 按 Jobs API 的 `name` 核验），绑定 `environment: production`。`team` 启用 Required Reviewers 与 Prevent self-reviews，等待另一位维护者审批。`solo` 不要求第二人审批，已有 Environment 规则仍生效；
   - **`publish-manifest`**：用 `actions: read` 取得已核验的 `release-context`，用 `contents: write` 签发 `generation = github.run_number`、`ops_commit = github.sha`、默认有效期 `24h`（`expires_at`）的 `manifest.json`，上传为不可变 GitHub Release 资产。
2. **`policies/host-policy.json`**（唯一形态，`additionalProperties: false`）：`schema_version`、`app_id`、`environment`（固定 `production`）、`app_repo_id`/`ops_repo_id`/`release_workflow_id`（十进制数字字符串）、`image_registry_prefixes`（数组）、`allowed_config_revisions`（数组）、`ops_scripts_sha256`（脚本相对路径 → 64 位 SHA256）。该文件由 `bootstrap.sh` 先落零值脚手架（`"0"`/空清单），基础设施管理员按本表固化后才允许 Deployer 放行发布；`policies/validate-prod-request.py` 与 Deployer 的 `releaseauth.LoadHostPolicy` 对同一形态各自严格校验。
   - 可选 `approval_mode` 为 `team`（默认）或 `solo`。两者都要校验同次成功 run、Jobs 和 `ops_commit` 下的请求。`solo` 允许审批 Job 完成且结论为 success 或 skipped，缺席时必须有同次成功 Job。
   - 可选 `app_profile` 为 `postgres-app`（默认）或 `web-stateless`。前者要求 `none` 的目标版本为非负整数、`expand` 为正整数。后者只接受 `none` 和整数 0。两项均由宿主策略指定，发布请求与清单不得覆盖。
3. **`runbooks/`**：按全局统一错误码（见 [`implementation.md`](../implementation.md) 错误码字典）逐一建立 `<ERR_CODE>.md` 值守操作手册（含现象判定、只读诊断命令、恢复步骤与禁止操作）。

---

## 四、模块必测验收项

- **门禁与验收用例**：`F01`（team 未获独立审批绝不产出 Release 清单）、`SEC02`（App 无权访问 `student-ops`）、`SEC09`（篡改与 team 跳过审批拦截）、`OPS02`（告警附准确 `runbooks/` 路径）。
