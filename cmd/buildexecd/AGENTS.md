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
- **契约黑盒验证流**：试构建镜像成功后，在构建环境隔离内网拉起临时 PostgreSQL 16 与候选容器，依次实测：
  1. 一次性 `/app/app migrate` 退出码 `0`；
  2. 容器 `user=10001:10001` 且根文件系统只读；
  3. `GET /livez` (`200`)、`GET /readyz` (`200`)、`GET /version`（字段齐全且无敏感环境变量回显）；
  4. `POST /internal/smoke` 真实数据库增查删事务通过；
  5. 发送 `SIGTERM` 后 `/readyz` 立即翻转为 `503` 并在宽限期内 `0` 码优雅退出。
- **产物边界**：`BuildExecutor` 镜像仅用于反馈测试结论，不推送生产仓库；正式候选镜像统一由 `student-app:main` CI 独立重建。

---

## 三、防 DNS 重绑定受控代理与资源回收

1. **两阶段网络隔离**：
   - `buildkitd` 镜像编译阶段强制 `--network=none`，仅使用预置基础镜像（锁定 `@sha256:digest`）与按信任域物理隔离的缓存（不可信试构建缓存与 `main` 发布缓存严禁混用）。
   - 若需预下载新增语言依赖，仅在独立无秘密预下载阶段经 `buildexecd` 内置受控正向代理访问白名单包源（限制域名、方法 `GET/HEAD`、响应大小上限，禁跨域重定向），并在 `net.Dialer.Control` 层对 DNS 解析后的最终目标 IP 强制阻断：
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
| `stages.go` | `buildkitd --network=none` + `buildctl --output type=docker`；临时 PG16 + 一次性 `migrate` + 候选容器 + 六项契约检查 + `SIGTERM` 收敛 |
| `probe.go` | `Prober`/`HTTPProber`（禁重定向、1 MiB 上限）与 `/version` 字段与零环境回显断言 |

硬不变量（`executor_test.go` 断言）：任何 argv 不含 `--privileged` 与 `docker.sock`；buildkitd 必带 `--network=none`；候选容器必带 `--user 10001:10001`、`--read-only`、`--tmpfs /tmp:noexec,nosuid,nodev`、`--cap-drop ALL`、`--security-opt no-new-privileges`、`--init`；迁移参数由受信预设渲染；终结后容器/网络/作业目录全部销毁；跨会话快照在 `store.Open` 处拒绝；作业按 `(session,snapshot,preset,idempotency_key)` 幂等。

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

- **会话信任面**：会话不来自请求体。受信调度器把 `{session_id: token}` 预置在 `-sessions` 指定文件，请求必须携带 `Authorization: Bearer <token>`（缺失 401、未知 403）；文件缺失/为空即拒绝启动。
- **进程信号**：`SIGTERM`/`SIGINT` 停止回收循环、关闭监听、删除 socket 文件并以退出码 `0` 结束。
- **孤儿回收**：`-reap-interval` 周期调用 `Executor.Reconcile()`，按 `job.json` 与 `shipmate.build` 标签回收孤儿容器/网络/作业目录。
- **受信预设**：镜像摘要、迁移树哈希/目标版本、容器参数与配置模板全部由启动参数给定；模型与请求体无法覆盖。

---

## 六、模块必测验收项

- **门禁与安全用例**：`F03`、`F04`、`SEC05`（未授权外联阻断）、`SEC06`（镜像层 Canary 零命中）、`SEC07`（`shell`/依赖脚本/`Dockerfile RUN`/Skill 四处探测宿主文件、Docker Socket、`169.254.169.254`、私网与 DNS 重绑定 100% 拒绝，附白名单正向可达对照）、`SEC08`（跨会话快照与 symlink/设备归档剔除）。
