package statemachine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"syscall"
	"time"

	"github.com/Dailiduzhou/shipmate/internal/caddyctl"
	"github.com/Dailiduzhou/shipmate/internal/releaseauth"
)

// Command 为 deployer 子命令。
type Command string

const (
	CmdApply     Command = "apply"
	CmdRollback  Command = "rollback"
	CmdReconcile Command = "reconcile"
	CmdStatus    Command = "status"
)

// Result 为一次命令执行的终态（Code 为空表示成功/幂等/跳过）。
type Result struct {
	Code           string
	Message        string
	AlreadyApplied bool
	Skipped        bool
	NotModified    bool
	RolledBack     bool
	Report         *StatusReport // 仅 status 命令填充
}

// OK 报告结果是否零副作用成功（含幂等/跳过）。
func (r *Result) OK() bool { return r.Code == "" }

// ExitCode 由错误码字典推导进程退出码。
func (r *Result) ExitCode() int {
	if r.Code == "" {
		return 0
	}
	return releaseauth.ExitCodeOf(r.Code)
}

// Authorizer 为核验域接口（生产实现为 *releaseauth.Verifier）。
type Authorizer interface {
	Verify(ctx context.Context, raw []byte, cur releaseauth.CurrentState) *releaseauth.VerifyResult
}

// ManifestSource 为清单拉取源接口。
type ManifestSource interface {
	Fetch(ctx context.Context, etag string) (body []byte, newETag string, notModified bool, err error)
}

// CaddyController 为切流控制接口（生产实现为 caddyctl.Manager 适配）。
type CaddyController interface {
	CurrentUpstream(ctx context.Context) (port int, ok bool, err error)
	Switch(ctx context.Context, activePort int) error
	Restore(ctx context.Context) error
	HasPrevious() bool
}

// ManagerAdapter 将 caddyctl.Manager 适配为 CaddyController。
type ManagerAdapter struct{ M *caddyctl.Manager }

func (a ManagerAdapter) CurrentUpstream(ctx context.Context) (int, bool, error) {
	return caddyctl.CurrentUpstream(a.M.Caddyfile)
}
func (a ManagerAdapter) Switch(ctx context.Context, port int) error { return a.M.Switch(ctx, port) }
func (a ManagerAdapter) Restore(ctx context.Context) error          { return a.M.Restore(ctx) }
func (a ManagerAdapter) HasPrevious() bool                          { return a.M.HasPrevious() }

// Default tunables（§三 与 PRD §FR-07 时间预算）。
const (
	DefaultLockWait              = 20 * time.Second
	DefaultObservedWindow        = 90 * time.Second // 60–120s 观察窗口中值
	DefaultWindowPollInterval    = 5 * time.Second  // 窗口内每 5s 校验
	DefaultCandidateReadyTimeout = 120 * time.Second
	DefaultRollbackBudget        = 120 * time.Second // 检测故障至旧业务恢复上限
	DefaultMinFreeBytes          = 2 << 30           // 2 GiB
	DefaultMinFreeInodes         = 10000
)

// Machine 为部署状态机：所有命令经 Execute 串行进入。
type Machine struct {
	Paths      Paths
	Policy     *releaseauth.HostPolicy
	Authorizer Authorizer
	Source     ManifestSource
	Docker     Docker
	Caddy      CaddyController
	Prober     Prober
	Backup     BackupGate
	Alerter    Alerter
	Events     *EventLog
	Now        func() time.Time
	Sleep      func(ctx context.Context, d time.Duration)
	ListenPort func(port int) (io.Closer, error)
	Log        *slog.Logger

	LockWait              time.Duration
	ObservedWindow        time.Duration
	WindowPollInterval    time.Duration
	CandidateReadyTimeout time.Duration
	RollbackBudget        time.Duration
	MinFreeBytes          uint64
	MinFreeInodes         uint64
	AllowManualOverride   bool // `deployer apply --force` 人工处置后解除冻结

	defaultsOnce sync.Once // 默认值只落一次：并发 Execute（flock 竞争测试）不共享写窗口
}

func (m *Machine) isStateless() bool {
	return m.Policy != nil && m.Policy.IsStateless()
}

func (m *Machine) slotTemplate() string {
	return m.Paths.SlotTemplateFor(m.isStateless())
}

func (m *Machine) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

func (m *Machine) sleep(ctx context.Context, d time.Duration) {
	if m.Sleep != nil {
		m.Sleep(ctx, d)
		return
	}
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// fillDefaults 幂等补默认值；并发 Execute 经 sync.Once 串行化，避免数据竞争。
func (m *Machine) fillDefaults() {
	m.defaultsOnce.Do(m.applyDefaults)
}

func (m *Machine) applyDefaults() {
	if m.LockWait == 0 {
		m.LockWait = DefaultLockWait
	}
	if m.ObservedWindow == 0 {
		m.ObservedWindow = DefaultObservedWindow
	}
	if m.WindowPollInterval == 0 {
		m.WindowPollInterval = DefaultWindowPollInterval
	}
	if m.CandidateReadyTimeout == 0 {
		m.CandidateReadyTimeout = DefaultCandidateReadyTimeout
	}
	if m.RollbackBudget == 0 {
		m.RollbackBudget = DefaultRollbackBudget
	}
	if m.MinFreeBytes == 0 {
		m.MinFreeBytes = DefaultMinFreeBytes
	}
	if m.MinFreeInodes == 0 {
		m.MinFreeInodes = DefaultMinFreeInodes
	}
}

// Execute 为命令入口：获取主机排他锁 → Reconcile() 收敛 → 派发命令。
// status 仅读取快照，其余命令先收敛 WAL 在途事务。
func (m *Machine) Execute(ctx context.Context, cmd Command) (*Result, error) {
	m.fillDefaults()
	lock, err := AcquireHostLock(ctx, m.Paths.LockFile, m.LockWait)
	if err != nil {
		return &Result{Code: releaseauth.ErrCodeHostLockBusy,
			Message: fmt.Sprintf("cannot acquire %s within %s: %v", m.Paths.LockFile, m.LockWait, err)}, nil
	}
	defer lock.Release()

	st, err := LoadState(m.Paths.StateFile)
	if err != nil {
		return &Result{Code: releaseauth.ErrCodeStateDamaged, Message: err.Error()}, nil
	}

	if cmd == CmdStatus {
		return m.statusCommand(ctx, st)
	}

	recRes, err := m.Reconcile(ctx, st)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		return &Result{Code: releaseauth.ErrCodeStateDamaged, Message: err.Error()}, nil
	}
	if recRes != nil && (recRes.Code != "" || cmd == CmdReconcile) {
		return recRes, nil
	}
	switch cmd {
	case CmdReconcile:
		return &Result{Message: "journal converged, no in-flight transaction"}, nil
	case CmdRollback:
		return m.rollbackCommand(ctx, st)
	case CmdApply:
		if st.ManualRequired && !m.AllowManualOverride {
			return &Result{Code: releaseauth.ErrCodeManualRequired, Message: fmt.Sprintf(
				"automatic polling frozen by ManualRequired: %s (human fix required; run `deployer apply --force` after remediation)",
				st.ManualRequiredReason)}, nil
		}
		return m.Apply(ctx, st)
	}
	return nil, fmt.Errorf("unknown command %q", string(cmd))
}

// Apply 执行一次单向轮询发布（apply 命令主体）：
// 拉取（ETag/退避）→ 五项核验 → 幂等短路 → 部署事务。
func (m *Machine) Apply(ctx context.Context, st *State) (*Result, error) {
	// 仅已提交或已隔离的版本可使用缓存，包括升级前保存的状态。
	last := st.LastPolledReleaseID
	etagToSend := ""
	if !m.AllowManualOverride && last != "" && (last == st.ActiveReleaseID || st.IsFailedRelease(last)) {
		etagToSend = st.LastETag
	}
	start := m.now()
	raw, etag, notMod, err := m.Source.Fetch(ctx, etagToSend)
	dur := m.now().Sub(start)
	if err != nil {
		if errors.Is(err, releaseauth.ErrNoManifest) {
			_ = m.Events.Emit(m.now(), "", StepReleasePoll, EventStatusSkipped, dur, "",
				"no manifest release asset published yet")
			return &Result{Skipped: true, Message: "no manifest release asset published"}, nil
		}
		_ = m.Events.Emit(m.now(), "", StepReleasePoll, EventStatusFailed, dur,
			releaseauth.ErrCodeManifestFetchFailed, err.Error())
		return &Result{Code: releaseauth.ErrCodeManifestFetchFailed, Message: err.Error()}, nil
	}
	if notMod {
		if etagToSend == "" {
			return &Result{Code: releaseauth.ErrCodeManifestFetchFailed, Message: "unexpected 304 without a terminal release ETag"}, nil
		}
		if last == st.ActiveReleaseID {
			return m.verifyAlreadyApplied(ctx, st)
		}
		return &Result{NotModified: true, Skipped: true, Message: "isolated manifest unchanged"}, nil
	}
	_ = m.Events.Emit(m.now(), "", StepReleasePoll, EventStatusSuccess, dur, "",
		fmt.Sprintf("fetched candidate manifest (%d bytes, etag %s)", len(raw), etag))

	vStart := m.now()
	res := m.Authorizer.Verify(ctx, raw, st.CurrentState())
	vDur := m.now().Sub(vStart)
	if res.Outcome == releaseauth.OutcomeRejected {
		_ = m.Events.Emit(m.now(), releaseIDOf(res), StepVerifyAuthorization, EventStatusFailed, vDur,
			res.ErrCode, res.Reason)
		return &Result{Code: res.ErrCode, Message: res.Reason}, nil
	}
	if res.Manifest == nil {
		return nil, errors.New("authorizer returned nil manifest on non-rejected outcome")
	}
	_ = m.Events.Emit(m.now(), res.Manifest.ReleaseID, StepVerifyAuthorization, EventStatusSuccess, vDur, "", res.Reason)

	var result *Result
	switch res.Outcome {
	case releaseauth.OutcomeSkippedFailed:
		result = &Result{Skipped: true, Message: res.Reason}
	case releaseauth.OutcomeAlreadyApplied:
		result, err = m.verifyAlreadyApplied(ctx, st)
	case releaseauth.OutcomeAuthorized:
		result, err = m.deployTransaction(ctx, st, res)
	default:
		return nil, fmt.Errorf("unknown verify outcome %q", string(res.Outcome))
	}
	if err != nil {
		return result, err
	}
	id := res.Manifest.ReleaseID
	if (id == st.ActiveReleaseID || st.IsFailedRelease(id)) && (st.LastETag != etag || st.LastPolledReleaseID != id) {
		st.LastETag, st.LastPolledReleaseID = etag, id
		if err := st.Save(m.Paths.StateFile, m.now()); err != nil {
			return nil, fmt.Errorf("persist terminal release ETag: %w", err)
		}
	}
	return result, nil
}

func releaseIDOf(res *releaseauth.VerifyResult) string {
	if res == nil || res.Manifest == nil {
		return ""
	}
	return res.Manifest.ReleaseID
}

// verifyAlreadyApplied 落实 §二.5：同 release 同哈希必须先核容器与路由健康，
// 才能以退出码 0 幂等返回（DEP06），否则按共享 DB 断连/需人工分类。
func (m *Machine) verifyAlreadyApplied(ctx context.Context, st *State) (*Result, error) {
	if st.ActiveSlot == "" {
		return &Result{Code: releaseauth.ErrCodeManifestUnauthorized,
			Message: "manifest claims applied but local state has no active slot"}, nil
	}
	start := m.now()
	localErr := m.Prober.LocalReady(ctx, st.ActiveSlot)
	var ver VersionInfo
	var verErr error
	if localErr == nil {
		ver, verErr = m.Prober.LocalVersion(ctx, st.ActiveSlot)
	}
	extErr := m.Prober.ExternalReady(ctx)
	var extVer VersionInfo
	var extVerErr error
	if extErr == nil {
		extVer, extVerErr = m.Prober.ExternalVersion(ctx)
	}
	healthy := localErr == nil && verErr == nil && ver.SourceSha == st.ActiveSourceSHA &&
		extErr == nil && extVerErr == nil && extVer.SourceSha == st.ActiveSourceSHA
	dur := m.now().Sub(start)
	if healthy {
		_ = m.Events.Emit(m.now(), st.ActiveReleaseID, StepAlreadyAppliedCheck, EventStatusSuccess, dur, "",
			releaseauth.ErrCodeAlreadyApplied+": active slot + external route verified healthy, zero side effects")
		return &Result{AlreadyApplied: true, Message: fmt.Sprintf(
			"ALREADY_APPLIED release %s generation %d verified healthy (manifest_hash %s)",
			st.ActiveReleaseID, st.ActiveGeneration, st.ActiveManifestHash)}, nil
	}
	if !m.isStateless() {
		readErr := m.Prober.LocalRead(ctx, st.ActiveSlot)
		if (localErr != nil && probeKind(localErr) == ProbeUnhealthy) ||
			(readErr != nil && probeKind(readErr) == ProbeUnhealthy) {
			msg := fmt.Sprintf("shared PostgreSQL appears down while verifying applied release %s: local= %v; read= %v; external= %v", st.ActiveReleaseID, localErr, readErr, extErr)
			_ = m.Events.Emit(m.now(), st.ActiveReleaseID, StepAlreadyAppliedCheck, EventStatusFailed, dur,
				releaseauth.ErrCodeDependencyDBDown, msg)
			m.sendAlarm(ctx, st.ActiveReleaseID, releaseauth.ErrCodeDependencyDBDown, msg)
			return &Result{Code: releaseauth.ErrCodeDependencyDBDown, Message: msg}, nil
		}
	}
	msg := fmt.Sprintf("active deployment %s unhealthy during already-applied verify: local=%v version=%v external=%v",
		st.ActiveReleaseID, localErr, verErr, extErr)
	_ = m.Events.Emit(m.now(), st.ActiveReleaseID, StepAlreadyAppliedCheck, EventStatusFailed, dur,
		releaseauth.ErrCodeManualRequired, msg)
	return m.freezeManualRequired(ctx, st, st.ActiveReleaseID, msg)
}

// freezeManualRequired 冻结自动轮询并告警（P0）。
func (m *Machine) freezeManualRequired(ctx context.Context, st *State, releaseID, reason string) (*Result, error) {
	st.ManualRequired = true
	st.ManualRequiredReason = reason
	if err := st.Save(m.Paths.StateFile, m.now()); err != nil {
		return nil, fmt.Errorf("persist manual_required: %w", err)
	}
	m.sendAlarm(ctx, releaseID, releaseauth.ErrCodeManualRequired, reason)
	return &Result{Code: releaseauth.ErrCodeManualRequired, Message: reason}, nil
}

// resolveActiveSlot 推导当前活跃槽位：state → Caddy 实际上游 → 默认 blue。
func (m *Machine) resolveActiveSlot(ctx context.Context, st *State) (Slot, bool, error) {
	if st.ActiveSlot != "" {
		return st.ActiveSlot, st.ActiveReleaseID != "", nil
	}
	port, ok, err := m.Caddy.CurrentUpstream(ctx)
	if err != nil {
		return "", false, err
	}
	if ok {
		if slot, isSlot := m.Paths.SlotFromPort(port); isSlot {
			return slot, true, nil
		}
		return "", false, fmt.Errorf("caddy upstream port %d is not a known slot", port)
	}
	return SlotBlue, false, nil // 首次部署：blue 为回退占位，目标为 green
}

// deployTransaction 驱动 §三 八阶段正向执行。
func (m *Machine) deployTransaction(ctx context.Context, st *State, res *releaseauth.VerifyResult) (*Result, error) {
	manifest := res.Manifest
	activeSlot, hadActive, err := m.resolveActiveSlot(ctx, st)
	if err != nil {
		return &Result{Code: releaseauth.ErrCodePreflightFailed, Message: "resolve active slot: " + err.Error()}, nil
	}
	targetSlot := OtherSlot(activeSlot)

	j := NewJournal(manifest.ReleaseID, manifest.Generation, res.ManifestHash, activeSlot, targetSlot,
		manifest.Image, manifest.SourceSha, manifest.MigrationMode, int(manifest.MigrationTargetVersion), m.now())
	if !hadActive {
		j.PreviousSlot = ""
	}
	if err := j.Save(m.Paths.JournalFile, m.now()); err != nil {
		return nil, fmt.Errorf("persist journal (Validated): %w", err)
	}
	_ = m.Events.Emit(m.now(), manifest.ReleaseID, StepVerifyAuthorization, EventStatusInfo, 0, "",
		fmt.Sprintf("transaction open: target=%s image=%s phase=Validated", targetSlot, manifest.Image))

	// ---- Prepared：磁盘/Inode/端口预检 + 精确 digest 拉取 ----
	j.Phase = PhasePrepared
	if err := j.Save(m.Paths.JournalFile, m.now()); err != nil {
		return nil, err
	}
	pStart := m.now()
	preflightDetail, ownedTarget, pfErr := m.preflight(ctx, targetSlot)
	if pfErr != nil {
		_ = m.Events.Emit(m.now(), manifest.ReleaseID, StepPreflightCheck, EventStatusFailed, m.now().Sub(pStart),
			releaseauth.ErrCodePreflightFailed, pfErr.Error())
		_ = j.finish(m.Paths.JournalFile, m.now())
		return &Result{Code: releaseauth.ErrCodePreflightFailed, Message: pfErr.Error()}, nil
	}
	if err := m.Docker.PullImage(ctx, manifest.Image); err != nil {
		_ = m.Events.Emit(m.now(), manifest.ReleaseID, StepPullImage, EventStatusFailed, m.now().Sub(pStart),
			releaseauth.ErrCodeImagePullFailed, err.Error())
		_ = j.finish(m.Paths.JournalFile, m.now())
		return &Result{Code: releaseauth.ErrCodeImagePullFailed, Message: "image pull failed: " + err.Error()}, nil
	}
	portDetail := fmt.Sprintf("target slot %s local port %d free", targetSlot, m.Paths.SlotPort(targetSlot))
	if ownedTarget {
		portDetail = fmt.Sprintf("target slot %s owned by previous release; compose recreates it", targetSlot)
	}
	_ = m.Events.Emit(m.now(), manifest.ReleaseID, StepPreflightCheck, EventStatusSuccess, m.now().Sub(pStart), "",
		fmt.Sprintf("disk ok%s, %s", preflightDetail, portDetail))
	_ = m.Events.Emit(m.now(), manifest.ReleaseID, StepPullImage, EventStatusSuccess, 0, "",
		"pulled exact digest "+manifest.Image)

	// ---- Migrating ----
	j.Phase = PhaseMigrating
	if err := j.Save(m.Paths.JournalFile, m.now()); err != nil {
		return nil, err
	}
	if res := m.migrationGate(ctx, st, j, manifest, hadActive); res != nil {
		return res, nil
	}

	// ---- CandidateReady ----
	j.Phase = PhaseCandidateReady
	if err := j.Save(m.Paths.JournalFile, m.now()); err != nil {
		return nil, err
	}
	if res := m.candidatePhase(ctx, st, j, manifest); res != nil {
		return res, nil
	}

	// ---- Switching ----
	return m.switchAndObserve(ctx, st, j, manifest)
}

// 扩展迁移独立于流量提交。先持久化完成标记，再更新版本，崩溃后可从 WAL 重放。
func (m *Machine) recordMigration(st *State, j *Journal) error {
	if !j.MigrationCompleted || j.MigrationMode != releaseauth.MigrationExpand || j.MigrationTargetVersion <= st.AppliedSchemaVersion {
		return nil
	}
	st.AppliedSchemaVersion = j.MigrationTargetVersion
	return st.Save(m.Paths.StateFile, m.now())
}

// migrationGate 执行 §三 Migrating 行（备份门禁 → 一次性迁移 → 旧槽位复验）。
func (m *Machine) migrationGate(ctx context.Context, st *State, j *Journal, manifest *releaseauth.Manifest, hadActive bool) *Result {
	if !manifest.IsExpand() {
		// none 模式：Deployer 记账的新 schema 版本必须与请求完全一致（校验无待跑迁移）。
		if int64(st.AppliedSchemaVersion) != manifest.MigrationTargetVersion {
			msg := fmt.Sprintf("none-mode release expects schema_version %d but host applied %d (pending migrations exist)",
				manifest.MigrationTargetVersion, st.AppliedSchemaVersion)
			_ = m.Events.Emit(m.now(), manifest.ReleaseID, StepNoneModeSchemaCheck, EventStatusFailed, 0,
				releaseauth.ErrCodeManifestUnauthorized, msg)
			_ = j.finish(m.Paths.JournalFile, m.now())
			return &Result{Code: releaseauth.ErrCodeManifestUnauthorized, Message: msg}
		}
		_ = m.Events.Emit(m.now(), manifest.ReleaseID, StepNoneModeSchemaCheck, EventStatusSuccess, 0, "",
			fmt.Sprintf("none-mode verified: no pending migrations (schema_version=%d)", st.AppliedSchemaVersion))
		return nil
	}

	bStart := m.now()
	if err := m.Backup.Run(ctx); err != nil {
		_ = m.Events.Emit(m.now(), manifest.ReleaseID, StepRunBackupGate, EventStatusFailed, m.now().Sub(bStart),
			releaseauth.ErrCodeBackupGateFailed, err.Error())
		_ = j.finish(m.Paths.JournalFile, m.now())
		msg := "pre-migration backup gate failed: " + err.Error()
		m.sendAlarm(ctx, manifest.ReleaseID, releaseauth.ErrCodeBackupGateFailed, msg)
		return &Result{Code: releaseauth.ErrCodeBackupGateFailed, Message: msg}
	}
	_ = m.Events.Emit(m.now(), manifest.ReleaseID, StepRunBackupGate, EventStatusSuccess, m.now().Sub(bStart), "",
		"fast logical backup completed before expand migration")

	mStart := m.now()
	exitCode, err := m.Docker.ComposeRunMigrator(ctx, m.Paths.MigrateTemplate, map[string]string{
		EnvAppImage:               manifest.Image,
		EnvConfigRevision:         manifest.ConfigRevision,
		EnvMigrationTargetVersion: fmt.Sprintf("%d", manifest.MigrationTargetVersion),
		EnvMigrationsSHA256:       manifest.MigrationsSha256,
		EnvReleaseID:              manifest.ReleaseID,
		EnvConfigDir:              m.Paths.ConfigDir,
		EnvSecretsDir:             m.Paths.SecretsDir,
		EnvDBNetwork:              m.Paths.DBNetwork,
	})
	mDur := m.now().Sub(mStart)
	if err != nil && exitCode == 0 {
		// 迁移容器启动失败（模板缺失/compose 不可用等）
		_ = m.Events.Emit(m.now(), manifest.ReleaseID, StepRunExpandMigration, EventStatusFailed, mDur,
			releaseauth.ErrCodeMigrationFailed, "migrator run failed to start: "+err.Error())
		_ = j.finish(m.Paths.JournalFile, m.now())
		m.sendAlarm(ctx, manifest.ReleaseID, releaseauth.ErrCodeMigrationFailed, "migrator failed to start: "+err.Error())
		return &Result{Code: releaseauth.ErrCodeMigrationFailed, Message: err.Error()}
	}
	if exitCode != 0 {
		errCode, contracted := releaseauth.MigrationExitCodeToErrCode(exitCode)
		// 先落盘再动作：崩溃窗口内 reconcile 仍可凭 journal 隔离该 release。
		// 只持久化契约内的 41–44：journal 的 migration_exit_code 只允许
		// {0,41,42,43,44}，把 compose/app 的意外退出码（如 1）写进去会让
		// 下一次 LoadJournal 直接 ERR_STATE_DAMAGED —— 一次失败迁移就能把宿主
		// 锁死到人工删 journal。意外退出码按 ERR_MIGRATION_FAILED 归类，
		// 隔离动作仍由后面的 quarantine（落 state）保证不重试。
		if contracted {
			j.MigrationExitCode = exitCode
		}
		if err := j.Save(m.Paths.JournalFile, m.now()); err != nil {
			// 保存失败时仍继续走隔离路径，保留内存态裁定。
		}
		msg := fmt.Sprintf("migrator exited %d (%s)", exitCode, errCode)
		_ = m.Events.Emit(m.now(), manifest.ReleaseID, StepRunExpandMigration, EventStatusFailed, mDur, errCode, msg)
		_ = j.finish(m.Paths.JournalFile, m.now())
		// 41/44 与清单/发布绑定相关 → 隔离本次 release；43（漂移）与 42（锁忙）为环境态，同样隔离防循环重试。
		m.quarantine(ctx, st, manifest.ReleaseID, errCode, msg)
		m.sendAlarm(ctx, manifest.ReleaseID, errCode, msg)
		return &Result{Code: errCode, Message: msg}
	}
	j.MigrationCompleted = true
	j.MigrationExitCode = 0
	if err := j.Save(m.Paths.JournalFile, m.now()); err != nil {
		return &Result{Code: releaseauth.ErrCodeStateDamaged, Message: "journal save after migration: " + err.Error()}
	}
	if err := m.recordMigration(st, j); err != nil {
		return &Result{Code: releaseauth.ErrCodeStateDamaged, Message: "save migrated schema version: " + err.Error()}
	}
	_ = m.Events.Emit(m.now(), manifest.ReleaseID, StepRunExpandMigration, EventStatusSuccess, mDur, "",
		fmt.Sprintf("expand migrations applied idempotently (target=%d)", manifest.MigrationTargetVersion))

	// 旧槽位（N-1）复验：expand 后旧版本必须依旧读写正常。
	if hadActive && j.PreviousSlot != "" {
		oStart := m.now()
		if err := m.verifySlotServing(ctx, j.PreviousSlot, st.ActiveSourceSHA); err != nil {
			msg := fmt.Sprintf(
				"old active slot N-1 unhealthy after migration (no switch happened; human review required): %v", err)
			_ = m.Events.Emit(m.now(), manifest.ReleaseID, StepVerifyOldSlotHealth, EventStatusFailed, m.now().Sub(oStart),
				releaseauth.ErrCodeManualRequired, msg)
			_ = j.finish(m.Paths.JournalFile, m.now())
			frozen, ferr := m.freezeManualRequired(ctx, st, manifest.ReleaseID,
				"post-migration old-slot verify failed (possible expand compatibility break): "+msg)
			if ferr != nil {
				return &Result{Code: releaseauth.ErrCodeStateDamaged, Message: ferr.Error()}
			}
			return frozen
		}
		_ = m.Events.Emit(m.now(), manifest.ReleaseID, StepVerifyOldSlotHealth, EventStatusSuccess, m.now().Sub(oStart), "",
			fmt.Sprintf("old slot %s serving %s normally after migration", j.PreviousSlot, st.ActiveSourceSHA))
	}
	return nil
}

// verifySlotServing 要求槽位 /readyz + /version(source_sha)，postgres-app 另测 /internal/smoke。
func (m *Machine) verifySlotServing(ctx context.Context, slot Slot, expectSourceSHA string) error {
	if err := m.Prober.LocalReady(ctx, slot); err != nil {
		return err
	}
	ver, err := m.Prober.LocalVersion(ctx, slot)
	if err != nil {
		return err
	}
	if ver.SourceSha != expectSourceSHA && expectSourceSHA != "" {
		return &ProbeError{Kind: ProbeWrongBody, Detail: fmt.Sprintf("slot %s serving %s, expected %s", slot, ver.SourceSha, expectSourceSHA)}
	}
	if m.isStateless() {
		return nil
	}
	return m.Prober.LocalSmoke(ctx, slot)
}

// candidatePhase 拉起非活跃候选槽位并等待 ready。
func (m *Machine) candidatePhase(ctx context.Context, st *State, j *Journal, manifest *releaseauth.Manifest) *Result {
	cStart := m.now()
	err := m.Docker.ComposeDownSlot(ctx, m.slotTemplate(),
		m.Paths.ComposeProject(j.TargetSlot), m.slotEnv(j, "teardown"))
	if err == nil {
		err = m.Docker.ComposeUpSlot(ctx, m.slotTemplate(), m.Paths.ComposeProject(j.TargetSlot),
			m.slotEnv(j, manifest.ConfigRevision), m.CandidateReadyTimeout)
	}
	if err != nil {
		m.rejectBeforeSwitch(ctx, st, j, manifest, StepStartCandidateSlot, err, releaseauth.ErrCodeCandidateRejected)
		return &Result{Code: releaseauth.ErrCodeCandidateRejected, Message: "candidate slot failed to start: " + err.Error()}
	}
	if err := m.waitCandidateReady(ctx, j.TargetSlot, manifest.SourceSha); err != nil {
		m.rejectBeforeSwitch(ctx, st, j, manifest, StepWaitCandidateReady, err, releaseauth.ErrCodeCandidateRejected)
		return &Result{Code: releaseauth.ErrCodeCandidateRejected, Message: "candidate never became ready: " + err.Error()}
	}
	checks := "docker healthy + /readyz + /version + /internal/smoke"
	if m.isStateless() {
		checks = "stateless: /readyz + /version"
	}
	_ = m.Events.Emit(m.now(), manifest.ReleaseID, StepStartCandidateSlot, EventStatusSuccess, m.now().Sub(cStart), "",
		fmt.Sprintf("candidate slot %s up (%s)", j.TargetSlot, checks))
	_ = m.Events.Emit(m.now(), manifest.ReleaseID, StepWaitCandidateReady, EventStatusSuccess, 0, "",
		fmt.Sprintf("candidate %s serving source_sha %s", j.TargetSlot, manifest.SourceSha))
	return nil
}

// waitCandidateReady 轮询候选槽位本地健康。
func (m *Machine) waitCandidateReady(ctx context.Context, slot Slot, expectSourceSHA string) error {
	deadline := m.now().Add(m.CandidateReadyTimeout)
	var lastErr error
	for {
		if err := m.verifySlotServing(ctx, slot, expectSourceSHA); err == nil {
			return nil
		} else {
			lastErr = err
		}
		if m.now().After(deadline) {
			if lastErr == nil {
				return fmt.Errorf("candidate ready deadline %s exceeded before any probe", m.CandidateReadyTimeout)
			}
			return fmt.Errorf("candidate ready deadline %s exceeded: %w", m.CandidateReadyTimeout, lastErr)
		}
		m.sleep(ctx, 2*time.Second)
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
}

// rejectBeforeSwitch：切流前止损（DEP01）— 清理候选、隔离、告警、终结 WAL。
func (m *Machine) rejectBeforeSwitch(ctx context.Context, st *State, j *Journal, manifest *releaseauth.Manifest, step string, err error, errCode string) {
	_ = m.Events.Emit(m.now(), manifest.ReleaseID, step, EventStatusFailed, 0, errCode, err.Error())
	m.teardownCandidate(ctx, j)
	m.clearConsumedPrevious(st, j)
	m.quarantine(ctx, st, manifest.ReleaseID, errCode, err.Error())
	m.sendAlarm(ctx, manifest.ReleaseID, errCode,
		fmt.Sprintf("candidate %s rejected before switch; live slot untouched: %v", j.TargetSlot, err))
	if err := j.finish(m.Paths.JournalFile, m.now()); err != nil {
		_ = m.Events.Emit(m.now(), manifest.ReleaseID, StepIsolateFailedRelease, EventStatusFailed, 0,
			releaseauth.ErrCodeStateDamaged, "journal finish failed: "+err.Error())
	}
}

// clearConsumedPrevious 清除已被候选替换且随后销毁的 N-1 记账。
func (m *Machine) clearConsumedPrevious(st *State, j *Journal) {
	if st.PreviousSlot != j.TargetSlot {
		return
	}
	st.PreviousSlot = ""
	st.PreviousReleaseID = ""
	st.PreviousManifestHash = ""
	st.PreviousImage = ""
	st.PreviousSourceSHA = ""
	st.PreviousGeneration = 0
	if err := st.Save(m.Paths.StateFile, m.now()); err != nil {
		_ = m.Events.Emit(m.now(), j.ReleaseID, StepIsolateFailedRelease, EventStatusFailed, 0,
			releaseauth.ErrCodeStateDamaged, "persist consumed previous state: "+err.Error())
	}
}

// switchAndObserve：Switching → Switched → 观察窗口 → Committed / 回退。
func (m *Machine) switchAndObserve(ctx context.Context, st *State, j *Journal, manifest *releaseauth.Manifest) (*Result, error) {
	// ---- Switching ----
	j.Phase = PhaseSwitching
	if err := j.Save(m.Paths.JournalFile, m.now()); err != nil {
		return nil, err
	}
	sStart := m.now()
	detectedFault := ""
	if err := m.Caddy.Switch(ctx, m.Paths.SlotPort(j.TargetSlot)); err != nil {
		detectedFault = fmt.Sprintf("caddy switch failed: %v", err)
	} else if err := m.verifyExternalEntry(ctx, manifest.SourceSha, true); err != nil {
		detectedFault = fmt.Sprintf("external entry not serving candidate after switch: %v", err)
	}
	if detectedFault != "" {
		_ = m.Events.Emit(m.now(), manifest.ReleaseID, StepSwitchCaddyRoute, EventStatusFailed, m.now().Sub(sStart),
			releaseauth.ErrCodeCandidateRolledBack, detectedFault)
		return m.rollbackFlow(ctx, st, j, detectedFault)
	}
	_ = m.Events.Emit(m.now(), manifest.ReleaseID, StepSwitchCaddyRoute, EventStatusSuccess, m.now().Sub(sStart), "",
		fmt.Sprintf("switched upstream 127.0.0.1:%d -> 127.0.0.1:%d",
			m.Paths.SlotPortOr(j.PreviousSlot, m.Paths.SlotPort(j.TargetSlot)), m.Paths.SlotPort(j.TargetSlot)))
	checks := "/readyz + business RW + /internal/smoke=403"
	if m.isStateless() {
		checks = "/readyz + /version + /internal/smoke=403"
	}
	_ = m.Events.Emit(m.now(), manifest.ReleaseID, StepVerifyExternalEntry, EventStatusSuccess, 0, "",
		fmt.Sprintf("external entry serving %s: %s verified", manifest.SourceSha, checks))

	// ---- Switched：60–120s 观察窗口 ----
	j.Phase = PhaseSwitched
	if err := j.Save(m.Paths.JournalFile, m.now()); err != nil {
		return nil, err
	}
	oStart := m.now()
	observed := m.observeWindow(ctx, j)
	dur := m.now().Sub(oStart)
	switch observed {
	case observeInterrupted:
		return nil, ctx.Err()
	case observePassed:
		_ = m.Events.Emit(m.now(), manifest.ReleaseID, StepObserveWindow, EventStatusSuccess, dur, "",
			fmt.Sprintf("observation window %s passed: external healthy each %s poll", m.ObservedWindow, m.WindowPollInterval))
	case observeDBDown:
		msg := "shared PostgreSQL down during observation window; refusing blind traffic flip (candidate remains routed)"
		_ = m.Events.Emit(m.now(), manifest.ReleaseID, StepObserveWindow, EventStatusFailed, dur,
			releaseauth.ErrCodeDependencyDBDown, msg)
		// 路由已切换但 state 尚未提交；保留 Switched WAL 供依赖恢复后继续收敛。
		m.sendAlarm(ctx, manifest.ReleaseID, releaseauth.ErrCodeDependencyDBDown, msg)
		return &Result{Code: releaseauth.ErrCodeDependencyDBDown, Message: msg}, nil
	case observeCandidateFault:
		_ = m.Events.Emit(m.now(), manifest.ReleaseID, StepObserveWindow, EventStatusFailed, dur,
			releaseauth.ErrCodeCandidateRolledBack, "candidate fault detected inside observation window")
		return m.rollbackFlow(ctx, st, j,
			"observation window detected candidate fault")
	}
	return m.commitTransaction(ctx, st, j)
}

// PortOr 为空槽位占位（仅用于事件文本）。
func (s Slot) PortOr(fallback int) int {
	if s.Validate() == nil {
		return s.Port()
	}
	return fallback
}

type observeOutcome int

const (
	observePassed observeOutcome = iota
	observeDBDown
	observeCandidateFault
	observeInterrupted
)

// observeWindow 轮询 /readyz 和 /internal 封禁，postgres-app 另测业务读并区分共享数据库故障。
func (m *Machine) observeWindow(ctx context.Context, j *Journal) observeOutcome {
	windowStart := m.now()
	stateless := m.isStateless()
	for {
		extErr := m.Prober.ExternalReady(ctx)
		if extErr == nil && !stateless {
			extErr = m.Prober.ExternalBusinessRead(ctx)
		}
		if extErr == nil {
			extErr = m.Prober.ExternalInternalBlocked(ctx)
		}
		if stateless && ctx.Err() != nil {
			return observeInterrupted
		}
		if extErr != nil {
			if j.PreviousSlot == "" {
				return observeCandidateFault // 无历史版本可比对：按候选故障处置
			}
			oldReady := m.Prober.LocalReady(ctx, j.PreviousSlot)
			if stateless {
				// 无共享 DB，旧槽位恢复结果由 rollbackFlow 在切回后裁定。
				return observeCandidateFault
			}
			oldRead := m.Prober.LocalRead(ctx, j.PreviousSlot)
			if oldReady == nil && oldRead == nil {
				return observeCandidateFault // 旧槽位健康 → 候选版本故障
			}
			return observeDBDown // 旧槽位同样不健康 → 共享 DB 判定
		}
		if m.now().Sub(windowStart) >= m.ObservedWindow {
			return observePassed
		}
		m.sleep(ctx, m.WindowPollInterval)
		if ctx.Err() != nil {
			if stateless {
				return observeInterrupted
			}
			return observeDBDown // 上下文取消按依赖中断处理而非误回退
		}
	}
}

// verifyExternalEntry 经真实外部入口全量核验（切流后、观察窗口入口）。
func (m *Machine) verifyExternalEntry(ctx context.Context, expectSourceSHA string, withWrite bool) error {
	if err := m.Prober.ExternalReady(ctx); err != nil {
		return err
	}
	ver, err := m.Prober.ExternalVersion(ctx)
	if err != nil {
		return err
	}
	if ver.SourceSha != expectSourceSHA {
		return &ProbeError{Kind: ProbeWrongBody, Detail: fmt.Sprintf("external serving %s, expected %s", ver.SourceSha, expectSourceSHA)}
	}
	if !m.isStateless() {
		if withWrite {
			if err := m.Prober.ExternalBusinessWrite(ctx); err != nil {
				return err
			}
		}
		if err := m.Prober.ExternalBusinessRead(ctx); err != nil {
			return err
		}
	}
	return m.Prober.ExternalInternalBlocked(ctx)
}

// commitTransaction：原子翻转 state.json →（幂等）终结 WAL Committed →
// 清理脱离 active/previous 双版本角色的旧镜像。
//
// 崩溃窗口语义：state 翻转成功后 journal 仍处 Switched 的崩溃，由
// Reconcile(Switched) 重入本函数幂等收敛（ActiveReleaseID == ReleaseID
// 时跳过翻转，仅补写 journal 与镜像清理）。
func (m *Machine) commitTransaction(ctx context.Context, st *State, j *Journal) (*Result, error) {
	if st.ActiveReleaseID != j.ReleaseID {
		// flipped: 被置换出 previous 角色的镜像（仅翻转前已知）。
		displaced := st.PreviousImage
		st.PreviousSlot = st.ActiveSlot
		st.PreviousReleaseID = st.ActiveReleaseID
		st.PreviousManifestHash = st.ActiveManifestHash
		st.PreviousImage = st.ActiveImage
		st.PreviousSourceSHA = st.ActiveSourceSHA
		st.PreviousGeneration = st.ActiveGeneration
		st.ActiveSlot = j.TargetSlot
		st.ActiveReleaseID = j.ReleaseID
		st.ActiveManifestHash = j.ManifestHash
		st.ActiveImage = j.TargetImage
		st.ActiveSourceSHA = j.TargetSourceSHA
		st.ActiveGeneration = j.Generation
		st.LastSuccessfulGeneration = j.Generation
		// 兼容旧版 Switched 日志，提交时不允许将已应用版本倒退。
		st.AppliedSchemaVersion = max(st.AppliedSchemaVersion, j.MigrationTargetVersion)
		st.ManualRequired = false // --force 成功部署即解除冻结
		st.ManualRequiredReason = ""
		if err := st.Save(m.Paths.StateFile, m.now()); err != nil {
			return nil, fmt.Errorf("state commit: %w", err)
		}
		_ = m.Events.Emit(m.now(), j.ReleaseID, StepCommitState, EventStatusSuccess, 0, "",
			fmt.Sprintf("state flipped: active=%s gen=%d, previous=%s gen=%d",
				st.ActiveSlot, st.ActiveGeneration, st.PreviousSlot, st.PreviousGeneration))
		// 镜像清理：严格保留 active 与 previous 两版 digest。
		m.pruneDisplacedImage(ctx, displaced, j.TargetImage, st.PreviousImage)
	}
	j.Phase = PhaseCommitted
	j.InProgress = false
	if err := j.Save(m.Paths.JournalFile, m.now()); err != nil {
		return nil, fmt.Errorf("journal Committed save: %w", err)
	}
	return &Result{Message: fmt.Sprintf(
		"deployed release %s (generation %d) on slot %s; observation window passed; state committed",
		j.ReleaseID, j.Generation, j.TargetSlot)}, nil
}

// pruneDisplacedImage 仅移除脱离 active/previous 角色的旧 digest。
func (m *Machine) pruneDisplacedImage(ctx context.Context, displaced string, keep ...string) {
	if displaced == "" {
		return
	}
	for _, k := range keep {
		if k == displaced {
			return
		}
	}
	if err := m.Docker.RemoveImage(ctx, displaced); err != nil {
		_ = m.Events.Emit(m.now(), "", StepPruneImages, EventStatusFailed, 0,
			releaseauth.ErrCodePreflightFailed, "prune displaced image failed (non-fatal): "+err.Error())
		return
	}
	_ = m.Events.Emit(m.now(), "", StepPruneImages, EventStatusSuccess, 0, "",
		"pruned displaced image "+displaced+" (active/previous digests preserved)")
}

// slotEnv 为 up/down 提供模板插值。down 仅解析配置路径，使用非空占位 revision。
func (m *Machine) slotEnv(j *Journal, revision string) map[string]string {
	env := map[string]string{
		EnvAppImage:       j.TargetImage,
		EnvSlotPort:       fmt.Sprintf("%d", m.Paths.SlotPort(j.TargetSlot)),
		EnvConfigRevision: revision,
		EnvConfigDir:      m.Paths.ConfigDir,
	}
	if !m.isStateless() {
		env[EnvSecretsDir] = m.Paths.SecretsDir
		env[EnvDBNetwork] = m.Paths.DBNetwork
	}
	return env
}

// teardownCandidate 清理候选槽位容器（compose down，幂等）。
func (m *Machine) teardownCandidate(ctx context.Context, j *Journal) {
	if err := m.Docker.ComposeDownSlot(ctx, m.slotTemplate(), m.Paths.ComposeProject(j.TargetSlot),
		m.slotEnv(j, "teardown")); err != nil {
		_ = m.Events.Emit(m.now(), j.ReleaseID, StepTeardownCandidate, EventStatusFailed, 0,
			releaseauth.ErrCodeCandidateRolledBack, "compose down candidate failed (non-fatal): "+err.Error())
		return
	}
	_ = m.Events.Emit(m.now(), j.ReleaseID, StepTeardownCandidate, EventStatusSuccess, 0, "",
		fmt.Sprintf("candidate slot %s torn down", j.TargetSlot))
}

// quarantine 将 release 计入失败隔离列表（幂等）并落事件。
func (m *Machine) quarantine(ctx context.Context, st *State, releaseID, errCode, detail string) {
	if st.QuarantineFailed(releaseID) {
		if err := st.Save(m.Paths.StateFile, m.now()); err != nil {
			_ = m.Events.Emit(m.now(), releaseID, StepIsolateFailedRelease, EventStatusFailed, 0,
				releaseauth.ErrCodeStateDamaged, "persist failed-release isolation failed: "+err.Error())
		}
		_ = m.Events.Emit(m.now(), releaseID, StepIsolateFailedRelease, EventStatusSuccess, 0, errCode,
			"release isolated into failed_release_ids (timer will skip it): "+detail)
	} else {
		_ = m.Events.Emit(m.now(), releaseID, StepIsolateFailedRelease, EventStatusSkipped, 0, "",
			"release already isolated: "+detail)
	}
}

// inodeShortfall 判断 inode 是否真的不足。btrfs（以及部分无 inode 限额的
// 文件系统）不在 Statfs 里报 inode 总量（Files==0），此时 inode 不是可耗尽
// 资源，按最小余量判死会让正常宿主永远无法发布。仅当文件系统声明了 inode
// 总数时才执行余量校验（其余情况如实标记为 n/a，不当作 ok）。
func inodeShortfall(fs *syscall.Statfs_t, min uint64) (free uint64, short bool) {
	if fs.Files == 0 {
		return 0, false
	}
	free = uint64(fs.Ffree)
	return free, free < min
}

// preflightResources 只做磁盘/Inode 余量判定（不含端口探测）。
func (m *Machine) preflightResources() (string, error) {
	var fs syscall.Statfs_t
	if err := syscall.Statfs(m.Paths.DiskCheckRoot, &fs); err != nil {
		return "", fmt.Errorf("statfs %s: %w", m.Paths.DiskCheckRoot, err)
	}
	freeBytes := uint64(fs.Bavail) * uint64(fs.Bsize)
	if freeBytes < m.MinFreeBytes {
		return "", fmt.Errorf("disk free %d bytes below required %d on %s", freeBytes, m.MinFreeBytes, m.Paths.DiskCheckRoot)
	}
	detail := fmt.Sprintf(", inode ok (min %d)", m.MinFreeInodes)
	if fs.Files == 0 {
		detail = ", inode n/a (filesystem reports no inode limit)"
	} else if freeInodes, short := inodeShortfall(&fs, m.MinFreeInodes); short {
		return "", fmt.Errorf("inode free %d below required %d on %s", freeInodes, m.MinFreeInodes, m.Paths.DiskCheckRoot)
	}
	return detail, nil
}

// preflight：磁盘/Inode 余量 + 非活跃槽位端口空闲（DEP03）。
// 端口已占用时只接受目标槽位自己的 compose project，其他占用必须失败。
func (m *Machine) preflight(ctx context.Context, target Slot) (string, bool, error) {
	detail, err := m.preflightResources()
	if err != nil {
		return "", false, err
	}
	listen := m.ListenPort
	if listen == nil {
		listen = func(port int) (io.Closer, error) {
			return net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		}
	}
	ln, listenErr := listen(m.Paths.SlotPort(target))
	if listenErr == nil {
		return detail, false, ln.Close()
	}
	project, err := m.Docker.PortProject(ctx, m.Paths.SlotPort(target))
	if err != nil {
		return "", false, fmt.Errorf("inspect target slot %s port %d owner: %w", target, m.Paths.SlotPort(target), err)
	}
	if project == m.Paths.ComposeProject(target) {
		return detail, true, nil
	}
	return "", false, fmt.Errorf("target slot %s port %d not free: %w", target, m.Paths.SlotPort(target), listenErr)
}
