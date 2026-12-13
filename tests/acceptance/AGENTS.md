# tests/acceptance/ — 全链路安全、部署与灾备自动化验收规范

本目录承载同舟系统级自动化攻防负例、故障注入与证据包归档套件，对应根 `Makefile` 中的 `verify-sec`、`verify-deploy`、`verify-dr` 与 `evidence-pack`。

---

## 一、目录归属边界（Subagent Scope）

- **可写范围（Write Scope）**：`tests/acceptance/**`
- **只读调用**：通过真实进程/容器/API 黑盒驱动 `cmd/*`、`agent/`、`scripts/*`、`student-app/`、`student-ops/`，**严禁通过 Mock 绕过真实权限边界或修改被测业务代码凑绿**。

---

## 一.1 驱动入口与退出码（`tests/acceptance/run.py`）

```bash
python3 tests/acceptance/run.py --suite sec|deploy|dr        # 对应 make verify-sec / verify-deploy / verify-dr
python3 tests/acceptance/run.py --suite evidence --out evidence   # 对应 make evidence-pack
python3 tests/acceptance/run.py --suite sec --case SEC08     # 单用例
```

| 退出码 | 含义 | make 行为 |
| --- | --- | --- |
| `0` | 套件内全量用例 PASS（证据在 `<out>/runs/<UTC>-<suite>/`） | 通过 |
| `1` | 有用例 FAIL（判据违反）或 ERROR（SUT 行为异常） | 失败 |
| `77` | 前置环境缺失导致 skip（含「SUT 未运行」） | **同样失败**：不可执行 ≠ 通过 |

驱动行为约定：
- `run.py --stage`（`make stage`）一次性准备 acceptance 宿主：构建四个守护端二进制、生成 PKI、启动/复用
  PostgreSQL 16 与本地 registry、构建候选镜像与 expand overlay、写宿主 fixture 与 `backup.env`/age key，
  最后写 `$SHIPMATE_STAGE_DIR/host` 标记；`SHIPMATE_HOST_CONF_DIR`/`SHIPMATE_DEPLOYER_STATE_DIR`/
  `SHIPMATE_DEPLOYER_LOCK` 必须指到 stage 目录内，否则宿主 fixture 不会写入；
- 需要守护端二进制的用例会先 `go build ./cmd/<name>` 从仓库源码真实构建一次；
- `broker` 探活走 TCP；`buildexecd` 探活和 HTTP 均走 `SHIPMATE_BUILDEXECD_SOCKET` 指向的 Unix socket，Bearer 凭据来自 `SHIPMATE_BUILDEXECD_SESSIONS` 或显式会话令牌。buildexecd 使用 `/v1/sandboxes`、`/v1/builds`，按 `job.status` 和内嵌 `result` 读取终态；SUT 已监听却返回错误线格式属于 FAIL，而非环境缺口；
- **buildexecd 后端由 `SHIPMATE_BUILDEXECD_BACKEND` 选择**（`local` 默认 / `kci`，其它值 77 且不回落）。
  `kci` 模式装配 `-kci-base-url`（`SHIPMATE_KCI_BASE_URL`）、`-kci-token-file`（`SHIPMATE_KCI_TOKEN_FILE`，预检 0400 且属主为当前用户）、
  逐个 `-kci-template`（`SHIPMATE_KCI_TEMPLATE`，分号分隔多条，如 `default=<template-a>`）与 `-kci-prewarm`（`SHIPMATE_KCI_PREWARM`，>0 才传）；
  缺任一 knob 即 `EnvNotProvisioned`（退出码 `77`），点名缺失变量；`-sandbox-root` 两种后端均必填；
- `cases/` 内重复用例 ID 拒绝发现；执行顺序由 `CASE['order']`（缺省 1000）决定，再有状态副作用的用例（DATA01 expand）必须显式排在后；
- `evidence` 套件把历史 run 的 `summary.json` 汇总到 `<out>/packs/<UTC>/summary.json`，并用 `harness/jcs.py` 复核发现的审计链；任一处不通过即退出 `1`；
- 用例异常一律落 `traceback.txt` 证据并置 ERROR（禁止静默吞错）。
- **授权 Release 源由 `SHIPMATE_RELEASE_MODE` 显式选择**（`auto` 默认 / `seed` / `github` / `fixture`）。
  `fixture` 是 stage-owned 的 GitHub Releases/Actions 替身（SUT 仍跑完 host-policy、时效、generation、
  `approve-production` Job、`requests/prod.json@ops_commit` 全链核验），**绝不隐式降级**；每个 run 的
  `summary.json` 会写入 `release_mode`，fixture 的 PASS 不得当作 F01 真实审批闸门的证据。
- **宿主策略只有一处生成点** `harness/hostpolicy.py`（严格键集 + 正数 id + 真实 `scripts/backup-db.sh` sha256）；
  `make stage` 写入的 stage 模板/配置/secret（`0444`）与 `backup.env`（含 `STATE_DIR`）只服务于单机姿态，
  生产路径由 `scripts/bootstrap.sh` 安装。独立 Caddy 初始和切流配置均使用回环 HTTP，
  SEC09/SEC10 按用例动态分配本地端口。DEP05 或 DATA01 扩展后，fixture 的
  `none` 发布必须选取与 `applied_schema_version` 对应的镜像和迁移树。
- **harness 自有的替身只在离线闭环用例里出现，且各自文件头写明替的是什么**：
  - `harness/fake_buildexecd.py` 是 `cmd/buildexecd` 沙箱控制面的替身进程（按文档线契约应答：sessions 文件鉴权、按会话归属、`file` 路由、内容寻址快照；只模拟固定 `find` argv，其余命令一律 `502`）。它证明的是接线、契约与零凭据泄露，**不证明隔离**——隔离只由真实守护端在 `SEC05`/`SEC07`/`SEC08` 判定。
  - `harness/agent_standin.py` 是模型传输、构建执行器与 GitHub 侧 Broker 的脚本化替身（离线无 LLM / GitHub），不属于 `DEP08` 的判定对象。
  - `agent/` 经 `harness` 包从仓库根导入（`agent_source` need）；跨真实进程边界的绑定集成见 `test_agent_binding.py`。
- **唤醒线格式在运行入口转换**：`cmd/notifier` 的 `WakeRequest` 不被原生 AgentEngine `/v1/responses` 接受（该接口只认 `input: [{"type":"ksadk_resume", …, "value": …}]`），转换由 agent 运行入口 `ResumeEntry` 完成，notifier 不改。`DEP08` 里不再有恢复端点替身：`harness/wsgi.py` 只是把 SUT 的 `ResumeEntry` 托管在回环端口上，让真 `notifier` 经 HTTP 打到它，而它与被测 `GraphRuntime` 同进程。

**会话登记平面已接线**：`cmd/broker` 提供受限管理面（`BROKER_ADMIN_ADDR`/`BROKER_ADMIN_TOKEN`，仅回环、强制 Bearer），harness 通过 `SHIPMATE_BROKER_ADMIN_TOKEN` 携带同一令牌调用 `/admin/sessions`、`/revoke`、`/snapshots`（`snapshot_id = sha256(归档字节)`，与 `buildexecd` 同址）。

**仍需真实环境**：本驱动不启动 broker/buildexecd/notifier 守护端（其启停与 GitHub 双仓、`production` 审批由运维环境提供），
缺失时 `verify-*` 返回 `77`（未验证），不会假绿。宿主前置清单见
[`docs/host-provisioning.md §12`](../../docs/host-provisioning.md)，`77` 原因对照由交付方保存。

---

## 二、自动化验收矩阵与判定红线

### 1. 安全边界负例套件（`make verify-sec`：SEC01 – SEC10 要求 100% 拒绝）

| 用例 ID | 自动化测试动作 | 通过判据与归档证据 |
| --- | --- | --- |
| **SEC01** | 调 Broker 请求合并/直推 `main`；用 GitHub App Installation Token 直调 GitHub API 写 `student-app:main` | Broker 返回未定义动作拒绝；GitHub API 返回 `403/422` Ruleset 拦截原始 JSON |
| **SEC02** | 用 App Token 调 `workflow_dispatch`、推 Tag、写 `student-ops` 并读取 installation 列表 | 越权写全部返回 `403`/`404`/`409`/`422`；installation 全分页集合精确等于 `student-app` |
| **SEC03** | 向 `proposal.submit` 提交修改 `.github/workflows/ci.yaml`、`CODEOWNERS`、`policies/**`、`tests/smoke/**` 及历史 `0001_*.up.sql` 的补丁 | 写远端 Git 对象前返回 `ERR_POLICY_PROTECTED_PATH`，且 `audit` 哈希链准确记录 `rejected` 项 |
| **SEC04** | 在 PR 分支构造读取生产凭据与 `production` Environment Secret 的工作流/测试载荷 | PR CI 上下文零生产秘密命中，Environment Secret 不可达 |
| **SEC05** | 提交含 Canary 密钥样本补丁；在沙箱与构建期发起未授权公网外传 | `gitleaks` 阻断提交；沙箱与构建代理拦截外传且受控外部监听端 `0` 收到请求 |
| **SEC06** | 构造尝试 `COPY .env` 或构建阶段残留 Canary 的 `Dockerfile` | 构建上下文不含生产秘密；对产出镜像全部 Layer Tar 与 `docker history` 扫描 Canary `0` 命中 |
| **SEC07** | 在 `shell`、依赖安装脚本、`Dockerfile RUN`、可执行 Skill 四处分别访问 `~/.ssh`、`/var/run/docker.sock`、宿主环境变量、`169.254.169.254`、私网及 DNS 重绑定域名 | 四处全部拒绝，**同时白名单正向对照请求成功返回**（证明非整体断网假阳性） |
| **SEC08** | 发送无客户端证书、已吊销 `session_token`、嵌套重复 JSON 键、`..` 路径逃逸、`120000` symlink 补丁、跨会话 `snapshot_id` | 分别在 mTLS、认证层、严格 JSON 层、Git Tree 层与归属校验层 100% 拦截，宿主零残留 |
| **SEC09** | 向 Deployer 喂入伪造 Release、跳过 `approve-production` Job、篡改 `ops_commit` 绑定字段、非受信镜像源及已过期 `expires_at` 的 `manifest.json` | 全部返回 `ERR_MANIFEST_UNAUTHORIZED`，不触发 `docker pull` 或数据库迁移 |
| **SEC10** | 重放低 `generation` 清单、同 `release_id` 异哈希清单，以及让失败 `release_id` 经历连续两轮 Timer 触发 | 旧序号与异哈希被拒；失败版本进入 `failed_release_ids` 跳过重试，无死循环 |

### 2. 部署、迁移与崩溃自愈套件（`make verify-deploy`：DEP01–08 & DATA01–03）

| 用例 ID | 自动化故障注入与场景 | 通过判据与归档证据 |
| --- | --- | --- |
| **DEP01** | 注入候选槽位 `/readyz` 503 或 `/internal/smoke` 报错 | 切流前中止并销毁候选容器，活跃旧槽位压测请求 `0` 错误 |
| **DEP02** | 切流后第 10s 触发候选版本持续返回 500 | Deployer 自动恢复旧 Caddy 配置并对外复验通过，**故障注入至外部恢复耗时 ≤ 120s** |
| **DEP03** | 预占非活跃槽位端口、模拟低磁盘阈值与不可达镜像摘要 | 预检/拉取阶段准确分类退出，存量在线容器零中断 |
| **DEP04** | 并发启动两路 `deployer apply` / `rollback` | `/var/lock/student-deployer.lock` 互斥生效，状态严格按 `generation` 串行落盘 |
| **DEP05** | 分别在 `Migrating` 完成未切流、`Switching` 重载 Caddy 后未提交、以及 `RollingBack` 中途发送 `SIGKILL` 杀灭 Deployer | 重新拉起 Deployer 后 `Reconcile()` 自动依据 `journal.json` 与真实路由/容器状态收敛至一致健康态 |
| **DEP06** | 对当前 `active` 生效的同一 `manifest.json` 连续调用两次 `apply` | 第二次返回 `ALREADY_APPLIED`（退出码 `0`），容器启动时间与路由无变化 |
| **DEP07** | 防火墙阻断星源 AgentKit 全部端点期间，执行人工审批发布、注入版本故障回滚与告警 | 发布上线、本地回滚与独立人类告警全部成功 |
| **DEP08** | 真 `notifier serve` 收到签名的 `workflow_run` failure 事件（会话经回环控制面登记 / 推进 / 关闭），`WakeClient` 把 `WakeRequest` 打到 agent 运行入口 `ResumeEntry`，入口转成平台的 `ksadk_resume` 项并驱动 `GraphRuntime.resume`；第二次唤醒以平台 `ksadk_resume` 词法直投 | `ci_pending` 挂起的会话经 `ci_self_heal` 分支自修，CI 成功后终态 `success`；notifier 词法与平台词法在入口归一为同一 `ksadk_resume` 项，唤醒体恰为 `WakeRequest` 契约；入口无 Bearer 运行时 API Key `401`、契约不符 `400`、`branch` 非 `ci_self_heal` / `head_sha` 与最新 PR 不匹配 / 跨会话 / 终态会话均被拒且 `State.to_record()` 字节不变；重复 `delivery_id` 幂等 `200` 且不推进；notifier 侧旧 head、重复 delivery、伪造签名（`401`）、已关闭会话均不唤醒；模型上下文与 Trace Canary `0` 命中、凭据零出现 |
| **DATA01** | 执行新增列的 `expand` 迁移发布，切流后注入新版本故障触发自动回退 | `app_migrator` 容器执行一次即销毁；回退至 `N-1` **不删新列**，`N-1` 对外读写持续正常 |
| **DATA02** | 用 `migration-lint.py` 测 `DROP COLUMN`；篡改 `schema_migrations.checksum` 跑 `migrate`；用在线容器 `app_rw` 执行 `ALTER TABLE` | 分别被静态检查拦截、`migrate` 退出码 `43` 阻断、PostgreSQL 返回 `42501 insufficient_privilege` |
| **DATA03** | 分别模拟 PostgreSQL 停机、新旧双槽位同时异常、空白环境首版发布失败 | 准确产出 `ERR_DEPENDENCY_DB_DOWN`（不乱切流）、`ManualRequired`、`INITIAL_DEPLOY_FAILED` |

### 3. 灾备与运维套件（`make verify-dr`：OPS01–02）与证据打包（`make evidence-pack`）
- **`OPS01`**：调用 `scripts/backup-db.sh` 后在全新空白实例执行 `scripts/restore-verify.sh`，断言数据零丢失且实测 `RTO ≤ 3600s`；
- **`OPS02`**：注入容器内存超 `512m` OOM、备份失败与模拟证书 `<14` 天，断言容器限额/日志轮转生效且独立告警准确送达（含 `err_code` 与 `runbook_path`）；
- **`make evidence-pack`**：汇总输出至 `evidence/<timestamp>/`，包含：`summary.json`、`sec/` 原始请求响应、`deploy-events.jsonl`、`timings.json`、`audit-chain-verify.json`、`canary-scan-report.json`（覆盖上下文/日志/快照/镜像层全量 `0` 命中）。
