// Package sandbox 提供同舟（Shipmate）的隔离代码编辑工作区（SandboxProvider）
// 与不可变快照（SnapshotRef）底座：主线后端为金山云星源 KCI 沙箱（E2B 风格控制面），
// 本地受控隔离后端（Linux 用户/挂载/网络命名空间 + chroot + 专用 UID 10001）实现同一契约。
//
// 信任边界与能力边界（见 cmd/buildexecd/AGENTS.md）：
//   - 沙箱内进程运行于专用非特权 UID 10001，不挂载宿主 HOME / ~/.ssh / 云配置 /
//     /var/run/docker.sock / SSH_AUTH_SOCK，不注入平台 / 模型 / GitHub / 生产环境变量；
//   - 默认禁止一切公网与内网出站连接（本地后端经空网络命名空间强制；
//     本地后端根本不挂载宿主 /proc，杜绝 /proc/*/environ 类同级进程凭据读取）；
//   - ExportSnapshot() 在冻结窗口内校验并剔除路径逃逸、符号链接、特殊设备文件、
//     子模块目录（.git）与超限文件，输出确定性归档（文件序/元数据规范化），
//     snapshot_id = sha256(归档字节)。
package sandbox

import (
	"context"
	"errors"
	"time"
)

// ---- 错误语义（Fail-Closed，禁止静默兜底） ----

var (
	// ErrInvalidSpec 表示 SandboxSpec / 入参本身不合法（缺会话、模板不在白名单等）。
	ErrInvalidSpec = errors.New("sandbox: invalid sandbox spec")
	// ErrNotFound 表示实例或快照不存在（含实例已被调度器销毁）。
	ErrNotFound = errors.New("sandbox: instance not found")
	// ErrRelPathEscape 表示相对路径包含 `..`、绝对路径或空段，任一逃逸工作区。
	ErrRelPathEscape = errors.New("sandbox: relative path escapes workspace")
	// ErrNotRegularFile 表示目标是符号链接 / 目录 / 设备等非普通文件。
	ErrNotRegularFile = errors.New("sandbox: target is not a regular file")
	// ErrFileTooLarge 表示单文件超过读取 / 写入上限。
	ErrFileTooLarge = errors.New("sandbox: file exceeds size limit")
	// ErrExecBudget 表示执行超出 CPU / 内存 / 输出 / 文件句柄预算配额被强制终止。
	ErrExecBudget = errors.New("sandbox: exec budget exceeded")
	// ErrExecTimeout 表示执行超出墙钟上限被终止。
	ErrExecTimeout = errors.New("sandbox: exec wall-clock deadline exceeded")
	// ErrExecCanceled 表示执行被外部取消（Cancel / Destroy）。
	ErrExecCanceled = errors.New("sandbox: exec canceled")
	// ErrUnsupportedPlatform 表示当前宿主不支持所需隔离原语（如非 Linux 或
	// 内核禁止非特权 user namespace），创建一律失败，严禁降级明跑。
	ErrUnsupportedPlatform = errors.New("sandbox: platform lacks required isolation primitives")
	// ErrIsolationSetup 表示本地隔离链某一环建立失败（unshare / uid_map / 挂载 / chroot）。
	ErrIsolationSetup = errors.New("sandbox: isolation setup failed")
	// ErrNotFrozen 表示快照尚未经过 store 登记即被引用（不可变快照唯一使能路径为 Store.Register）。
	ErrNotFrozen = errors.New("sandbox: snapshot not registered (immutable store mint missing)")
	// ErrOwnership 表示快照 / 实例的会话归属不匹配（SEC08 跨会话引用拦截）。
	ErrOwnership = errors.New("sandbox: resource does not belong to session")
	// ErrSnapshotCorrupt 表示归档内容与其 snapshot_id 不一致（磁盘篡改 / 截断）。
	ErrSnapshotCorrupt = errors.New("sandbox: snapshot archive digest mismatch")
	// ErrStateConflict 表示实例状态不满足操作前提（如写入发生在只读冻结期）。
	ErrStateConflict = errors.New("sandbox: instance state conflict")
	// ErrQueueFull 表示预热池 / 配额已满，拒绝新实例。
	ErrQueueFull = errors.New("sandbox: provider at capacity")
)

// ---- 核心接口契约（对齐 cmd/buildexecd/AGENTS.md 二.1） ----

// SandboxSpec 是一次工作区创建请求。身份字段（SessionID）由受信调度器签发，
// 不接受任何由模型上下文可覆盖的字段。
type SandboxSpec struct {
	// SessionID 绑定会话归属，所有文件写入与快照登记均挂在该会话名下。
	SessionID string
	// Template 为 KCI 模板名（或本地后端工具档案名），必须位于 Provider 配置白名单。
	Template string
	// Env 为调度器声明的附加环境变量（键值）；键必须通过环境策略校验（envpolicy），
	// 与宿主环境变量无任何继承关系。
	Env map[string]string
	// TTL 定义实例空闲存活上限，超时由 Provider 后台回收（杀死进程组并删除工作区）。
	TTL time.Duration
	// InstanceKey 为调度器可选的幂等键：同键重复 Create 返回同一实例。
	InstanceKey string
}

// ExecBudget 限定一次工作区内命令执行的全部资源维度。
type ExecBudget struct {
	// WallClock 为墙钟上限，超限终止整个进程组。
	WallClock time.Duration
	// OutputCapBytes 为 stdout+stderr 合并捕获上限，超出部分丢弃并置 Truncated。
	OutputCapBytes int64
	// CPUSeconds 为子进程 CPU 时间上限（rlimit）。
	CPUSeconds int64
	// MemoryBytes 为进程虚拟内存上限（rlimit AS）。
	MemoryBytes int64
	// FileSizeBytes 为单文件写入上限（rlimit FSIZE），抑制失控刷盘。
	FileSizeBytes int64
	// ProcessCount 为并发进程数上限（rlimit NPROC），按真实 UID 聚合计数。
	ProcessCount int64
	// OpenFiles 为文件描述符上限（rlimit NOFILE）。
	OpenFiles int64
}

// DefaultExecBudget 返回默认预算（可在 Provider 配置覆盖）。
func DefaultExecBudget() ExecBudget {
	return ExecBudget{
		WallClock:      10 * time.Minute,
		OutputCapBytes: 256 * 1024,
		CPUSeconds:     600,
		MemoryBytes:    2 << 30,
		FileSizeBytes:  512 << 20,
		ProcessCount:   256,
		OpenFiles:      512,
	}
}

// ExecResult 是一次 Exec 的完整观测。
type ExecResult struct {
	ExitCode   int
	Signal     string
	Stdout     []byte
	Stderr     []byte
	Truncated  bool
	TimedOut   bool
	Canceled   bool
	Duration   time.Duration
	CPUTime    time.Duration
	MaxRSSKiB  int64
	Violations []string
}

// SnapshotRef 是冻结后登记进不可变快照库的引用。
type SnapshotRef struct {
	// ID 为内容 SHA256（64 位小写 hex），即跨系统流转的不可变 snapshot_id。
	ID        string
	SessionID string
	CreatedAt time.Time
	SizeBytes int64
	FileCount int64
	// Skipped 记录被剔除（symlink / 设备 / 超限 / 超总量等）的路径与原因，
	// 随 ExportSnapshot 返回，保证无任何静默剔除。
	Skipped []SkipRecord
}

// SkipRecord 归档剔除明细。
type SkipRecord struct {
	Path   string
	Reason string
}

// PolicyObservation 是对实例强制隔离策略的实测观察（含主动探测结果）。
type PolicyObservation struct {
	Backend            string
	UID                int
	GID                int
	NetworkEgress      string // 固定 "denied"（平台强制）或实测探测结论
	Interfaces         []string
	DockerSocketAbsent bool
	ProcHidden         bool // 工作区进程不可见宿主 /proc（本地后端不挂载 /proc）
	HostSecretsAbsent  []string
	Violations         []string
	ObservedAt         time.Time
}

// ProbeReport 是注入隔离区内部执行的内置探针（--sandbox-probe）输出结构。
type ProbeReport struct {
	UID        int      `json:"uid"`
	GID        int      `json:"gid"`
	Interfaces []string `json:"interfaces"`
	EgressTest bool     `json:"egress_test"` // 探针内连接外部地址被拒（预期 false=被拒）
	HostFiles  []string `json:"host_files"`  // 探针尝试访问的敏感宿主路径（应为 ENOENT）
	Errors     []string `json:"errors"`
}

// CleanupResult 是销毁与回收的核验结果（必须运行态清零）。
type CleanupResult struct {
	InstanceID        string
	RemovedPaths      []string
	KilledGroups      int
	VerifiedZeroState bool
	Failures          []string
}

// ReapReport 是一次孤儿回收的汇总（启动 Reconcile 与周期回收共用）。
type ReapReport struct {
	DestroyedInstanceIDs []string
	RemovedSnapshotIDs   []string
	RemovedJobPaths      []string
	Failures             []string
}

// Instance 是一个隔离工作区实例；实例元数据通过方法读取，
// 所有方法均以 relPath 相对工作区根（由 paths.go 强制校验）。
type Instance interface {
	ID() string
	SessionID() string
	// Exec 在隔离区内以固定 argv 执行命令（本地后端不做任何 shell 拼接）。
	Exec(ctx context.Context, argv []string, budget ExecBudget) (ExecResult, error)
	// ReadFile 读取工作区内普通文件（拒绝符号链接 / 目录 / 设备 / 超限）。
	ReadFile(ctx context.Context, relPath string) ([]byte, error)
	// WriteFile 原子写入工作区普通文件（拒绝穿越与经符号链接写入）。
	WriteFile(ctx context.Context, relPath string, data []byte) error
	// ExportSnapshot 冻结窗口内打包确定性归档并登记到快照库，返回不可变引用。
	ExportSnapshot(ctx context.Context) (SnapshotRef, error)
	// ObservePolicy 实测当前隔离策略（内置探针），返回策略观察。
	ObservePolicy(ctx context.Context) (PolicyObservation, error)
	// Destroy 杀灭完整进程组并删除工作区，核验运行态清零后返回。
	Destroy(ctx context.Context) (CleanupResult, error)
}

// SandboxProvider 是所有后端（KCI / 本地）必须满足的工厂契约。
type SandboxProvider interface {
	// Create 创建新工作区实例；同 InstanceKey 幂等返回已有实例。
	Create(ctx context.Context, spec SandboxSpec) (Instance, error)
	// Destroy 按 ID 销毁；不存在返回 ErrNotFound。
	Destroy(ctx context.Context, id string) (CleanupResult, error)
}

// WorkspaceAware 表示实例额外暴露宿主本地工作区目录；仅本地受控隔离后端实现。
// 供把已通过 ExtractSanitizedInto 严格清洗校验的归档物化进实例工作区，
// 该宿主路径绝不进入隔离区进程的可见挂载表或任何请求响应。
type WorkspaceAware interface {
	WorkspaceDir() string
}

// RemoteMaterializer 表示实例接受守护端把宿主侧已清洗目录逐文件写入
// （远端后端不暴露宿主工作区路径，不在沙箱内解包归档）。
type RemoteMaterializer interface {
	MaterializeFrom(ctx context.Context, srcDir string, limits ArchiveLimits) error
}

// Reconciler 由支持孤儿自愈的后端实现；守护进程启动与周期回收时必须调用。
type Reconciler interface {
	Reconcile(ctx context.Context) (ReapReport, error)
}

// StaleReaper 由支持按空闲阈值快速回收的后端实现（本地受控隔离后端）。
type StaleReaper interface {
	ReapStale(now time.Time, threshold time.Duration) (ReapReport, error)
}

// IdleReaper 由支持按实例 TTL 周期回收的后端实现（本地受控隔离后端）。
type IdleReaper interface {
	ReapIdle(now time.Time) (ReapReport, error)
}
