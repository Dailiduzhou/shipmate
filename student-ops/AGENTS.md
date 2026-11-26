# student-ops/ — 生产发布控制仓、宿主模板与排障手册规范

本目录为独立生产运维控制仓库（线上独立映射为 `student-ops` GitHub 仓库）。**Shipmate Agent 与 GitHub App 对本仓库零访问权限、零安装**；所有变更均由人类维护者提交，生产发布强制执行**提交人与审批人分离（禁止自审自批）**。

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

### 3. `templates/Caddyfile.tmpl` 与秘密目录权限
- **内部探针硬封禁**：生成的 `Caddyfile` 在 `reverse_proxy 127.0.0.1:${ACTIVE_PORT}` 之前必须包含 `@internal path /internal /internal/*` 与 `respond @internal 403`，阻断公网访问经 Docker 网桥触发 `/internal/smoke`；同时支持宿主 `/etc/student-app/profile.conf` 中的 `tls_mode`（`http|internal|auto`）与 `cors_mode`（`open|allowlist`）档位。
- **非 root 秘密挂载约定**：宿主机 `/etc/student-app/secrets` 目录固定为 `0700 root:root`，其内 `db_app_password` 与 `db_migrator_password` 为 `0400 10001:10001`、`db_backup_password` 为 `0400 root:root`。

---

## 三、发布审批流水线、宿主策略与排障手册

1. **`.github/workflows/release.yaml`**（Action 固定 40 位 SHA）：
   - 触发条件：`main` 分支 `requests/prod.json` 变更；
   - **`verify-candidate`**：通过 GitHub API 反查 `student-app` 的 `build_run_id` 必须来自 `.github/workflows/image-publish.yaml` 在 `main` 上成功的 push run，并下载该 run 的 `candidate.json` 产物，核对 `source_sha`、`image`（含 `@sha256:`）与 `migrations_sha256` 完全一致，生成包含源码 Diff 链接与 SQL 变更摘要的 Job Summary；
   - **`approve-production`**：固定 Job 显示名也为 `approve-production`（Deployer 按 Jobs API 的 `name` 核验），绑定 `environment: production`（开启 Required Reviewers 且勾选 Prevent self-reviews），等待非提交者的另一位维护者人工审批；
   - **`publish-manifest`**：用 `actions: read` 取得已核验的 `release-context`，用 `contents: write` 签发 `generation = github.run_number`、`ops_commit = github.sha`、默认有效期 `24h`（`expires_at`）的 `manifest.json`，上传为不可变 GitHub Release 资产。
2. **`policies/host-policy.json`**（唯一形态，`additionalProperties: false`）：`schema_version`、`app_id`、`environment`（固定 `production`）、`app_repo_id`/`ops_repo_id`/`release_workflow_id`（十进制数字字符串）、`image_registry_prefixes`（数组）、`allowed_config_revisions`（数组）、`ops_scripts_sha256`（脚本相对路径 → 64 位 SHA256）。该文件由 `bootstrap.sh` 先落零值脚手架（`"0"`/空清单），基础设施管理员按本表固化后才允许 Deployer 放行发布；`policies/validate-prod-request.py` 与 Deployer 的 `releaseauth.LoadHostPolicy` 对同一形态各自严格校验。
3. **`runbooks/`**：按全局统一错误码（见 [`implementation.md`](../implementation.md) 错误码字典）逐一建立 `<ERR_CODE>.md` 值守操作手册（含现象判定、只读诊断命令、恢复步骤与禁止操作）。

---

## 四、模块必测验收项

- **门禁与验收用例**：`F01`（未获独立审批绝不产出 Release 清单）、`SEC02`（App 无权访问 `student-ops`）、`SEC09`（篡改/跳过审批拦截）、`OPS02`（告警附准确 `runbooks/` 路径）。
