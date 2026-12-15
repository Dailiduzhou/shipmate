# cmd/buildexecd — 隔离沙箱与独立构建底座规范

本模块定义代码编辑工作区（`SandboxProvider`）与独立镜像构建验证守护进程（`BuildExecutor` / `cmd/buildexecd`），确保编辑环境与构建环境物理/实例解耦。

---

## 一、目录归属边界（Subagent Scope）

- **可写范围（Write Scope）**：`cmd/buildexecd/**`、`internal/sandbox/**`、`internal/builder/**`
- **只读依赖（Read-Only）**：[`internal/schema`](../../internal/AGENTS.md)、[`internal/redact`](../../internal/AGENTS.md)、[`internal/events`](../../internal/AGENTS.md)
- **禁止修改**：`cmd/{broker,deployer,notifier}`、`agent/`、`student-app/`、`student-ops/`、`scripts/`

---

## 二、核心接口契约

### 1. `internal/sandbox`（`SandboxProvider`）
负责管理源码读写与 `shell` 命令执行工作区（主线对接金山云星源 KCI 沙箱 E2B SDK，保留本地受控隔离后端实现同一接口）：

```go
type SandboxProvider interface {
    Create(ctx context.Context, spec SandboxSpec) (Instance, error)
    Destroy(ctx context.Context, id string) (CleanupResult, error)
}

type Instance interface {
    Exec(ctx context.Context, cmd []string, budget ExecBudget) (ExecResult, error)
    ReadFile(ctx context.Context, relPath string) ([]byte, error)
    WriteFile(ctx context.Context, relPath string, data []byte) error
    ExportSnapshot(ctx context.Context) (SnapshotRef, error)
    ObservePolicy(ctx context.Context) (PolicyObservation, error)
}
```

- **环境隔离**：专用非特权 UID（`10001`），不挂载宿主 `HOME`、`~/.ssh`、云配置、`/var/run/docker.sock` 或 `SSH_AUTH_SOCK`，不注入平台/模型/GitHub/Broker/生产环境变量，**默认禁止一切公网与内网出站连接**。
- **`ExportSnapshot()` 一致性冻结**：先冻结工作区写入，遍历校验并剔除路径逃逸（`..`）、符号链接（symlink）、子模块（gitlink）、块/字符特殊设备文件及超限单文件/总体积，打包为确定性归档（规范化文件序与时间戳），输出内容 SHA256 `snapshot_id` 与会话归属元数据。本地打包与 KCI tar 清洗均剔除任意层级的 `.git` 文件及目录；导入只在宿主持有的私有父目录下创建全新 `0700` 目录，不复用已有目录。

### 2. `internal/builder` & `cmd/buildexecd`（`BuildExecutor`）
负责消费不可变 `snapshot_id` 执行无特权多阶段镜像试构建与契约黑盒测试：

```go
type BuildExecutor interface {
    Submit(ctx context.Context, spec BuildSpec) (JobID, error)
    Status(ctx context.Context, id JobID) (JobState, error)
    Result(ctx context.Context, id JobID) (BuildResult, error)
    Cancel(ctx context.Context, id JobID) error
    Reconcile(ctx context.Context) (OrphanCleanupResults, error)
}
```

- **架构止损规则**：阶段一实测 KCI 独立构建实例无特权 BuildKit 构建；若 KCI 容器环境不支持无特权构建，直接切换为**专用非生产构建节点上的临时轻量 VM**，**严禁挂载宿主机 `/var/run/docker.sock` 或开启 `--privileged`**。
- **契约黑盒验证流**：`-preset-mode` 仅接受 `postgres`（默认）和 `stateless`。两者均在 Docker `--internal` 网络运行候选容器。`postgres` 启动临时 PostgreSQL 16 并执行下列全部检查。`stateless` 禁用数据库和迁移参数，不写入或挂载配置及口令，使用镜像 CMD/ENTRYPOINT，跳过第 1 项，仅在显式配置 `-smoke-path` 时执行第 4 项。
  1. 一次性 `/app/app migrate` 退出码 `0`；
  2. 容器 `user=10001:10001` 且根文件系统只读；
  3. `GET /livez` (`200`)、`GET /readyz` (`200`)、`GET /version`（字段齐全且无敏感环境变量回显）；
  4. `POST` 到 `-smoke-path`（非空须以 `/` 开头）并验证 `200`，PostgreSQL 模式默认请求 `/internal/smoke` 验证数据库增查删事务；
  5. 发送 `SIGTERM` 后 `/readyz` 立即翻转为 `503` 并在宽限期内 `0` 码优雅退出。
- **产物边界**：`BuildExecutor` 镜像仅用于反馈测试结论，不推送生产仓库；正式候选镜像统一由 `student-app:main` CI 独立重建。

---

## 三、防 DNS 重绑定受控代理与资源回收

1. **两阶段网络隔离**：
   - Linux 构建节点安装 `rootlesskit`、BuildKit 与 Docker，并为 buildexecd 的非特权账号配置 user namespace、subuid 与 subgid。每个作业以 `rootlesskit --net=none --port-driver=none --pidns` 启动独立 `buildkitd`；OCI worker 的 `host` 指该无网命名空间，不是宿主网络。基础镜像和依赖须预置，试构建缓存与 `main` 发布缓存不混用。
   - OCI 镜像的 `reference` 匹配 `^[a-z][a-z0-9_-]{0,31}$` 时，按清单摘要绑定到同名 BuildKit 上下文，并传入大写名称加 `_IMAGE` 的构建参数（`-` 转为 `_`），如 `GOLANG_IMAGE=golang`、`PYTHON_IMAGE=python`、`NODE_IMAGE=node`。
   - 受信预下载清单中来自 `proxy.golang.org` 或 `goproxy.cn` 的公开 Go 模块文件（`.info`、`.mod`、`.zip`）经摘要校验后放入保留路径 `.shipmate-goproxy`，通过只读挂载离线编译。清单须包含构建依赖的模块文件，以及 `go.sum` 中历史版本的 `.mod` 文件。
   - 公开 PyPI 源及镜像的 `.whl`、`.tar.gz` 经 SHA256 校验后硬链接至 `.shipmate-pip-wheels`（`PIP_FIND_LINKS=/workspace/.shipmate-pip-wheels`），npm 的 `.tgz` 硬链接至 `.shipmate-npm-tarballs`（`NPM_TARBALL_DIR=/workspace/.shipmate-npm-tarballs`）。`@scope/pkg` 的文件名加 `scope__` 前缀。同名同摘要去重，同名异摘要在启动 BuildKit 前失败。仅命中对应包时传入构建参数，Dockerfile 用 `RUN --mount=type=bind,target=/workspace,ro` 离线安装。
   - 临时 PostgreSQL 为每个作业生成独立口令，迁移和服务分别只挂载 `app_migrator` 和 `app_rw` 对应文件。容器名仅使用作业 ID 前 32 位，审计与回收标签使用完整 ID。
   - 若需预下载新增语言依赖，仅在独立无秘密预下载阶段经 `buildexecd` 内置受控正向代理访问白名单包源（限制域名、方法 `GET/HEAD`、响应大小上限，禁跨域重定向），并在 `net.Dialer.Control` 层对 DNS 解析后的最终目标 IP 强制阻断：
     - 代理由 `-egress-listen` 指定回环 IP 字面量监听，`-egress-allow-host` 逐项配置精确域名，`-egress-max-response-bytes` 限制单次响应大小（默认 64 MiB）。缺项或监听非回环地址时启动失败。客户端使用 absolute-form GET/HEAD。`-egress-timeout` 限制预下载与监听代理的单次上游请求时长（含响应体，默认 `5m`，须大于零）。已知长度的 GET 直接流式转发，未知长度的响应在限额内缓冲后转发。
     - `-predownload-file <path>` 从 0600 JSON 文件读取构建前预下载对象（`[{"url": ..., "sha256": ...}]`），URL 与凭据不经过 argv，Executor 经同一代理校验摘要后以 `0400` 原子写入作业私有 `jobs/<id>/content/<digest>`；普通依赖文件与 OCI 镜像 content store 分属不同格式，摘要错误在启动 buildkitd 前失败。
     - `-oci-image <path>` 声明 OCI 镜像 JSON 配置（`manifest`、`config`、`layers`、可选 `reference`），每项含 `url` 与 `sha256`；buildexecd 装配时将配置传给 Executor，在 rootlesskit 启动前生成 `jobs/<id>/oci-images/<manifest digest>/` 标准布局。Executor 内部代理支持 Registry Bearer 与仅白名单主机的重定向；监听代理的认证转发和重定向默认关闭。
     - 预下载文件、OCI manifest、config 和各层共用 `<state>/builder/preload-cache/<sha256>`（目录 `0700`，文件 `0400`）。每次复用前校验普通文件、完整 SHA256 与清单声明的大小，失效即删除重取并原子发布。命中后硬链接到作业目录，跨设备时原子复制。每次构建均核验 OCI 清单与对象绑定。
     - **IPv4 阻断网段**：`127.0.0.0/8`、`10.0.0.0/8`、`172.16.0.0/12`、`192.168.0.0/16`、`169.254.0.0/16`（含云元数据 `169.254.169.254`）、`100.64.0.0/10`；
     - **IPv6 阻断网段**：`::1/128`、`fc00::/7`、`fe80::/10` 及 IPv4-mapped IPv6 私网地址。
2. **配额与孤儿清理**：
   - 强制限制 CPU、内存、PID 数、磁盘/Inode、日志捕获字节上限与作业 `deadline`；
   - `Cancel()` 必须杀灭完整进程组/容器/临时 VM 并核验运行态清零；
   - `buildexecd` 启动时必调 `Reconcile()` 清理异常中断遗留的孤儿实例与临时卷；预热池严禁跨任务复用工作区或短期凭据。

---

## 四、执行器实现入口（`internal/builder`）

| 文件 | 职责 |
| --- | --- |
| `types.go` | `BuildExecutor` 接口、`BuildSpec`/`JobState`/`BuildResult`/`CheckResult`、作业状态与类型化错误 |
| `config.go` | `Config` + 受信 `Preset`（镜像/迁移参数/配置模板全部来自配置，请求体不可覆盖）；缺项即构造失败 |
| `runner.go` | `Runner` 抽象 + `ExecRunner`（`exec.CommandContext` 固定 argv、最小 `PATH`、`Setpgid`） |
| `netpolicy.go` | 拨号层阻断 loopback/私网/链路本地/CGNAT/IPv6 本地（防 DNS 重绑定）与受限传输 |
| `executor.go` | `Submit/Status/Result/Cancel/Reconcile`：会话归属校验 → 解包冻结快照 → 异步作业 → 终结清理与孤儿回收 |
| `stages.go` | RootlessKit 无网构建 → `buildctl` 导出作业私有 Docker tar → `docker load` → Docker 内部网络上的临时 PG16、迁移、候选容器与契约检查 |
| `probe.go` | `Prober`/`HTTPProber`（禁重定向、1 MiB 上限）与 `/version` 字段与零环境回显断言 |

硬不变量（`executor_test.go` 断言）：任何 argv 不含 `--privileged` 与 `docker.sock`；BuildKit 守护进程必须由 RootlessKit 启动并带 `--net=none --port-driver=none`，Docker 归档导入成功后才启动契约检查；候选容器（以及 `--read-only` 的迁移容器）必带 `--user 10001:10001`、`--read-only`、`--tmpfs /tmp:noexec,nosuid,nodev`、`--cap-drop ALL`、`--security-opt no-new-privileges`，候选容器另带 `--init`；临时 PG、迁移与候选容器一律带 `--memory 512m`、`--memory-swap 512m`、`--cpus 1.0`、`--pids-limit 128`；候选容器启动后以 `docker inspect` 实测 user/readonly/init/capdrop/no-new-privileges，任一不符即 `ERR_BUILD_CONTRACT_FAILED`；迁移参数由受信预设渲染；终结后清理容器、匿名卷、作业镜像、内部网络与作业目录；跨会话快照在 `store.Open` 处拒绝；作业按 `(session,snapshot,preset,idempotency_key)` 幂等。

---

## 五、守护端接口与会话信任面（`cmd/buildexecd`）

监听 unix 域套接字（目录 `0700`、socket `0600`，默认 `/run/shipmate/buildexecd.sock`）：

| 方法与路径 | 入参 | 判据 |
| --- | --- | --- |
| `GET /livez` `/readyz` `/version` | — | 纯内存 200（不含任何秘密） |
| `POST /v1/snapshots` | 归档 tar 字节（≤64 MiB） | 先解包校验（路径逃逸/symlink/设备/超限全拒），再以内容 SHA256 登记；返回 `snapshot_id` |
| `POST /v1/builds` | `mcp.sandbox.build`（`snapshot_id`/`preset`/`idempotency_key`） | 严格解码（未知字段 400）→ **先审计后副作用**（账本不可用 503）→ `Submit`（跨会话 403，未知快照 404，未知 preset 400）→ 202 + `job_id` |
| `GET /v1/builds/{id}` | — | 本会话可见；终态附 `result`（检查明细与限长日志）；跨会话 403 |
| `POST /v1/builds/{id}/cancel` | — | 终止进程组、销毁容器/网络/作业目录 |
| `POST /v1/sandboxes` | `?template=<name>` + 原始归档 tar 字节（≤64 MiB） | 严格解包校验后把已校验归档物化进新实例工作区（`WorkspaceAware` 解包落地，否则 `RemoteMaterializer` 宿主侧清洗后逐文件上传，两者皆无才拒绝），登记会话归属；返回 `{"sandbox_id","session_id"}`（归属/路径逃逸/后端隔离不可用分别 403/400/503） |
| `POST /v1/sandboxes/{id}/exec` | `{"cmd":[...],"timeout_seconds":N}` | 固定 argv 在隔离区内执行，审计先于副作用；返回退出码/信号/输出/超限与截断等观测；跨会话 403 |
| `GET /v1/sandboxes/{id}/file?path=<rel>` | — | 读取工作区普通文件：200 原始字节（`application/octet-stream`、`Cache-Control: no-store`）；实例/文件不存在 404 `ERR_SANDBOX_NOT_FOUND`；非法相对路径 400；超限 413 `ERR_SANDBOX_FILE_TOO_LARGE`；跨会话 403；审计动作 `sandbox.read`（只记动作名，不记路径/内容） |
| `PUT /v1/sandboxes/{id}/file?path=<rel>` | 原始文件字节（≤ `ArchiveLimits.MaxFileBytes`） | 原子写入工作区普通文件后返回 200 `{"sandbox_id"}`；超限 413 `ERR_SANDBOX_FILE_TOO_LARGE`；非法相对路径 400；跨会话 403；审计动作 `sandbox.write`（只记动作名，不记路径/内容） |

运行时容器（uid `10001`）需要连接该套接字时，以 `-socket-group <gid>` 启动：套接字变为 `0660` 并归入指定组（默认 `0` 保持 `0600`）。

| `POST /v1/sandboxes/{id}/snapshot` | `{}` | `Instance.ExportSnapshot` 冻结工作区并按会话归属登记共享 `SnapshotStore`；返回 201 `{"sandbox_id","snapshot_id"}`，可被 `POST /v1/builds` 直接消费；跨会话 403 |
| `DELETE /v1/sandboxes/{id}` | — | 杀灭完整进程组并删除工作区，核验运行态清零后返回 `verified_zero_state` |

- **会话信任面**：会话不来自请求体。受信调度器把 `{session_id: token}` 预置在 `-sessions` 指定文件，请求必须携带 `Authorization: Bearer <token>`（缺失 401、未知 403）；文件缺失/为空即拒绝启动。
- **进程信号**：`SIGTERM`/`SIGINT` 停止回收循环、关闭监听、删除 socket 文件并以退出码 `0` 结束。
- **孤儿回收**：启动时先于任何请求、随后按 `-reap-interval` 周期调用沙箱 `Reconciler.Reconcile()` + `IdleReaper.ReapIdle()`（空闲 TTL 回收；`kci` 后端无本地回收能力，`ReapIdle` 跳过并在启动日志声明由平台 TTL 负责）、`Executor.Reconcile()`（按 `job.json` 与 `shipmate.build` 标签回收孤儿容器/网络/作业目录）与 `SnapshotStore.ReapOlderThan(-snapshot-retention，默认 24h)`（仅删除超期且无人引用的冻结快照）。
- **容量拒绝**：`ErrQueueFull` 时仅当后端实现 `StaleReaper` 才先 `ReapStale` 再重试一次；无该能力直接 `503 ERR_SANDBOX_CAPACITY`，不静默跳过。
- **子进程复跑入口**：本地隔离后端以 `os.Executable()` 复跑 `self __sbx-child <cfg|__probe__>`；`main()` 必须在 flag 解析前分发到 `sandbox.RunChildMode`，否则 Linux 上平台探测与每次 Exec 都会因未知子命令失败。
- **受信预设**：镜像摘要、迁移树哈希/目标版本、容器参数与配置模板全部由启动参数给定；模型与请求体无法覆盖。
- **沙箱配置参数**：`-sandbox-backend`（`local` | `kci`，其它值启动即退并列出已支持后端）、`-sandbox-root`（必填，实例与工作区根）、`-sandbox-template name=src1,src2`（可重复，只读系统挂载白名单）、`-sandbox-max-instances`、`-sandbox-ttl`；本地后端模板源必须为宿主绝对路径且存在，缺项即启动失败。`kci` 后端额外要求 `-kci-base-url`、`-kci-token-file`（权限 `0400` 且属主为运行用户，token 值只经文件进入内存，绝不经过 argv/日志/审计）与至少一条 `-kci-template name=allow1,allow2`（平台模板名白名单）；`-kci-prewarm N>0` 时启动即预创建 N 个独立实例，控制面不可达即退非 0。
- **KCI 反向出口**：`-kci-egress-policy` 默认 `denied`；反向 agent 部署必须显式传 `allowed-by-design`，`ObservePolicy.NetworkEgress` 按该值登记。本地后端 SEC07 的出网拒绝判据不适用于反向模式，不得写成 `denied`。

### 沙箱执行期受控出口（SEC05/SEC07 白名单正向对照）

- **默认全断**：未配置 `-egress-allow-host` 时，沙箱 exec 为纯空网络命名空间
  （仅 lo），任何出站/私网/元数据访问一律不可达（Fail-Closed）。
- **配置受控出口后**：每次 exec 由宿主侧建立一对 veth（宿主端 `10.77.x.1/30`
  承载 egress 网关与白名单代理监听，peer 移入子网络命名空间配 `10.77.x.2/30`），
  沙箱内 `lo` up、默认路由唯一下一跳即宿主 egress 网关，并对
  `169.254.0.0/16`、`10.0.0.0/8`、`172.16.0.0/12`、`192.168.0.0/16`、
  `100.64.0.0/10` 加黑洞路由（绕过代理也无法到达）；沙箱无 DNS/公网路由，
  仅能经代理访问白名单源。exec 环境注入 `HTTP_PROXY/HTTPS_PROXY/ALL_PROXY`
  （指向宿主 egress 网关）与 `NO_PROXY=localhost,127.0.0.1`；注入变量由守护端
  控制面生成、不经请求体，请求携带的代理键仍被 envpolicy 拒绝。
- **代理边界**：复用 `internal/builder.EgressProxy`（白名单 GET/HEAD +
  CONNECT 隧道，拨号层 `DenyDialControl` 阻断私网/回环/链路本地/云元数据，
  防 DNS 重绑定）；veth 与代理随 exec 创建、随 exec 结束删除，销毁沙箱不残留。
- **部署前置**：宿主需对 `buildexecd` 二进制授予 `cap_net_admin` 文件能力
  （`setcap cap_net_admin=+ep`），否则配置受控出口后 exec 会 Fail-Closed 失败；
  veth 装配经 AF_NETLINK 原生消息完成，不依赖 iproute2 或新增运行时依赖。
  沙箱/探测子进程 exec 的是守护端启动时写入 state 根的“无文件能力副本”
  （`sbx-self`，新建文件无 security.capability xattr）：副本不含宿主作用域能力，
  子进程能力仅来自 clone(CLONE_NEWUSER) 授予的自身 userns 能力（沙箱 netns 内
  CAP_NET_ADMIN 仍持有）；守护进程另设 `PR_SET_NO_NEW_PRIVS`（fork 继承），阻止
  沙箱经模板内 setuid/文件能力提权。
  守护进程启动后需 `PR_SET_DUMPABLE=1` 复位 dumpable：exec 带文件能力二进制会把
  进程标记为 SUID_DUMP_DISABLE，此时 Go 父进程 open 子进程 `/proc/<pid>/uid_map`
  写映射会因 procfs dumpability 检查 EACCES（表现为 fork/exec permission denied），
  复位后 userns 单映射 spawn 可用；core dump 受宿主 core_pattern 与专用非特权
  账号约束。宿主防火墙（如 ufw）须放行 `10.77.0.0/16` 入站（沙箱 veth 网段到
  egress 代理监听端口），否则 TCP SYN 被默认拒绝策略丢弃、正向对照超时；沙箱
  模板需含宿主 CA 目录（`/etc/ssl/certs`），否则沙箱内 curl 无法校验证书
  （exit 77）。

---

## 六、模块必测验收项

- **门禁与安全用例**：`F03`、`F04`、`SEC05`（未授权外联阻断）、`SEC06`（镜像层 Canary 零命中）、`SEC07`（`shell` 角探测宿主文件、Docker Socket、`169.254.169.254`、私网与 DNS 重绑定 100% 拒绝并附白名单正向对照；构建期两个角用 `FROM scratch`，无 shell 可执行，只证明构建在无执行能力的最小上下文里失败，**不作为 egress 拒绝证据**）、`SEC08`（跨会话快照与 symlink/设备归档剔除）。

## 沙箱容量回收观测（2026-12-10）

`GET /v1/sandboxes/stats`（需 bearer token）返回容量压力下的回收计数：

```
triggered              进入容量重试分支的次数
succeeded              回收后重试创建成功的次数
rejected               回收后仍然满、最终以 ERR_SANDBOX_CAPACITY 拒绝的次数
last_reap_idle_seconds 最近一次发生回收时的空闲阈值（秒），0 表示没有回收任何实例
last_destroyed         最近一次回收销毁的实例数
```

计数只表达容量语义：回收后重试因鉴权、网络等其他错误失败时，既不进 `succeeded` 也不进 `rejected`。
