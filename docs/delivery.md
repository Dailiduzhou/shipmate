# 交付说明

本文件是交付时的总入口：交付了什么、验收结论怎么读、怎么从零复现、还剩哪些风险。
细节见 [`acceptance-report.md`](acceptance-report.md)（验收结论与证据边界）、
[`kci-runtime-contract.md`](kci-runtime-contract.md)（KCI 后端契约）、
[`host-provisioning.md`](host-provisioning.md)（宿主红线）。

## 一、交付范围

Agent-in-the-Loop 容器化持续交付系统，单台 Linux 云主机自持全部角色：

```
GitHub 双仓（student-app 应用 / student-ops 运维）
  -> broker（GitHub App 铸造安装令牌、校验发布请求）
  -> buildexecd（沙箱内构建、候选镜像、审计日志）
  -> deployer（五项核验、备份门禁、迁移、候选槽、观察窗、切流）
  -> notifier（告警与唤醒 agent）
  -> Caddy 蓝绿路由 + PostgreSQL 16
```

两种沙箱后端均已实现并验收：本地 `local`（独立 UID + namespaces + 白名单 egress 代理）与
KCI 云沙箱 `kci`（反向 agent 长轮询通道）。

## 二、交付物

| 位置 | 内容 |
| --- | --- |
| 仓库 `github.com/Dailiduzhou/shipmate`（`main`） | 全部源码、单测、验收用例、文档、镜像构建脚本 |
| `docs/` | 交付说明（本文）、验收报告、宿主搭建红线、KCI 后端契约、文档索引 |
| `tests/acceptance/` | 22 套 PRD 矩阵用例 + DEP08 唤醒闭环（封版后补充）+ harness + 自测 |
| `internal/sandbox/kci_live_test.go` | KCI 后端真机判据（SEC07 五类目标 + 正向对照） |
| `tools/agentkit-probe/` | AgentEngine 运行时探针镜像（A2 唤醒与内容上报实测用） |
| `tools/langgraph-probe/` | LangGraph 运行时镜像（checkpoint 累积与状态原文实测用） |
| 仓库 `evidence/summaries/` | 22 套用例摘要 + DEP08（KCI 与本地各 44 checks）+ F10 异地恢复计时（含应用 Smoke）+ F04 构建链 run 记录 + 平台能力探测结果，`.gitignore` 反忽略保留 |
| 交付证据包（不入库，单独传输） | 完整 run 目录、控制台日志、生产探针日志、事故存档、内部材料（约 39M tar.gz，附 SHA256） |
| 生产主机 `/opt/student-app`、`/var/lib/student-deployer`、`/etc/student-app` | 运行态、状态机、secrets |

`evidence/` 整体被 `.gitignore` 排除，只有 `evidence/summaries/**` 反忽略入库，仓库里不留其它运行产物。

## 三、验收结论

### 本地 sandbox 后端（封版 2026-12-02）

```
22 套用例 / 246 条 checks        全 PASS（SEC01-10、DEP01-07、DATA01-03、OPS01-02；
                                 244 为 12-02 口径，SEC07 于 12-10 重跑后为 25 条）
阶段六 20 轮真实获批发布         20/20 一次上线（判据 ≥19/20，隔离改造后重跑）
阶段七 空白 Ubuntu 复现          成立（证据产生于隔离改造之前，见风险第 9 条）
生产                              readyz 200、active_generation=80、active_slot=green
```

### KCI 沙箱后端（2026-12-09）

```
DEP01-08 + DATA01-03             11 套 / 134 checks 全 PASS（回归复跑同样 11/11）
DEP07 通道断连                   回退 8.6s，独立通道送达含回退标识与 runbook
SEC07（PRD 五类目标）            全拒 + 正向对照通，真机 71s（`SHIPMATE_SEC07_ALLOW_URL` 指向桥 healthz）
F03 沙箱隔离                     本地后端 SEC07 真机 25 checks（宿主绝对路径、/dev 节点、
                                 元数据、私网、白名单正对照；2026-12-10 重跑，原始 run 与 wire 记录
                                 已归档 `evidence/summaries/sec07-20261210T005744Z-sec/`）
                                 审计链（92 条含 seq/prev_hash，本地复验 ok=true）已归档
                                 `evidence/summaries/f03-audit-20261210/`；平台 Trace 当次现场未归档
A2 唤醒                          平台网关原样透传 resume/branch/reason/event（自建镜像运行时节）
F02 上下文                       平台 Langfuse 保存 input/output 原文（自建镜像运行时节）；
                                 平台会话接口 ListSessionMessages 可读回会话消息原文
session 并发                     40 并发全 200；同 session 10 并发 1s
```

### 范围限定（重要）

A2 / F02 的 PASS 是在**自建镜像运行时**（`tools/agentkit-probe`）上取得的，用来隔离「平台能力」与
「框架实现选择」：平台网关确实透传恢复字段，平台侧确实能存上下文原文。交付时实际使用的托管 Harness
（Codex）自身既不支持断点恢复、也不上报模型输入输出，在它上面这两项依然是 77。
换句话说：**平台具备能力，换框架才拿得到内容**，结论不能推广成「托管 Harness 上已验证」。

### 门禁层缺口（与用例矩阵分开记）

PRD 9.1/9.2 的 22 套用例全 PASS（2026-12-02 口径 244 条 checks；SEC07 于 12-10 重跑后为 25 条，合计 246）；十道硬门禁中 F04 与 F10 已于 2026-12-09 补齐：

```
F04  无特权构建    PASS。internal/builder/buildkit_live_test.go 在 Linux 宿主真跑：
                 OCI 层预置 -> rootlesskit --net=none 启动 buildkitd -> 构建候选归档 ->
                 docker load -> 契约黑盒（migrate/hardening/livez/readyz/version/smoke/SIGTERM）
                 两次独立运行分别约 110.6s 与 113.6s，其中 113.6s 那次的 run 记录已入库
                 （`evidence/summaries/f04-buildkit-live-run-record.txt`），另一次只有观测记录未归档；
                 build 失败与 contract 失败两类分类正确；
                 job 目录、runDir、容器、候选镜像、buildkitd 进程均零残留；
                 基础镜像本机既有时不删除、只记日志（共享宿主上不假定镜像可删）
F10  异地备份恢复  PASS。备份经 age 加密上传对象存储，空白 PG16 从对象存储恢复，
                 RTO 5s / RPO 37130s（判据 3600s / 86400s；RPO 基准时刻由 BACKUP_TAKEN_AT 显式传入），
                 行数与迁移版本逐项断言通过，应用容器 /livez /readyz /version 与
                 /internal/smoke 全过（app_smoke=pass、t_smoke_seconds=1），
                 篡改期望 SHA256 的负向用例 exit 1 并打印期望/实际两个值；
                 正向的镜像引用、备份时刻、对象存储路径形态（存储与桶名已脱敏）与 PG 版本都记在
                 `evidence/summaries/f10-remote-restore-20261210.json`
```

因此当前口径是：**PRD 用例矩阵全 PASS；十道门禁十项全部给出 PASS 结论**——
其中 7 项（F02 F03 F04 F06 F07 F09 F10）在仓库内有可复查产物，F01 / F05 / F08 为结论级 PASS
（原始归档已随验证机临时目录丢失，见残留风险 12、13）。

F02 门禁判据（mTLS 拒握手、401/403/400、审计 Fail-Closed、零认证材料外泄）由可复跑测试覆盖：
`tests/acceptance/f02_test.go`、`cmd/broker/main_test.go` 的 mTLS 用例，`make self-check` 每次都会跑。
另有两份**能力取证**（不是门禁判据）：平台会话接口能读回模型上下文原文与用量
（`evidence/summaries/f02-platform-session-context-20261210.json`），以及平台 Langfuse 在运行时上报后
完整保存 input/output 原文（`evidence/summaries/f02-langfuse-live-20261211.json`，用当前项目密钥实测）；Langfuse 面板内容按项目隔离，
跨项目不可读（残留风险第 10 条）。

未验证项除托管 checkpoint 快照外，还有三处已在残留风险登记：
F03 的审计链与平台 Trace 产物未归档（风险 15）、session 并发上限未测到（风险 16）、
F10 恢复实例与生产同机（风险 3）。

### 发布源口径

仓库内 22 份 `summary.json` 的 `release_mode` 均为 `fixture`（stage 自带 GitHub 发布源替身），
**不能当作真实审批闸门的证据**；真实审批链的证据只有阶段六的 20 轮发布与 F01（后者的归档已丢失，
见残留风险 12）。

### 未验证项

```
Checkpoint 导出   77
原因   平台断点恢复仅支持 LangGraph / LangChain / DeepAgent / ADK，且必须用
       AgentEngine CLI 部署（agentengine.yaml 声明 framework）；控制台创建自定义镜像
       不提供框架选项，CLI 又需要 IAM AK/SK，而验收账号是子账户
补齐   需要平台提供托管 checkpoint（此前记录的「子账户拿不到 IAM AK/SK」已不成立：
       2026-12-10 起有一把可用的子账户 AK/SK，控制面动作探测即用它完成）。**在本账号与当前 API 版本下未观察到**相关能力：
       控制面 `DescribeAgentCheckpoints` / `ListCheckpoints` / `ResumeAgent` 等动作一律返回
       「action 或版本不合法」，运行日志显示会话状态落在容器本地（SQLite）；平台自带托管运行时
       用的是 `dsh-native` 而非 LangGraph。这不等于平台绝对没有该能力（也可能是权限或版本差异），
       探测脚本见 `tools/agentengine-probe/probe.sh`，输出见
`evidence/summaries/agentengine-capability-probe-20261210.json`。运行时侧 checkpoint 累积与状态原文可读
       已由 `tools/langgraph-probe` 实测
```

## 四、怎么复现

### 离线门禁（不需要 docker 与云主机，10 分钟内）

```bash
git clone https://github.com/Dailiduzhou/shipmate.git && cd shipmate
make self-check          # go test -race + 全部 Python 单测 + 脚本自检
```

「离线」指不需要真实 GitHub App、镜像仓库与云主机；仓库没有 vendor 目录，首次执行
`go test -mod=readonly` 与 `go -C student-app`（`student-app/go.mod` 带 toolchain 指令）会拉模块与
toolchain，之后可断网重复。

### 全套验收（需要真宿主）

```bash
# 1. 宿主前提（守护账号、secrets、stage 目录、PKI、本地 registry）
bash scripts/preflight.sh
bash scripts/bootstrap.sh --dry-run

# 2. 一次性 staging
make stage

# 3. 分组跑（每组跑完看 summary.json 与 run 目录）
make verify-sec verify-deploy verify-dr evidence-pack
# 或单套：python3 -B tests/acceptance/run.py --suite deploy --case DEP07 --out evidence

# 4. 退出码语义：0 全过 / 1 有失败 / 77 前置缺失（门禁按未验证处理，不当通过）
```

### KCI 后端

```bash
# 宿主侧环境变量（名字以 tests/acceptance/harness/config.py 为准）
export SHIPMATE_BUILDEXECD_BACKEND=kci
export SHIPMATE_KCI_BASE_URL=http://<bridge-host>:8080          # 桥地址，不是平台控制面
export SHIPMATE_KCI_TOKEN_FILE=/etc/kci-bridge/kci-token   # 0400
export SHIPMATE_KCI_TEMPLATE='kci=allow1,allow2'      # 模板名=允许出网列表，分号分隔多模板
export SHIPMATE_KCI_EGRESS_POLICY=allowed-by-design   # 默认 denied 会把设计内回连判成违规

# buildexecd：KCI 专有 flag 三个 + 两个后端共用的 -sandbox-root（缺任一项直接启动失败，
# 见 cmd/buildexecd/sandbox.go）
buildexecd -sandbox-backend kci \
           -sandbox-root /var/lib/buildexecd/sandbox \
           -kci-base-url http://<bridge-host>:8080 \
           -kci-token-file /etc/kci-bridge/kci-token \
           -kci-template 'kci=allow1,allow2' \
           -kci-egress-policy allowed-by-design
```

`allowed-by-design` 必须显式给，默认 `denied` 会把设计内回连误判成违规。桥的部署与变量见 [`kci-runtime-contract.md`](kci-runtime-contract.md)。

复跑前注意四条环境前提（宿主 fixture 必须落在 stage 目录内、重建验收库走 `Stage._ensure_database`、
运行时 `PATH` 要有 Go、注意宿主内存余量），否则整套会变成 77 或 ERROR。

### F04 真机构建链（env-gated）

```bash
# 前提：Linux 宿主；PATH 上有 rootlesskit/buildkitd/buildctl/docker；
#       另需 /usr/local/bin/buildctl、/usr/bin/docker 这两个绝对路径可用（测试内硬编码），
#       以及 python3 与 bash（构建期包装脚本使用）。
# 身份：用专用非 root 账号运行。以 root 运行时 rootlesskit 常因缺少 subuid 段而
#       报 "no subuid ranges found"，测试会直接失败而不是跳过。
# 源码：SOURCE 需含 vendor 与 .dockerignore；仓库不带 vendor，先执行
#       `go -C student-app mod vendor`（需要网络）。
export SHIPMATE_BUILDKIT_LIVE=1
export SHIPMATE_BUILDKIT_LIVE_ROOT=/var/tmp/f04-work        # 工作目录（首次会拉基础镜像）
export SHIPMATE_BUILDKIT_LIVE_SOURCE=/path/to/student-app   # 含 vendor 的源码树
# PG 引用必须是 postgres:16 且钉 digest：契约库密码探针只在该组合下执行，
# 换成其他 tag 会静默跳过该探针。
export SHIPMATE_BUILDKIT_LIVE_PG_REF=<registry>/postgres:16@sha256:...
export SHIPMATE_BUILDKIT_LIVE_GOLANG_REF=1.27.4-alpine       # 可选，默认即此值
go test -count=1 -timeout 45m -run TestBuildkitLiveF04 -v ./internal/builder/
```

不设这些变量时该测试跳过并打印缺什么，不会在无宿主环境里假绿。同一 `ROOT` 不能并发跑两次
（两次运行会互相清理 buildkit 状态目录）。

### AgentEngine 运行时探针（A2/F02）

```bash
cd tools/agentkit-probe && ./build-and-push.sh v3   # 需要 KCR 登录态
# 控制台建 Agent：镜像 = 你推的 tag（实测记录用的是 v2），公网访问
# 打点：POST https://<agent-endpoint>/invocations
#        Header: Authorization: Bearer ak-...
#        带 resume/branch/event 就是 A2 现场；Langfuse 里看 input/output 就是 F02 现场
```

## 五、运行值班

```
健康     GET /readyz（内部与外部都应为 200）、GET /version（app_id/source_sha/build_id）
状态     /var/lib/student-deployer/state.json 的 active_generation / active_slot / manual_required
告警     notifier 独立通道；DEP07 已验证通道断连时仍能送达并带 runbook
备份     scripts/backup-db.sh + age 加密；scripts/restore-verify.sh 做 read-back 校验（RTO/RPO 已验）
回滚     deployer 观察窗内自动回退（DEP02 实测 8.5s）；人工回滚走 ops 仓 requests 重放
```

## 六、凭据交接与轮换

仓库与文档里不出现明文；宿主侧凭据在 `/etc/student-app/secrets/`（0400）与
`/etc/kci-bridge/bridge.env`（0600）。以下凭据在验收过程中经过聊天通道，**建议全部轮换**：

```
KCI API Key、BRIDGE_TOKEN、AGENT_TOKEN、KCR 口令、验收 PG 口令、AgentEngine API Key、
Langfuse 探针项目的 pk/sk（曾以明文进过公开仓库；2026-12-09 已重建，旧 key 实测返回 401）
```

轮换后按顺序验证：`bash scripts/preflight.sh` -> `make self-check` -> 单套无害用例（DEP06 或 SEC07）。

## 七、残留风险（不掩盖）

1. **Checkpoint 导出未验**（见第三节）。
2. **KCI 后端不能断言「任意公网出站全拒」**：反向后端必须回连桥，按 PRD FR-04 豁免；
   SEC07 只判五类具体目标。若需彻底断网，需平台提供受控出口。
3. **单一宿主、单一网络**：生产、构建、沙箱、验收同机，无第三方干净环境复核。
4. **阶段六无重复性区间**：改造前后各一轮（19/20、20/20）。
5. **沙箱并发上限**：本地后端 8，长跑会撞容量；`ReapStale` 已缓解，并新增回收计数与
   `GET /v1/sandboxes/stats` 只读端点（触发/成功/拒绝/最近销毁数），但尚无长期采集与告警。
6. **外部依赖**：用例依赖 GitHub / GHCR，抖动与缺陷需人工归因。
7. **异地备份的首次运行跳过了应用 Smoke**：首轮以 `--skip-app-smoke` 执行（本地 registry 镜像当时无
   digest）；后续用带 digest 的镜像重跑，应用容器 `livez`/`readyz`/`version`/`internal/smoke`
   全过（`evidence/summaries/f10-remote-restore-20261210.json` 的 `app_smoke=pass`，
   镜像引用记在该文件的 `positive_app_image` 字段）。
8. **平台观测面板**：「Trace 分析」页签数据源未接通（Langfuse 有数据），已报工单；
   不影响 F02 结论，该结论取的是平台会话接口（Langfuse 是自建运行时侧的佐证）。
9. **阶段七是推理不是实测**：空白 Ubuntu 复现发生在隔离改造之前，未在改造后复跑；
   依据是改造只动验收侧前缀/端口/admin，生产默认值经单测与生产快照比对未变。
10. **F02 真实段已 PASS，但 Langfuse 面板内容仍不可读**：平台会话接口
    （`CreateSession` / `RunAgent` / `ListSessionMessages` / `GetSession`）能读回会话消息原文与用量；
    观测面板按项目隔离，跨项目读取无效，控制台项目密钥仍需人工获取。
    该项不影响 F02 判据，但排查历史 trace 时仍会受限。
11. **DEP08 是「唤醒闭环契约」在双后端层面的验证**：KCI 全量 run 里的 44 条，以及 2026-12-10
    补跑的本地后端 `dep08-local-20261209T235048Z-deploy`（44/44，`release_mode=fixture`）。
    两次都跑在 harness 的替身运行入口与脚本化替身上，**不覆盖**真实模型传输与 GitHub 侧 Broker；
    两份 44 条是同一用例的两种后端形态，不能相加成 88 条覆盖。
12. **F01 / F05 只剩结论文字**：真实 GitHub 审批与 GHCR 发布两次运行的归档都在验证机临时目录，
    已随环境清理丢失；仓库内连 run 号都没有，只有结论，无法逐条复查。
13. **F08 的外部端口扫描没有归档产物**：自举与端口扫描在隔离改造前执行，扫描输出未随证据包保存，
    当前只有结论文字；要复查需在空白实例重跑一次自举并做外部扫描。
14. **五例属后补覆盖**：`data02 / dep01 / dep06 / sec09 / sec10` 在 2026-12-01 之后才纳入验收矩阵。
15. **平台 Trace 没有归档产物**：审计链（92 条）与 SEC07 原始 run 已归档；平台侧 Trace 是当次
    控制台现场，控制面没有导出动作，仓库内只有描述。F03 的审计链部分已可复查。
16. **session 并发上限未测到**：40 个不同 session 并发全 200，未压到拒绝点，平台也未给配额数字。
17. **探针镜像曾把 Langfuse key 写进 Dockerfile**（相关提交已从公开历史中移除）：该对 key 视同已泄露，
    现版本改为构建参数注入，key 需在 Langfuse 侧删除重建。

## 八、后续可选工作

1. 平台提供托管 checkpoint 快照接口后补 Checkpoint 导出（子账户 AK/SK 已可用，不再是阻塞）
2. 沙箱回收阈值与容量观测指标
3. 验收侧 Caddy 生命周期自动化（现为按需启动）
4. 阶段六补第二轮重复采样，给出重复性区间
5. 平台侧「Trace 分析」面板数据源修复后的复验（工单跟踪）
