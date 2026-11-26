// Package builder 实现 BuildExecutor（F03/F04 构建侧）：消费不可变 snapshot_id
// 执行无特权多阶段试构建与契约黑盒验证。硬不变量（由测试断言）：
//   - 不挂载宿主 docker.sock、从不传 --privileged；
//   - buildkitd 编译阶段运行在 RootlessKit --net=none 命名空间；
//   - 构建上下文来自冻结快照（store.Open 归属+完整性校验后解包）；
//   - 候选容器非 root（10001:10001）、只读根、tmpfs noexec/nosuid/nodev、
//     cap_drop ALL、no-new-privileges；
//   - 每条外部命令经 exec.CommandContext(ctx, bin, fixedArgs...) 固定参数执行，
//     绝不拼 sh -c；命令受 ExecBudget（墙钟/输出上限）约束；
//   - 作业终结后销毁工作目录与容器，跨任务零残留；Reconcile 回收孤儿实例。
package builder

import (
	"context"
	"errors"
	"time"
)

// ---- 错误语义（Fail-Closed，禁止静默兜底） ----

var (
	// ErrInvalidSpec 表示 BuildSpec / Config 非法（缺会话、快照、预设或幂等键）。
	ErrInvalidSpec = errors.New("builder: invalid build spec")
	// ErrNotFound 表示作业不存在或已被回收。
	ErrNotFound = errors.New("builder: job not found")
	// ErrDaemonNotReady 表示 buildkitd 在就绪窗口内未就绪。
	ErrDaemonNotReady = errors.New("builder: buildkitd did not become ready in time")
	// ErrDaemonExited 表示 buildkitd 在构建前异常退出。
	ErrDaemonExited = errors.New("builder: buildkitd exited unexpectedly")
)

// JobID 是一次试构建作业的稳定标识（48 位随机 hex）。
type JobID string

// JobStatus 为作业生命周期状态。
type JobStatus string

const (
	JobQueued    JobStatus = "queued"
	JobRunning   JobStatus = "running"
	JobSucceeded JobStatus = "succeeded"
	JobFailed    JobStatus = "failed"
	JobCanceled  JobStatus = "canceled"
)

// BuildSpec 是一次 sandbox.build 请求的强类型入参。身份字段（SessionID）由受信
// 调度器签发，请求体（mcp.sandbox.build）无任何可覆盖会话的字段。
type BuildSpec struct {
	SessionID      string
	SnapshotID     string
	Preset         string
	IdempotencyKey string
}

// JobState 是作业的状态观测（守护端轮询用）。
type JobState struct {
	ID         JobID     `json:"id"`
	SessionID  string    `json:"session_id"`
	SnapshotID string    `json:"snapshot_id"`
	Preset     string    `json:"preset"`
	Status     JobStatus `json:"status"`
	Stage      string    `json:"stage"`
	ExitCode   int       `json:"exit_code"`
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at"`
	ErrCode    string    `json:"err_code"`
	Message    string    `json:"message"`
}

// CheckKind 为契约黑盒验证项。
type CheckKind string

const (
	CheckMigrate   CheckKind = "migrate"
	CheckHardening CheckKind = "hardening"
	CheckLivez     CheckKind = "livez"
	CheckReadyz    CheckKind = "readyz"
	CheckVersion   CheckKind = "version"
	CheckSmoke     CheckKind = "smoke"
	CheckSigterm   CheckKind = "sigterm"
)

// CheckResult 是单项契约验证的结论。
type CheckResult struct {
	Check      CheckKind `json:"check"`
	Passed     bool      `json:"passed"`
	Expected   string    `json:"expected"`
	Actual     string    `json:"actual"`
	DurationMS int64     `json:"duration_ms"`
}

// BuildResult 是一次作业的完整结论（镜像仅用于反馈测试结论，不推送生产仓库）。
type BuildResult struct {
	JobID      JobID         `json:"job_id"`
	Status     JobStatus     `json:"status"`
	Checks     []CheckResult `json:"checks"`
	LogTail    []byte        `json:"log_tail"`
	SnapshotID string        `json:"snapshot_id"`
	Preset     string        `json:"preset"`
	ExitCode   int           `json:"exit_code"`
	ErrCode    string        `json:"err_code"`
	Message    string        `json:"message"`
}

// OrphanCleanupResults 是一次 Reconcile 的回收汇总（必须运行态清零）。
type OrphanCleanupResults struct {
	RemovedJobDirs    []string `json:"removed_job_dirs"`
	RemovedContainers []string `json:"removed_containers"`
	RemovedNetworks   []string `json:"removed_networks"`
	Failures          []string `json:"failures"`
}

// BuildExecutor 是独立构建守护端的对外契约（对齐 cmd/buildexecd/AGENTS.md 二.2）。
type BuildExecutor interface {
	// Submit 登记一次作业：先经 SnapshotStore.Open 完成会话归属与归档完整性校验，
	// 同 (session,snapshot,preset,idempotency_key) 幂等返回既有作业。
	Submit(ctx context.Context, spec BuildSpec) (JobID, error)
	// Status 返回作业当前状态；不存在返回 ErrNotFound。
	Status(ctx context.Context, id JobID) (JobState, error)
	// Result 返回终态作业的完整结论（含契约检查明细与限长日志）。
	Result(ctx context.Context, id JobID) (BuildResult, error)
	// Cancel 杀灭完整进程组/容器并清理作业目录，核验运行态清零。
	Cancel(ctx context.Context, id JobID) error
	// Reconcile 清理异常中断遗留的孤儿作业目录、容器与网络。
	Reconcile(ctx context.Context) (OrphanCleanupResults, error)
}
