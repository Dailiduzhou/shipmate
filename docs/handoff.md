# 同舟（Shipmate）实现进度 Handoff

> 基线快照：2026-11-26 · `main` / `f04d752` · 当时工作树干净 · `make self-check` 退出码 `0`
> 关联文档：[`implementation.md`](../implementation.md) · [`PRD.md`](../PRD.md) · [`AGENTS.md`](../AGENTS.md)

---

## 评审修复更新

- App/Ops 固定可信工作流、候选 Artifact 和审批 Job 的名称；Deployer 从鉴权的 Release Asset API 读私有清单，重定向时不携带令牌。
- WAL 收敛失败停止派发，只为已生效或已隔离版本缓存 ETag；BuildKit 经 RootlessKit 无网运行，导出归档经 `docker load` 后再跑隔离探针。
- `student-alerts.timer` 消费 Deployer outbox；Broker 保留失败构建的脱敏诊断。
- 验收 harness 对齐 Unix socket 和 `/v1` 契约。未评审草稿保留在 `tests/acceptance/drafts/`，不计入已实现用例。
- F01–F10 仍需真实环境执行。下文第一至四节中的提交和测试计数描述原交接基线。

## 一、一句话状态

**代码层（阶段一～四的功能实现）已完成并通过全量离线门禁；真实环境门禁（F01–F10）与自动化验收用例（SEC08–10 / DEP / DATA / OPS）尚未执行。** 下一步是环境侧验收，而不是继续堆功能。

---

## 二、仓库基线

| 项 | 值 |
| --- | --- |
| 分支 / HEAD | `main` / `f04d752` |
| 本轮新增提交 | `c6fbf1a` foundation+deployer、`88c73af` broker、`e20a73e` buildexecd、`f04d752` notifier |
| 工作树 | 干净（无未提交/未跟踪文件） |
| 代码规模 | Go 19 个包 / ~37.4k 行；Python ~10.5k 行 |
| 离线测试 | Go 368 个 `Test*`、Python 80 个 `test_*`，全部通过 |
| 离线门禁 | `make self-check` → `0`（含 `bootstrap.sh --dry-run`） |
| 验收套件 | `cases/` 仅 `SEC01–SEC07`；`deploy`/`dr` 套件无 case 模块，`run.py` 按契约返回 `77`（未验证，非通过） |

---

## 三、阶段映射（对照 `implementation.md` §三）

| 阶段 | 代码实现 | 真实环境门禁 |
| --- | --- | --- |
| 一 薄链路 PoC（F01–F05） | ✅ foundation / student-app / broker mTLS+四动作 / buildexecd 无特权构建 / Caddy 双端口 | ❌ 未跑（需真实 GitHub 双仓、KCI、docker 宿主） |
| 二 端到端最小闭环 | ✅ analyzer / graph 骨架 / sandbox.build / proposal.submit / student-ops 审批流水线 / deployer 首次蓝绿 | ❌ 未跑 |
| 三 迁移 + CI 自修 + 自动回滚（F06） | ✅ expand 迁移、`migration-lint.py`、N/N−1 兼容脚本、notifier 自修唤醒、备份门禁、观察窗口、≤120s 回滚 | ❌ 未跑 |
| 四 崩溃恢复 / 自举 / 灾备（F07–F10） | ✅ WAL + `Reconcile()`、`bootstrap.sh`、`backup-db.sh`、`restore-verify.sh`、旁路告警、Outbox、孤儿回收 | ❌ 未跑（`SIGKILL` 收敛、空白主机、RTO 均需真机） |
| 五 攻防负例固化 | ⚠️ SEC01–07 已固化；SEC08–10、DEP01–07、DATA01–03、OPS01–02 未写 case | ❌ |
| 六 连续 20 次样本 | ❌ | ❌ |
| 七 空白环境复现 | ❌ | ❌ |

---

## 四、模块状态矩阵

| 模块 | 状态 | 主要落点 |
| --- | --- | --- |
| `foundation`（schema/redact/audit/events） | ✅ 本轮收紧 | `internal/schema/schemas.go`：deployer.state 字段绑定 `$defs`、host-policy `propertyNames/maxProperties`、`utc_timestamp` 强制 `Z`；`internal/events/events.go` 校验 `release_id`；`internal/audit` UTC 校验 + 哈希链 KAT；`internal/redact` 单次 RLock |
| `broker` | ✅ 本轮补齐四动作 | `cmd/broker/mcp/handler.go`（四工具 + 预算 + 审计动作名）、`cmd/broker/buildexec.go`（unix 客户端）、`internal/gitops/ci.go`（Actions 读取器）、`cmd/broker/README.md`（错误码表） |
| `sandbox-builder` | ✅ 本轮收口 | `cmd/buildexecd/sandbox.go`（`/v1/sandboxes` create/exec/snapshot/destroy）、`__sbx-child` 分发、共享 `SnapshotStore`、启动+周期回收+快照保留期；`internal/builder/stages.go` 容器配额与 `docker inspect` 加固实测 |
| `deployer` | ✅ 本轮修事件流 | `internal/statemachine/events.go` 委托 `internal/events.Writer`：`failed→failure`、`skipped/info→success`+前缀、主机级事件 `release_id=host`、timings 切 per-release |
| `notifier` | ✅ 本轮加固 | CLI 空子命令 `exit 2`、`control.listen` 回环硬校验（`exit 4`）、重复四元组确定性选主、`main_test.go`/镜像一致性测试 |
| `agent`（graph/adapters/skills/analyzer） | ⚠️ 按 `agent/AGENTS.md §2.1` 保持**离线骨架** | 端口以 Protocol 注入；未 import `langgraph`/`ksadk`；真实平台绑定属后续 |
| `student-app` | ✅ | 三子命令 + 退出码 41–44、三探针 + `/internal/smoke`、SIGTERM 排空、多阶段 scratch 镜像、三阶段 CI |
| `student-ops` | ✅ | `release.yaml`（审批 → 候选反查 → manifest）、宿主模板、`host-policy.json`、runbooks 全码覆盖（由 `internal/events` 测试强制） |
| `infra-scripts` | ✅ | `bootstrap.sh`（含 `--dry-run`、三权分立 PG）、`github-setup.py`、`migration-lint.py`、`backup-db.sh`、`restore-verify.sh` |
| `acceptance` | ⚠️ 仅 SEC01–07 | `tests/acceptance/run.py` 四 suite 入口就绪，`deploy`/`dr` 无 case |

---

## 五、接手必须知道的契约与边界

1. **四动作面**：`repo.read`、`proposal.submit`、`sandbox.build`、`ci.read`。`tools/list` 仅列出已装配的动作（`NewHandler` 只装 `repo.read`，生产用 `NewHandlerWithActions`）。
2. **先审计后副作用**：所有动作 `AppendIntent → 副作用 → AppendResult`，失败 `AppendRejected`；账本不可用一律 `503 ERR_AUDIT_UNAVAILABLE`。`rejected` 行必须带真实动作名。
3. **会话与配额**：会话身份只来自 mTLS + `session_token`；`sandbox.build` 每会话 6 次，**在调用 buildexecd 之前扣减**，失败不退还；跨会话 `snapshot_id` 403。
4. **buildexecd 双面共用一条信任面**：`BROKER_BUILDEXECD_SESSIONS` 与 buildexecd `-sessions` 必须指向同一份 `{session_id: token}` 文件；broker 侧 `ADDR`/`SESSIONS` 只配其一即启动失败。
5. **构建硬不变量**：`rootlesskit --net=none` 隔离 BuildKit，导出归档后才导入 Docker；候选容器 `--user 10001:10001 --read-only --tmpfs /tmp:noexec,nosuid,nodev --cap-drop ALL --security-opt no-new-privileges --init`，三类容器均带 `--memory 512m --memory-swap 512m --cpus 1.0 --pids-limit 128`；探针前用 `docker inspect` 实测，任一不符 `ERR_BUILD_CONTRACT_FAILED`。
6. **事件流**：`deploy-events.jsonl` 仅 `success|failure`；`skipped/info` 映射为 success 并加 `"[skipped] "`/`"[info] "` 前缀；成功行的原始 `err_code` 移入 message；无 release 的主机级事件用 `release_id="host"`；`timings.json` 为 per-release `TimingsDoc`。
7. **deployer 状态文件**：`state.json`/`journal.json` 必须能被收紧后的 `internal/schema` 严格解码（空值合法，非空值必须匹配 `release_id`/`image_digest_ref`/`sha256_hex`）。

---

## 六、已知缺口（按优先级）

1. **真实环境验收（F01–F10）全部未执行**。需要：真实 GitHub 双仓 + Ruleset、`production` Environment 审批、KCI/构建节点、docker 宿主、云主机。
2. **验收用例缺口**：`SEC08–10`、`DEP01–07`、`DATA01–03`、`OPS01–02` 尚无 `cases/*.py`，对应 `make verify-deploy`/`verify-dr` 会返回 `77`。
3. **验收接线已做离线契约校验，未在宿主验证**：harness 使用 Unix socket、真实 `/v1` 路由、生产启动参数和默认 `student-app` preset。尚需 Linux/Docker 宿主验证真实调用；草稿重复用例不参与发现。
4. **受控正向代理（预下载阶段）未实现**：目前只有 `internal/builder/netpolicy.go` 的拨号阻断与 `RestrictedTransport`，编译期 BuildKit 运行在 RootlessKit 无网命名空间。默认 App Dockerfile 引用外部 frontend、基础镜像和 Go 模块；当前未自动向每作业 BuildKit 预置这些输入，Docker 守护端已有镜像不等同于 BuildKit 的离线缓存。AGENTS §三.1 的「白名单包源 GET/HEAD 代理」尚缺端点与预下载阶段。
5. **KCI 后端未装配**：`internal/sandbox/kci.go` 已实现，但 `cmd/buildexecd` 只装配 `local`（`-sandbox-backend` 非 `local` 直接启动失败），KCI 接缝留给受信调度器。
6. **agent 模块不是可运行编排**：按规范是离线骨架，真实 KSADK/LangGraph 绑定与 KCI 沙箱接入未做。
7. **`AtomicWriteFile` 存在多份副本**（audit/statemachine/sandbox/notifier），当前按「底层包禁止内部依赖」豁免，未收敛。

---

## 七、下一步建议（按顺序）

1. **验证实际 harness 接线**（第 6 节第 3 项），评审和补齐 `SEC08–10 / DEP / DATA / OPS` 用例；未完成的验收不计为通过。
2. **阶段一/二真机验收**：`github-setup.py` 建双仓与 Ruleset → 跑 F01/F02/F05；构建节点跑 F03/F04；宿主跑 `make dev-up && make smoke`。
3. **阶段三**：`make verify-deploy`（DEP01–07、DATA01–03）+ 观察窗口回滚计时。
4. **阶段四**：`SIGKILL` 收敛（F07）、`bootstrap.sh` 空白机（F08）、断 AgentKit（F09）、`restore-verify.sh` RTO（F10）。
5. **可选功能补全**：受控正向代理 + 预下载阶段（第 6 节第 4 项）、KCI 后端接线。

---

## 八、常用命令

```bash
make self-check                     # 离线门禁（不需要真实 GitHub/docker/云主机）
go test -race -count=1 ./...        # Go 全量
python3 -B -m unittest discover -s agent/analyzer -p 'test_*.py'

make dev-up && make smoke && make dev-down    # 本地 student-app 闭环
make verify-sec / verify-deploy / verify-dr    # 需真实环境；环境缺失返回 77
make evidence-pack                             # 汇总 evidence/（需已有 run）
```

退出码约定：`run.py` `0` 全过 / `1` 失败 / `77` 未验证（环境缺失）。**看到 77 不等于通过。**

---

## 九、本轮过程记录（工具侧）

- 多个 `kscc-*` subagent 出现**任务路由错乱**（收到与本轮无关的任务，甚至凭空要求新增组件）和 **TPM 429**；出现过一次越界写 `internal/schema`（已回滚）与一次半成品 `agent/**`（已回滚，测试曾失败）。
- 处理方式：只读侦察结果作为输入；凡 subagent 空转/失败的部分（broker 四动作接线、deployer 事件流、buildexecd 第二轮、`ci.read`）由协调方直接实现并跑测试。
- 结论：该工具链可用于**窄而明确**的只读侦察或小步写任务；跨模块大任务需要协调方兜底。
