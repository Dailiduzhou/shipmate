package builder

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Dailiduzhou/shipmate/internal/sandbox"
)

// jobRecord 是作业目录内的崩溃恢复记录（Reconcile 依据它回收容器/网络）。
type jobRecord struct {
	ID             string `json:"id"`
	SessionID      string `json:"session_id"`
	SnapshotID     string `json:"snapshot_id"`
	Preset         string `json:"preset"`
	IdempotencyKey string `json:"idempotency_key"`
	Status         string `json:"status"`
	Stage          string `json:"stage"`
	AppContainer   string `json:"app_container"`
	PGContainer    string `json:"pg_container"`
	Network        string `json:"network"`
	ErrCode        string `json:"err_code"`
	Message        string `json:"message"`
	UpdatedAt      string `json:"updated_at"`
}

const (
	defaultLogTailCap = 64 << 10
	pollInterval      = 100 * time.Millisecond
)

type job struct {
	id     JobID
	spec   BuildSpec
	preset Preset
	dir    string
	image  string

	mu        sync.Mutex
	status    JobStatus
	stage     string
	checks    []CheckResult
	log       []byte
	errCode   string
	message   string
	exitCode  int
	app       string
	pg        string
	network   string
	startedAt time.Time

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}

	// pendingStatus 在收尾清理完成后才翻转为终态：Status 一旦报告终态，
	// 容器/网络/作业目录必然已销毁（避免"终态但残留"的观测窗口）。
	pendingStatus JobStatus
}

func (j *job) setStatus(status JobStatus) {
	j.mu.Lock()
	j.status = status
	j.mu.Unlock()
}

func (j *job) setStage(stage string) {
	j.mu.Lock()
	j.stage = stage
	j.mu.Unlock()
}

func (j *job) setNetwork(name string) {
	j.mu.Lock()
	j.network = name
	j.mu.Unlock()
}

func (j *job) setPostgres(name string) {
	j.mu.Lock()
	j.pg = name
	j.mu.Unlock()
}

func (j *job) setApp(name string) {
	j.mu.Lock()
	j.app = name
	j.mu.Unlock()
}

// capture 追加命令输出到限长日志尾巴（stdout+stderr，超出丢弃最早字节）。
func (j *job) capture(res sandbox.ExecResult) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.log = append(j.log, res.Stdout...)
	j.log = append(j.log, res.Stderr...)
	if len(j.log) > defaultLogTailCap {
		j.log = j.log[len(j.log)-defaultLogTailCap:]
	}
}

func (j *job) addCheck(check CheckKind, passed bool, expected, actual string, started time.Time) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.checks = append(j.checks, CheckResult{
		Check: check, Passed: passed, Expected: expected, Actual: actual,
		DurationMS: time.Since(started).Milliseconds(),
	})
}

func (j *job) terminal() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	switch j.status {
	case JobSucceeded, JobFailed, JobCanceled:
		return true
	}
	return false
}

func (j *job) snapshot() (JobState, BuildResult) {
	j.mu.Lock()
	defer j.mu.Unlock()
	state := JobState{
		ID: j.id, SessionID: j.spec.SessionID, SnapshotID: j.spec.SnapshotID,
		Preset: j.spec.Preset, Status: j.status, Stage: j.stage,
		ExitCode: j.exitCode, StartedAt: j.startedAt,
		ErrCode: j.errCode, Message: j.message,
	}
	if j.status != JobQueued && j.status != JobRunning {
		state.FinishedAt = j.startedAt.Add(0)
	}
	result := BuildResult{
		JobID: j.id, Status: j.status, Checks: append([]CheckResult(nil), j.checks...),
		LogTail: append([]byte(nil), j.log...), SnapshotID: j.spec.SnapshotID,
		Preset: j.spec.Preset, ExitCode: j.exitCode, ErrCode: j.errCode, Message: j.message,
	}
	return state, result
}

// Executor 是 BuildExecutor 的生产实现：作业隔离在 RootDir/jobs/<id>，
// 所有外部命令经注入 Runner（固定 argv，零 shell 拼接）。
type Executor struct {
	cfg    Config
	store  *sandbox.SnapshotStore
	runner Runner

	mu    sync.Mutex
	jobs  map[JobID]*job
	byKey map[string]JobID
}

var _ BuildExecutor = (*Executor)(nil)

// NewExecutor 校验配置并准备快照库与作业根目录（缺项即失败，不猜默认值）。
func NewExecutor(cfg Config) (*Executor, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	store := cfg.SnapshotStore
	if store == nil {
		var err error
		store, err = sandbox.NewSnapshotStore(filepath.Join(cfg.RootDir, "snapshots"), cfg.SnapshotLimits)
		if err != nil {
			return nil, fmt.Errorf("builder: open snapshot store: %w", err)
		}
	}
	if err := os.MkdirAll(filepath.Join(cfg.RootDir, "jobs"), 0o700); err != nil {
		return nil, fmt.Errorf("builder: create jobs root: %w", err)
	}
	return &Executor{cfg: cfg, store: store, runner: ExecRunner{},
		jobs: map[JobID]*job{}, byKey: map[string]JobID{}}, nil
}

// SnapshotStore 暴露快照库（测试与守护端登记快照使用）。
func (e *Executor) SnapshotStore() *sandbox.SnapshotStore { return e.store }

// Submit 登记并异步执行一次构建；同一 (session,snapshot,preset,idempotency_key)
// 幂等返回既有 JobID，且不会二次解包快照。
func (e *Executor) Submit(ctx context.Context, spec BuildSpec) (JobID, error) {
	preset, ok := e.cfg.Presets[spec.Preset]
	if !ok {
		return "", fmt.Errorf("%w: unknown preset %q", ErrInvalidSpec, spec.Preset)
	}
	switch {
	case !sessionIDRe.MatchString(spec.SessionID):
		return "", fmt.Errorf("%w: invalid session id", ErrInvalidSpec)
	case spec.SnapshotID == "":
		return "", fmt.Errorf("%w: snapshot id is required", ErrInvalidSpec)
	case strings.TrimSpace(spec.IdempotencyKey) == "":
		return "", fmt.Errorf("%w: idempotency key is required", ErrInvalidSpec)
	}

	key := strings.Join([]string{spec.SessionID, spec.SnapshotID, spec.Preset, spec.IdempotencyKey}, "|")
	// 预留、解包与登记处于同一临界区：并发重复提交只能在首个作业登记后
	// 观察到 byKey，不能各自解包并启动第二份构建。
	e.mu.Lock()
	defer e.mu.Unlock()
	if id, exists := e.byKey[key]; exists {
		return id, nil
	}

	// 会话归属 + 归档完整性校验（跨会话引用在此失败，先于任何副作用）。
	archive, _, err := e.store.Open(spec.SessionID, spec.SnapshotID)
	if err != nil {
		return "", err
	}

	id := newJobID()
	dir := filepath.Join(e.cfg.RootDir, "jobs", string(id))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("builder: create job dir: %w", err)
	}
	contextDir := filepath.Join(dir, "context")
	if _, err := sandbox.ExtractSanitizedArchive(contextDir, archive, e.cfg.SnapshotLimits); err != nil {
		_ = os.RemoveAll(dir)
		return "", fmt.Errorf("builder: extract snapshot: %w", err)
	}

	baseCtx, baseCancel := context.WithCancel(context.Background())
	jctx, deadlineCancel := context.WithDeadline(baseCtx, time.Now().Add(e.cfg.JobDeadline))
	cancel := func() { deadlineCancel(); baseCancel() }
	j := &job{
		id: id, spec: spec, preset: preset, dir: dir, image: e.cfg.CandidateImage(spec.SnapshotID, string(id)),
		status: JobQueued, stage: "queued", startedAt: time.Now(),
		ctx: jctx, cancel: cancel, done: make(chan struct{}),
	}

	e.jobs[id] = j
	e.byKey[key] = id
	e.persist(j)

	go e.run(j)
	return id, nil
}

func (e *Executor) lookup(id JobID) (*job, error) {
	e.mu.Lock()
	j, ok := e.jobs[id]
	e.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	return j, nil
}

// Status 返回作业状态。
func (e *Executor) Status(_ context.Context, id JobID) (JobState, error) {
	j, err := e.lookup(id)
	if err != nil {
		return JobState{}, err
	}
	state, _ := j.snapshot()
	return state, nil
}

// Result 返回作业结论（未终结时 Status 仍为 running，调用方必须按状态判定）。
func (e *Executor) Result(_ context.Context, id JobID) (BuildResult, error) {
	j, err := e.lookup(id)
	if err != nil {
		return BuildResult{}, err
	}
	_, result := j.snapshot()
	return result, nil
}

// Cancel 取消作业并等待清理完成（容器/网络/作业目录）。
func (e *Executor) Cancel(ctx context.Context, id JobID) error {
	j, err := e.lookup(id)
	if err != nil {
		return err
	}
	if j.terminal() {
		return nil
	}
	j.cancel()
	select {
	case <-j.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (e *Executor) run(j *job) {
	defer close(j.done)
	defer e.finish(j)
	j.setStatus(JobRunning)
	j.setStage("build")
	if err := e.buildStage(j); err != nil {
		e.fail(j, ErrCodeBuildFailed, err)
		return
	}
	j.setStage("checks")
	if err := e.checksStage(j); err != nil {
		e.fail(j, ErrCodeContractFailed, err)
		return
	}
	j.mu.Lock()
	j.pendingStatus = JobSucceeded
	j.stage = "done"
	j.mu.Unlock()
}

func (e *Executor) fail(j *job, code string, err error) {
	canceled := errors.Is(err, context.Canceled) || errors.Is(j.ctx.Err(), context.Canceled)
	status := JobFailed
	if canceled {
		status = JobCanceled
		code = ErrCodeBuildCanceled
	}
	j.mu.Lock()
	j.pendingStatus = status
	j.errCode = code
	j.message = err.Error()
	j.mu.Unlock()
}

// finish 是唯一的收尾路径：销毁容器/网络/作业目录并落终态记录（跨任务零残留）。
func (e *Executor) finish(j *job) {
	e.cleanup(j)
	j.mu.Lock()
	if j.pendingStatus != "" {
		j.status = j.pendingStatus
	}
	j.mu.Unlock()
	e.persist(j)
}

func (e *Executor) cleanup(j *job) {
	j.mu.Lock()
	app, pg, network := j.app, j.pg, j.network
	j.mu.Unlock()
	ctx := context.Background()
	if app != "" {
		_, _ = e.runner.Run(ctx, []string{e.cfg.DockerBinary, "rm", "-f", app}, e.cfg.JobBudget)
	}
	if pg != "" {
		_, _ = e.runner.Run(ctx, []string{e.cfg.DockerBinary, "rm", "-f", pg}, e.cfg.JobBudget)
	}
	if network != "" {
		_, _ = e.runner.Run(ctx, []string{e.cfg.DockerBinary, "network", "rm", network}, e.cfg.JobBudget)
	}
	_ = os.RemoveAll(j.dir)
}

func (e *Executor) persist(j *job) {
	j.mu.Lock()
	rec := jobRecord{
		ID: string(j.id), SessionID: j.spec.SessionID, SnapshotID: j.spec.SnapshotID,
		Preset: j.spec.Preset, IdempotencyKey: j.spec.IdempotencyKey,
		Status: string(j.status), Stage: j.stage, AppContainer: j.app,
		PGContainer: j.pg, Network: j.network, ErrCode: j.errCode, Message: j.message,
		UpdatedAt: time.Now().UTC().Format(time.RFC3339),
	}
	j.mu.Unlock()
	raw, err := json.Marshal(rec)
	if err != nil {
		return
	}
	_ = sandbox.AtomicWriteFile(filepath.Join(j.dir, "job.json"), raw, 0o600)
}

// Reconcile 回收崩溃遗留的作业目录、容器与网络（启动时与周期任务调用）。
func (e *Executor) Reconcile(ctx context.Context) (OrphanCleanupResults, error) {
	var out OrphanCleanupResults
	jobsRoot := filepath.Join(e.cfg.RootDir, "jobs")
	entries, err := os.ReadDir(jobsRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return out, nil
		}
		return out, err
	}
	e.mu.Lock()
	live := make(map[JobID]bool, len(e.jobs))
	for id := range e.jobs {
		live[id] = true
	}
	e.mu.Unlock()

	for _, entry := range entries {
		if !entry.IsDir() || live[JobID(entry.Name())] {
			continue
		}
		dir := filepath.Join(jobsRoot, entry.Name())
		raw, rerr := os.ReadFile(filepath.Join(dir, "job.json"))
		if rerr == nil {
			var rec jobRecord
			if json.Unmarshal(raw, &rec) == nil {
				for _, name := range []string{rec.AppContainer, rec.PGContainer} {
					if name == "" {
						continue
					}
					if _, err := e.runner.Run(ctx, []string{e.cfg.DockerBinary, "rm", "-f", name}, e.cfg.JobBudget); err != nil {
						out.Failures = append(out.Failures, "rm container "+name+": "+err.Error())
					} else {
						out.RemovedContainers = append(out.RemovedContainers, name)
					}
				}
				if rec.Network != "" {
					if _, err := e.runner.Run(ctx, []string{e.cfg.DockerBinary, "network", "rm", rec.Network}, e.cfg.JobBudget); err != nil {
						out.Failures = append(out.Failures, "rm network "+rec.Network+": "+err.Error())
					} else {
						out.RemovedNetworks = append(out.RemovedNetworks, rec.Network)
					}
				}
			}
		}
		if err := os.RemoveAll(dir); err != nil {
			out.Failures = append(out.Failures, "rm job dir "+dir+": "+err.Error())
			continue
		}
		out.RemovedJobDirs = append(out.RemovedJobDirs, dir)
	}

	// 标签兜底：任何带 shipmate.build 标签的容器/网络都属本执行器。
	if res, err := e.runner.Run(ctx, []string{e.cfg.DockerBinary, "ps", "-aq", "--filter", "label=shipmate.build"}, e.cfg.JobBudget); err == nil {
		for _, line := range strings.Split(strings.TrimSpace(string(res.Stdout)), "\n") {
			id := strings.TrimSpace(line)
			if id == "" {
				continue
			}
			if _, err := e.runner.Run(ctx, []string{e.cfg.DockerBinary, "rm", "-f", id}, e.cfg.JobBudget); err != nil {
				out.Failures = append(out.Failures, "rm orphan container "+id+": "+err.Error())
				continue
			}
			out.RemovedContainers = append(out.RemovedContainers, id)
		}
	}
	if res, err := e.runner.Run(ctx, []string{e.cfg.DockerBinary, "network", "ls", "-q", "--filter", "label=shipmate.build"}, e.cfg.JobBudget); err == nil {
		for _, line := range strings.Split(strings.TrimSpace(string(res.Stdout)), "\n") {
			id := strings.TrimSpace(line)
			if id == "" {
				continue
			}
			if _, err := e.runner.Run(ctx, []string{e.cfg.DockerBinary, "network", "rm", id}, e.cfg.JobBudget); err != nil {
				out.Failures = append(out.Failures, "rm orphan network "+id+": "+err.Error())
				continue
			}
			out.RemovedNetworks = append(out.RemovedNetworks, id)
		}
	}
	return out, nil
}

func newJobID() JobID {
	// 32 字节 = 64 位 hex：同时满足审计载荷的 FieldDigest 白名单形态。
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		panic("builder: crypto/rand unavailable: " + err.Error())
	}
	return JobID(hex.EncodeToString(buf))
}
