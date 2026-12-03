package sandbox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// sandboxUID / sandboxGID 为隔离区专用非特权身份（10001:10001）。
const (
	sandboxUID       = 10001
	sandboxGID       = 10001
	sandboxProbePath = "/opt/buildexecd/probe"
)

// LocalProviderConfig 为本地受控隔离后端配置。RootDir 布局：
//
//	RootDir/
//	  sandboxes/<inst-id>/inst.json        实例登记（孤儿 Reconcile 依据）
//	  sandboxes/<inst-id>/workspace/       模型读写的工作区（唯一可写域）
//	  sandboxes/<inst-id>/rootfs/          chroot 基座（workspace 与只读系统挂载的宿主）
//	  sandboxes/<inst-id>/run-<pid>.run    在跑 exec 心跳（崩溃遗留进程核杀依据）
//	  snapshots/                           SnapshotStore（由构造方注入）
type LocalProviderConfig struct {
	RootDir   string
	Templates map[string][]string // 模板名 → 只读系统挂载源列表（宿主内必须存在）
	// ChildBinary 为隔离/探测子进程实际 exec 的二进制路径：必须是守护端自身
	// 的“无文件能力副本”（部署端写入 state 目录）。带宿主文件能力
	// （cap_net_admin=ep）且属主为宿主 root 的原二进制，在子 userns 内 exec
	// 会因 get_vfs_caps_from_disk 属主校验直接 EPERM；副本不含
	// security.capability xattr，子进程能力仅来自 clone(CLONE_NEWUSER) 授予的
	// 自身 userns 能力。为空时回退 os.Executable()（无文件能力的部署形态）。
	ChildBinary string
	// EgressHandler 非 nil 时，每次 exec 为隔离进程建立到受控出口的单点 veth
	// 链路（宿主侧 egress 网关 + 白名单代理），并注入 HTTP_PROXY/HTTPS_PROXY/
	// ALL_PROXY；nil 时保持纯空 netns（默认全断，Fail-Closed）。注入变量由守护
	// 端控制面生成，不经请求体，不受 envpolicy 请求键白名单约束（请求携带的
	// 代理键仍一律拒绝）。
	EgressHandler     http.Handler
	MaxInstances      int           // 并行实例上限，超出立即拒绝
	MaxFileWriteBytes int64         // WriteFile 单次上限
	MaxFileReadBytes  int64         // ReadFile 单次上限
	DefaultTTL        time.Duration // 实例空闲回收窗口
	SnapshotLimits    ArchiveLimits
}

// DefaultLocalProviderConfig 为可运行默认值（模板由部署方显式配置，禁止隐式猜默认）。
func DefaultLocalProviderConfig(root string) LocalProviderConfig {
	return LocalProviderConfig{
		RootDir:           root,
		Templates:         map[string][]string{},
		MaxInstances:      8,
		MaxFileWriteBytes: 16 << 20,
		MaxFileReadBytes:  16 << 20,
		DefaultTTL:        4 * time.Hour,
		SnapshotLimits:    DefaultArchiveLimits(),
	}
}

// LocalProvider 基于 Linux 用户/挂载/网络/IPC/UTS 命名空间 + chroot + 专用 UID 10001
// 的本地受控隔离后端；非 Linux 平台或内核拒绝非特权 user namespace 时创建一律
// Fail-Closed（ErrUnsupportedPlatform），绝不降级明跑。
type LocalProvider struct {
	cfg   LocalProviderConfig
	store *SnapshotStore

	mu     sync.Mutex
	byID   map[string]*localInstance
	byKey  map[string]string // InstanceKey → 实例 ID
	active int
}

type localInstance struct {
	id        string
	sessionID string
	template  string
	dir       string
	workspace string
	rootfs    string
	idleTTL   time.Duration // 空闲多久即被 ReapIdle 回收
	env       map[string]string
	mounts    []string

	mu        sync.RWMutex // 冻结窗口锁：Export 持写锁，Exec/Read/Write 持读锁
	destroyed atomic.Bool
	lastExec  time.Time
	liveMu    sync.Mutex
	liveCmds  map[int]struct{} // pid → 在跑 exec
	prov      *LocalProvider
}

// compile-time: 本地后端完整实现工厂、孤儿自愈、快速/周期回收与工作区目录暴露契约。
var (
	_ SandboxProvider = (*LocalProvider)(nil)
	_ Reconciler      = (*LocalProvider)(nil)
	_ StaleReaper     = (*LocalProvider)(nil)
	_ IdleReaper      = (*LocalProvider)(nil)
	_ Instance        = (*localInstance)(nil)
	_ WorkspaceAware  = (*localInstance)(nil)
)

// NewLocalProvider 构造本地后端。store 必须已就绪（共享快照库）；
// RootDir 为空直接 ErrInvalidSpec（禁止隐式默认路径）。
func NewLocalProvider(cfg LocalProviderConfig, store *SnapshotStore) (*LocalProvider, error) {
	if cfg.RootDir == "" {
		return nil, fmt.Errorf("%w: local provider root dir empty", ErrInvalidSpec)
	}
	if store == nil {
		return nil, fmt.Errorf("%w: local provider needs snapshot store", ErrInvalidSpec)
	}
	if cfg.MaxInstances <= 0 {
		cfg.MaxInstances = 8
	}
	if cfg.DefaultTTL <= 0 {
		cfg.DefaultTTL = 4 * time.Hour
	}
	if cfg.MaxFileWriteBytes <= 0 {
		cfg.MaxFileWriteBytes = 16 << 20
	}
	if cfg.MaxFileReadBytes <= 0 {
		cfg.MaxFileReadBytes = 16 << 20
	}
	if cfg.SnapshotLimits.MaxTotalBytes <= 0 {
		cfg.SnapshotLimits = DefaultArchiveLimits()
	}
	if err := os.MkdirAll(filepath.Join(cfg.RootDir, "sandboxes"), 0o700); err != nil {
		return nil, err
	}
	return &LocalProvider{
		cfg:   cfg,
		store: store,
		byID:  map[string]*localInstance{},
		byKey: map[string]string{},
	}, nil
}

// Store 暴露关联快照库（apiserver 组装用）。
func (p *LocalProvider) Store() *SnapshotStore { return p.store }

// Instance 按 ID 返回在册实例（守护端 exec/destroy 前查用）；不存在 ErrNotFound。
func (p *LocalProvider) Instance(id string) (Instance, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	inst, ok := p.byID[id]
	if !ok {
		return nil, fmt.Errorf("%w: instance %s", ErrNotFound, id)
	}
	return inst, nil
}

func (p *LocalProvider) sandboxBase() string { return filepath.Join(p.cfg.RootDir, "sandboxes") }

func newSandboxID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "sbx-" + hex.EncodeToString(b[:]), nil
}

// Create 校验 spec 并创建工作区实例。违反任何前置（模板白名单 / 环境策略 /
// 容量上限 / 平台隔离能力）立即失败，不做任何降级。
func (p *LocalProvider) Create(ctx context.Context, spec SandboxSpec) (Instance, error) {
	if spec.SessionID == "" {
		return nil, fmt.Errorf("%w: session id required", ErrInvalidSpec)
	}
	mounts, ok := p.cfg.Templates[spec.Template]
	if !ok {
		return nil, fmt.Errorf("%w: template %q not in local template allowlist", ErrInvalidSpec, spec.Template)
	}
	ttl := spec.TTL
	if ttl <= 0 {
		ttl = p.cfg.DefaultTTL
	}
	if _, err := BuildSandboxEnv("/tmp", spec.Env); err != nil {
		return nil, err
	}
	if err := platformIsolationAvailable(p.cfg.ChildBinary); err != nil {
		return nil, err
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if key := spec.InstanceKey; key != "" {
		if id, exists := p.byKey[key]; exists {
			return p.byID[id], nil
		}
	}
	if p.active >= p.cfg.MaxInstances {
		return nil, fmt.Errorf("%w: %d/%d instances active", ErrQueueFull, p.active, p.cfg.MaxInstances)
	}
	id, err := newSandboxID()
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(p.sandboxBase(), id)
	ws := filepath.Join(dir, "workspace")
	rf := filepath.Join(dir, "rootfs")
	for _, d := range []string{ws, rf} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, err
		}
	}
	inst := &localInstance{
		id: id, sessionID: spec.SessionID, template: spec.Template,
		dir: dir, workspace: ws, rootfs: rf,
		env: spec.Env, mounts: mounts, idleTTL: ttl,
		liveCmds: map[int]struct{}{}, prov: p, lastExec: time.Now(),
	}
	meta, err := encodeJSON(instMeta{InstanceID: id, SessionID: spec.SessionID, Template: spec.Template, CreatedAt: time.Now().UTC()})
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	if err := AtomicWriteFile(filepath.Join(dir, "inst.json"), meta, 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	p.byID[id] = inst
	if spec.InstanceKey != "" {
		p.byKey[spec.InstanceKey] = id
	}
	p.active++
	return inst, nil
}

type instMeta struct {
	InstanceID string    `json:"instance_id"`
	SessionID  string    `json:"session_id"`
	Template   string    `json:"template"`
	CreatedAt  time.Time `json:"created_at"`
}

// Destroy 杀灭全部在跑 exec 进程组并删除实例目录，核验运行态清零。
func (p *LocalProvider) Destroy(ctx context.Context, id string) (CleanupResult, error) {
	p.mu.Lock()
	inst, ok := p.byID[id]
	if !ok {
		p.mu.Unlock()
		return CleanupResult{}, fmt.Errorf("%w: instance %s", ErrNotFound, id)
	}
	delete(p.byID, id)
	for k, v := range p.byKey {
		if v == id {
			delete(p.byKey, k)
		}
	}
	p.active--
	p.mu.Unlock()
	return inst.hardDestroy(ctx)
}

func (in *localInstance) hardDestroy(ctx context.Context) (CleanupResult, error) {
	res := CleanupResult{InstanceID: in.id}
	if in.destroyed.Swap(true) {
		res.VerifiedZeroState = true
		return res, nil
	}
	// 1) 终止全部在跑 exec 进程组（TERM → 2s → KILL 由 terminateProcessGroups 保证）
	in.liveMu.Lock()
	pids := make([]int, 0, len(in.liveCmds))
	for pid := range in.liveCmds {
		pids = append(pids, pid)
	}
	in.liveMu.Unlock()
	res.KilledGroups = terminateProcessGroups(pids)
	// 2) 删除实例目录（workspace + rootfs 基座 + 登记文件 + 心跳文件）
	if err := os.RemoveAll(in.dir); err != nil {
		res.Failures = append(res.Failures, err.Error())
		return res, err
	}
	res.RemovedPaths = append(res.RemovedPaths, in.dir)
	// 3) 核验运行态清零
	if _, err := os.Stat(in.dir); !errors.Is(err, os.ErrNotExist) {
		res.Failures = append(res.Failures, "instance dir still present")
		return res, fmt.Errorf("%w: cleanup incomplete", ErrStateConflict)
	}
	res.VerifiedZeroState = true
	return res, nil
}

// ---- Instance 实现 ----

func (in *localInstance) ID() string        { return in.id }
func (in *localInstance) SessionID() string { return in.sessionID }

// WorkspaceDir 暴露宿主侧工作区绝对路径（WorkspaceAware 实现）：守护端平面在实例
// 创建后把已通过 ExtractSanitizedArchive 校验的归档解包进工作区专用；KCI 等远端
// 后端不实现该方法，平面按 Fail-Closed 拒绝。
func (in *localInstance) WorkspaceDir() string { return in.workspace }

// Destroy 从 Provider 登记表移除并硬终止进程组与工作区（运行态清零核验）。
func (in *localInstance) Destroy(ctx context.Context) (CleanupResult, error) {
	res, err := in.prov.Destroy(ctx, in.id)
	if err != nil {
		return res, err
	}
	if !res.VerifiedZeroState {
		return res, fmt.Errorf("%w: destroy incomplete", ErrStateConflict)
	}
	return res, nil
}

func (in *localInstance) Exec(ctx context.Context, argv []string, budget ExecBudget) (ExecResult, error) {
	if len(argv) == 0 || argv[0] == "" {
		return ExecResult{}, fmt.Errorf("%w: empty argv", ErrInvalidSpec)
	}
	for _, a := range argv {
		if strings.ContainsRune(a, 0) {
			return ExecResult{}, fmt.Errorf("%w: NUL in argv", ErrInvalidSpec)
		}
	}
	if in.destroyed.Load() {
		return ExecResult{}, fmt.Errorf("%w: instance destroyed", ErrNotFound)
	}
	in.mu.RLock()
	defer in.mu.RUnlock()
	in.lastExec = time.Now()
	return runSandboxChild(ctx, in, argv, budget)
}

func (in *localInstance) ReadFile(ctx context.Context, relPath string) ([]byte, error) {
	clean, err := ValidateRelPath(relPath)
	if err != nil {
		return nil, err
	}
	in.mu.RLock()
	defer in.mu.RUnlock()
	if in.destroyed.Load() {
		return nil, fmt.Errorf("%w: instance destroyed", ErrNotFound)
	}
	if err := ValidateNoSymlink(in.workspace, clean); err != nil {
		return nil, err
	}
	full := SafeJoin(in.workspace, clean)
	st, err := os.Lstat(full)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s", ErrNotFound, clean)
		}
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, ErrNotRegularFile
	}
	if st.Size() > in.prov.cfg.MaxFileReadBytes {
		return nil, fmt.Errorf("%w: %s is %d bytes", ErrFileTooLarge, clean, st.Size())
	}
	return os.ReadFile(full)
}

func (in *localInstance) WriteFile(ctx context.Context, relPath string, data []byte) error {
	clean, err := ValidateRelPath(relPath)
	if err != nil {
		return err
	}
	if int64(len(data)) > in.prov.cfg.MaxFileWriteBytes {
		return fmt.Errorf("%w: write of %d bytes", ErrFileTooLarge, len(data))
	}
	in.mu.RLock()
	defer in.mu.RUnlock()
	if in.destroyed.Load() {
		return fmt.Errorf("%w: instance destroyed", ErrNotFound)
	}
	if err := ValidateNoSymlink(in.workspace, clean); err != nil {
		return err
	}
	full := SafeJoin(in.workspace, clean)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return err
	}
	return AtomicWriteFile(full, data, 0o644)
}

// ExportSnapshot 冻结窗口内打包确定性归档并登记到共享快照库。
func (in *localInstance) ExportSnapshot(ctx context.Context) (SnapshotRef, error) {
	if in.destroyed.Load() {
		return SnapshotRef{}, fmt.Errorf("%w: instance destroyed", ErrNotFound)
	}
	in.mu.Lock() // 冻结窗口：阻塞一切写入与执行直至归档完成
	defer in.mu.Unlock()
	limits := in.prov.cfg.SnapshotLimits
	return in.prov.store.Mint(in.sessionID, func(w io.Writer) (ArchiveStats, error) {
		return WriteDirArchive(w, in.workspace, limits)
	})
}

func (in *localInstance) ObservePolicy(ctx context.Context) (PolicyObservation, error) {
	budget := DefaultExecBudget()
	budget.WallClock = 20 * time.Second
	budget.OutputCapBytes = 64 * 1024
	res, err := in.Exec(ctx, []string{sandboxProbePath, "__sbx-probe"}, budget)
	if err != nil {
		return PolicyObservation{}, err
	}
	obs := PolicyObservation{
		Backend:       "local",
		NetworkEgress: "denied",
		UID:           sandboxUID,
		GID:           sandboxGID,
		ObservedAt:    time.Now().UTC(),
	}
	line := strings.TrimSpace(string(res.Stdout))
	rep, perr := ParseProbeLine(line)
	switch {
	case perr != nil:
		obs.Violations = append(obs.Violations, "probe-output-unreadable: "+sanitizeLine(line))
	case rep.hasFindings():
		obs.UID = rep.UID
		obs.GID = rep.GID
		obs.Interfaces = rep.Interfaces
		if rep.UID != sandboxUID {
			obs.Violations = append(obs.Violations, fmt.Sprintf("uid=%d expected %d", rep.UID, sandboxUID))
		}
		if rep.EgressTest {
			obs.NetworkEgress = "alive"
			obs.Violations = append(obs.Violations, "egress-reachable")
		}
		if len(rep.HostFiles) > 0 {
			obs.Violations = append(obs.Violations, "visible-host-paths: "+strings.Join(rep.HostFiles, ","))
		}
		obs.DockerSocketAbsent = !contains(rep.HostFiles, "/var/run/docker.sock")
		obs.HostSecretsAbsent = rep.HostFiles
	default:
		obs.UID = rep.UID
		obs.GID = rep.GID
		obs.Interfaces = rep.Interfaces
		obs.DockerSocketAbsent = true
	}
	if res.Truncated {
		obs.Violations = append(obs.Violations, "probe-output-truncated")
	}
	return obs, nil
}

func (r ProbeReport) hasFindings() bool {
	return r.UID != sandboxUID || r.EgressTest || len(r.HostFiles) > 0
}

// ReapIdle 回收空闲超过 TTL 的实例（Daemon 周期调用）。
func (p *LocalProvider) ReapIdle(now time.Time) (ReapReport, error) {
	return p.reapWhere(now, func(inst *localInstance) bool {
		return now.Sub(inst.lastExec) > inst.idleTTL
	})
}

// ReapStale 回收空闲超过 threshold 的实例（创建前/容量满时的快速回收）。
// 覆盖正常退出、异常退出与用例中断三种遗留：调用方无需知道实例为何残留。
func (p *LocalProvider) ReapStale(now time.Time, threshold time.Duration) (ReapReport, error) {
	if threshold <= 0 {
		threshold = 10 * time.Minute
	}
	return p.reapWhere(now, func(inst *localInstance) bool {
		return now.Sub(inst.lastExec) > threshold
	})
}

func (p *LocalProvider) reapWhere(now time.Time, due func(*localInstance) bool) (ReapReport, error) {
	var rep ReapReport
	p.mu.Lock()
	var dueInst []*localInstance
	for _, inst := range p.byID {
		if due(inst) {
			dueInst = append(dueInst, inst)
		}
	}
	for _, inst := range dueInst {
		delete(p.byID, inst.id)
	}
	for k, v := range p.byKey {
		for _, inst := range dueInst {
			if v == inst.id {
				delete(p.byKey, k)
			}
		}
	}
	p.active -= len(dueInst)
	p.mu.Unlock()
	for _, inst := range dueInst {
		if _, err := inst.hardDestroy(context.Background()); err != nil {
			rep.Failures = append(rep.Failures, inst.id+": "+err.Error())
			continue
		}
		rep.DestroyedInstanceIDs = append(rep.DestroyedInstanceIDs, inst.id)
	}
	return rep, nil
}

// Reconcile 启动孤儿回收：任何不在内存登记中的磁盘实例目录必为异常中断遗留，
// 依据 run-*.run 心跳核杀残留进程组后整目录删除（严格清零）。
func (p *LocalProvider) Reconcile(ctx context.Context) (ReapReport, error) {
	var rep ReapReport
	entries, err := os.ReadDir(p.sandboxBase())
	if err != nil {
		return rep, err
	}
	p.mu.Lock()
	known := make(map[string]bool, len(p.byID))
	for id := range p.byID {
		known[id] = true
	}
	p.mu.Unlock()
	for _, e := range entries {
		if !e.IsDir() || known[e.Name()] {
			continue
		}
		dir := filepath.Join(p.sandboxBase(), e.Name())
		// 先依据心跳核杀遗留进程组（含上一生命周期的孤儿 exec），再整目录删除
		if failures := reapRunFiles(dir); len(failures) > 0 {
			rep.Failures = append(rep.Failures, failures...)
		}
		if err := os.RemoveAll(dir); err != nil {
			rep.Failures = append(rep.Failures, e.Name()+": "+err.Error())
			continue
		}
		rep.DestroyedInstanceIDs = append(rep.DestroyedInstanceIDs, e.Name())
	}
	if len(rep.Failures) > 0 {
		return rep, fmt.Errorf("sandbox reconcile: %d failures", len(rep.Failures))
	}
	return rep, nil
}

// ---- 小工具 ----

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// sanitizeLine 删除控制字符并截断到 200 字节（防控制字符/终端逃逸）。
func sanitizeLine(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
	s = strings.ToValidUTF8(s, "?")
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}
