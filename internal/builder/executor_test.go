package builder

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Dailiduzhou/shipmate/internal/sandbox"
)

// ---- 假件：Runner / Prober ----

// containsRootlesskit 判断 argv 是否在 env 前缀之后调用 rootlesskit。
func containsRootlesskit(argv []string) bool {
	for _, a := range argv {
		if filepath.Base(a) == "rootlesskit" {
			return true
		}
	}
	return false
}

type fakeRunner struct {
	mu    sync.Mutex
	calls [][]string
	// buildctlExit 非 0 时模拟构建失败。
	buildctlExit   int
	dockerLoadExit int
	// migrateExit 非 0 时模拟迁移失败。
	migrateExit int
	// extraPS 是 docker ps 兜底返回的容器 ID 与作业标签。
	extraPS       string
	onBuildctl    func()
	onRootlesskit func()
	terminated    atomic.Bool
}

func (f *fakeRunner) Run(ctx context.Context, argv []string, _ sandbox.ExecBudget) (sandbox.ExecResult, error) {
	f.mu.Lock()
	f.calls = append(f.calls, append([]string(nil), argv...))
	f.mu.Unlock()

	if containsRootlesskit(argv) {
		if f.onRootlesskit != nil {
			f.onRootlesskit()
		}
		for i, a := range argv {
			if a == "--addr" && i+1 < len(argv) {
				sock := strings.TrimPrefix(argv[i+1], "unix://")
				_ = os.MkdirAll(filepath.Dir(sock), 0o700)
				_ = os.WriteFile(sock, []byte("s"), 0o600)
			}
		}
		<-ctx.Done()
		return sandbox.ExecResult{ExitCode: 0}, nil
	}
	switch filepath.Base(argv[0]) {
	case "buildctl":
		if f.onBuildctl != nil {
			f.onBuildctl()
		}
		return sandbox.ExecResult{ExitCode: f.buildctlExit}, nil
	case "docker":
		sub := strings.Join(argv[1:], " ")
		switch {
		case strings.HasPrefix(sub, "load --input "):
			return sandbox.ExecResult{ExitCode: f.dockerLoadExit}, nil
		case strings.Contains(sub, "ps -a --filter"):
			return sandbox.ExecResult{Stdout: []byte(f.extraPS)}, nil
		case strings.Contains(sub, "network ls --filter"):
			return sandbox.ExecResult{}, nil
		case strings.Contains(sub, `inspect -f {{if eq .State.Status "exited"}}{{.State.ExitCode}}{{end}}`):
			if f.terminated.Load() {
				return sandbox.ExecResult{Stdout: []byte("0")}, nil
			}
			return sandbox.ExecResult{}, nil
		case strings.Contains(sub, "inspect -f {{.State.ExitCode}}"):
			return sandbox.ExecResult{Stdout: []byte("0")}, nil
		case strings.Contains(sub, "inspect -f {{range .NetworkSettings.Networks}}"):
			return sandbox.ExecResult{Stdout: []byte("172.18.0.9")}, nil
		case strings.Contains(sub, "inspect -f {{.Config.User}}"):
			return sandbox.ExecResult{Stdout: []byte("10001:10001|true|true|[ALL]|[no-new-privileges:true]")}, nil
		case strings.Contains(sub, "run --rm") && strings.Contains(sub, "/app/app migrate") && f.migrateExit != 0:
			return sandbox.ExecResult{ExitCode: f.migrateExit}, nil
		case strings.Contains(sub, "kill -s TERM"):
			f.terminated.Store(true)
			return sandbox.ExecResult{ExitCode: 0}, nil
		default:
			return sandbox.ExecResult{ExitCode: 0}, nil
		}
	case "sh":
		// 执行预算用例用（sleep）。
		return sandbox.ExecResult{ExitCode: 0}, nil
	}
	return sandbox.ExecResult{ExitCode: 0}, nil
}

func (f *fakeRunner) argv() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][]string(nil), f.calls...)
}

type fakeProber struct {
	smokePath string
	runner    *fakeRunner
	livezHit  int
	mu        sync.Mutex
	calls     []string
}

func (p *fakeProber) Do(_ context.Context, method, url string, _ time.Duration) (ProbeResponse, error) {
	p.mu.Lock()
	p.calls = append(p.calls, method+" "+url)
	p.mu.Unlock()
	smoke := p.smokePath
	if smoke == "" {
		smoke = "/internal/smoke"
	}
	switch {
	case strings.HasSuffix(url, "/livez"):
		p.mu.Lock()
		p.livezHit++
		hit := p.livezHit
		p.mu.Unlock()
		if hit < 2 {
			return ProbeResponse{Status: 503}, nil
		}
		return ProbeResponse{Status: 200}, nil
	case strings.HasSuffix(url, "/readyz"):
		if p.terminated() {
			return ProbeResponse{Status: 503}, nil
		}
		return ProbeResponse{Status: 200}, nil
	case strings.HasSuffix(url, "/version"):
		return ProbeResponse{Status: 200, Body: []byte(
			`{"app_id":"student-app","source_sha":"` + strings.Repeat("a", 40) + `","build_id":"42"}`)}, nil
	case strings.HasSuffix(url, smoke):
		if method != "POST" {
			return ProbeResponse{Status: 405}, nil
		}
		return ProbeResponse{Status: 200}, nil
	}
	return ProbeResponse{Status: 404}, nil
}

func (p *fakeProber) terminated() bool {
	return p.runner != nil && p.runner.terminated.Load()
}

// ---- 夹具 ----

func testPreset() Preset {
	return Preset{
		Name:                    "test",
		Platform:                "linux/amd64",
		PostgresRef:             "postgres:16@sha256:" + strings.Repeat("a", 64),
		AppPort:                 8080,
		ServeArgs:               []string{"/app/app", "serve"},
		MigrateArgs:             []string{"/app/app", "migrate", "--target-version={{TARGET_VERSION}}", "--expected-tree-sha256={{TREE_SHA256}}", "--release-id={{RELEASE_ID}}"},
		ConfigYAML:              "db:\n  host: {{PG_HOST}}\n  name: {{DB_NAME}}\n  serve_user: app_rw\n  migrate_user: app_migrator\n",
		MigrationsTargetVersion: 2,
		MigrationsSHA256:        strings.Repeat("b", 64),
		VersionFields:           []string{"app_id", "source_sha", "build_id"},
		ReadyTimeout:            3 * time.Second,
		GracePeriod:             3 * time.Second,
	}
}

func newTestExecutor(t *testing.T) (*Executor, *fakeRunner, *fakeProber) {
	t.Helper()
	cfg := DefaultConfig(t.TempDir())
	cfg.Presets = map[string]Preset{"test": testPreset()}
	cfg.BuildkitReadyTimeout = 3 * time.Second
	cfg.JobDeadline = 30 * time.Second
	cfg.CandidateImage = func(snapshotID, jobID string) string { return "candidate/" + jobID }
	runner := &fakeRunner{}
	prober := &fakeProber{runner: runner}
	cfg.Prober = prober
	ex, err := NewExecutor(cfg)
	if err != nil {
		t.Fatalf("NewExecutor: %v", err)
	}
	ex.runner = runner
	return ex, runner, prober
}

// mintSnapshot 用真实快照库造一份冻结归档（会话 sess-1）。
func mintSnapshot(t *testing.T, ex *Executor, session string, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ref, err := ex.SnapshotStore().Mint(session, func(w io.Writer) (sandbox.ArchiveStats, error) {
		return sandbox.WriteDirArchive(w, dir, sandbox.DefaultArchiveLimits())
	})
	if err != nil {
		t.Fatalf("mint snapshot: %v", err)
	}
	return ref.ID
}

func spec(snapshotID string) BuildSpec {
	return BuildSpec{SessionID: "sess-1", SnapshotID: snapshotID, Preset: "test", IdempotencyKey: "key-1"}
}

func waitTerminal(t *testing.T, ex *Executor, id JobID) JobState {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		state, err := ex.Status(context.Background(), id)
		if err != nil {
			t.Fatalf("Status: %v", err)
		}
		switch state.Status {
		case JobSucceeded, JobFailed, JobCanceled:
			return state
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("job %s never reached a terminal state", id)
	return JobState{}
}

// ---- 用例 ----

func TestSubmitRunsContractChecksWithHardenedFlags(t *testing.T) {
	ex, runner, prober := newTestExecutor(t)
	snapshot := mintSnapshot(t, ex, "sess-1", map[string]string{
		"Dockerfile": "FROM scratch\n",
		"main.go":    "package main\n",
	})
	id, err := ex.Submit(context.Background(), spec(snapshot))
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	state := waitTerminal(t, ex, id)
	if state.Status != JobSucceeded {
		result, _ := ex.Result(context.Background(), id)
		t.Fatalf("job failed: %s %s\n%s", result.ErrCode, result.Message, result.LogTail)
	}

	result, err := ex.Result(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []CheckKind{CheckMigrate, CheckHardening, CheckLivez, CheckReadyz, CheckVersion, CheckSmoke, CheckSigterm} {
		found := false
		for _, check := range result.Checks {
			if check.Check == kind && check.Passed {
				found = true
			}
		}
		if !found {
			t.Fatalf("check %s missing or failed: %+v", kind, result.Checks)
		}
	}

	var appRun, daemon, buildctl, load []string
	loadIndex, networkIndex := -1, -1
	for i, argv := range runner.argv() {
		joined := strings.Join(argv, " ")
		if strings.Contains(joined, "--privileged") || strings.Contains(joined, "docker.sock") {
			t.Fatalf("forbidden flag/socket in argv: %v", argv)
		}
		switch {
		case containsRootlesskit(argv):
			daemon = argv
		case filepath.Base(argv[0]) == "buildctl":
			buildctl = argv
		case strings.HasPrefix(joined, "docker load --input "):
			load, loadIndex = argv, i
		case strings.HasPrefix(joined, "docker network create --internal "):
			networkIndex = i
		case strings.Contains(joined, "--read-only") && strings.Contains(joined, "candidate/"):
			if !strings.Contains(joined, "network create") {
				appRun = argv
			}
		}
	}
	if daemon == nil || !contains(daemon, "--net=none") || !contains(daemon, "--pidns") || !contains(daemon, "buildkitd") || contains(daemon, "--network=none") {
		t.Fatalf("buildkitd must run under RootlessKit with no network in a PID namespace: %v", daemon)
	}
	envIndex := -1
	for i, a := range daemon {
		if strings.HasPrefix(a, "XDG_RUNTIME_DIR=") {
			envIndex = i
			break
		}
	}
	if envIndex < 1 || filepath.Base(daemon[envIndex-1]) != "env" {
		t.Fatalf("buildkitd daemon argv must inject XDG_RUNTIME_DIR via env: %v", daemon)
	}
	for i, a := range daemon {
		if a == "--addr" && len(strings.TrimPrefix(daemon[i+1], "unix://")) >= 108 {
			t.Fatalf("BuildKit socket path exceeds Linux limit: %s", daemon[i+1])
		}
	}
	if buildctl == nil || !containsPrefix(buildctl, "context=") || !contains(buildctl, "platform=linux/amd64") {
		t.Fatalf("buildctl must build from the frozen snapshot for the trusted platform: %v", buildctl)
	}
	if loadIndex < 0 || networkIndex <= loadIndex || !strings.Contains(strings.Join(buildctl, " "), ",dest="+load[len(load)-1]) {
		t.Fatalf("Docker export must be loaded before creating the internal contract network: %v", runner.argv())
	}
	if appRun == nil {
		t.Fatalf("candidate container run argv not recorded: %v", runner.argv())
	}
	for _, want := range [][2]string{
		{"--user", "10001:10001"},
		{"--cap-drop", "ALL"},
		{"--security-opt", "no-new-privileges"},
		{"--tmpfs", "/tmp:noexec,nosuid,nodev"},
		{"--read-only", ""},
		{"--init", ""},
		{"--memory", "512m"},
		{"--cpus", "1.0"},
		{"--pids-limit", "128"},
	} {
		if !containsPair(appRun, want[0], want[1]) {
			t.Fatalf("candidate argv missing %q %q: %v", want[0], want[1], appRun)
		}
	}

	// 迁移参数由受信预设渲染（版本/树哈希/发布标识），并先于应用启动完成。
	migrateRendered := false
	for _, argv := range runner.argv() {
		if contains(argv, "/app/app") && contains(argv, "migrate") {
			if !contains(argv, "DB_PASSWORD_FILE=/run/secrets/db_migrator_password") || strings.Contains(strings.Join(argv, " "), "db_app_password") {
				t.Fatalf("migrator must only mount its own password: %v", argv)
			}
			migrateRendered = contains(argv, "--target-version=2") &&
				contains(argv, "--expected-tree-sha256="+strings.Repeat("b", 64)) &&
				containsPrefix(argv, "--release-id=build-")
		}
	}
	if !contains(appRun, "DB_PASSWORD_FILE=/run/secrets/db_app_password") || strings.Contains(strings.Join(appRun, " "), "db_migrator_password") {
		t.Fatalf("serve must only mount its own password: %v", appRun)
	}
	for i, arg := range appRun {
		if arg == "--name" && len(appRun[i+1]) > 63 {
			t.Fatalf("name is too long for DNS: %s", appRun[i+1])
		}
	}
	if !migrateRendered {
		t.Fatalf("migrate argv was not rendered from the trusted preset: %v", runner.argv())
	}

	// 收敛：容器与网络被销毁、作业目录被删除（跨任务零残留）。
	if !runner.terminated.Load() {
		t.Fatal("candidate container was never sent SIGTERM")
	}
	var removed int
	for _, argv := range runner.argv() {
		if contains(argv, "rm") && containsPair(argv, "-f", "") {
			removed++
		}
	}
	if removed < 2 {
		t.Fatalf("expected app and postgres containers to be removed, got %d rm calls", removed)
	}
	if _, err := os.Stat(filepath.Join(ex.cfg.RootDir, "jobs", string(id))); !os.IsNotExist(err) {
		t.Fatalf("job dir must be removed after completion: %v", err)
	}
	if len(prober.calls) == 0 {
		t.Fatal("prober was never called")
	}
}

func TestSubmitRejectsInvalidSpecAndCrossSessionSnapshot(t *testing.T) {
	ex, _, _ := newTestExecutor(t)
	snapshot := mintSnapshot(t, ex, "sess-1", map[string]string{"Dockerfile": "FROM scratch\n"})

	if _, err := ex.Submit(context.Background(), BuildSpec{
		SessionID: "sess-1", SnapshotID: snapshot, Preset: "nope", IdempotencyKey: "k",
	}); !errors.Is(err, ErrInvalidSpec) {
		t.Fatalf("unknown preset must be ErrInvalidSpec, got %v", err)
	}
	if _, err := ex.Submit(context.Background(), BuildSpec{
		SessionID: "../evil", SnapshotID: snapshot, Preset: "test", IdempotencyKey: "k",
	}); !errors.Is(err, ErrInvalidSpec) {
		t.Fatalf("malformed session id must be ErrInvalidSpec, got %v", err)
	}
	if _, err := ex.Submit(context.Background(), BuildSpec{
		SessionID: "sess-1", SnapshotID: snapshot, Preset: "test", IdempotencyKey: "",
	}); !errors.Is(err, ErrInvalidSpec) {
		t.Fatalf("missing idempotency key must be ErrInvalidSpec, got %v", err)
	}
	// 跨会话引用在 store.Open 处被拒绝（先于任何副作用）。
	if _, err := ex.Submit(context.Background(), BuildSpec{
		SessionID: "sess-2", SnapshotID: snapshot, Preset: "test", IdempotencyKey: "k",
	}); !errors.Is(err, sandbox.ErrOwnership) {
		t.Fatalf("cross-session snapshot must be rejected with ErrOwnership, got %v", err)
	}
}

func TestSubmitIsIdempotentPerKey(t *testing.T) {
	ex, _, _ := newTestExecutor(t)
	snapshot := mintSnapshot(t, ex, "sess-1", map[string]string{"Dockerfile": "FROM scratch\n"})
	first, err := ex.Submit(context.Background(), spec(snapshot))
	if err != nil {
		t.Fatal(err)
	}
	second, err := ex.Submit(context.Background(), spec(snapshot))
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatalf("duplicate submit must return the same job: %s != %s", first, second)
	}
	entries, err := os.ReadDir(filepath.Join(ex.cfg.RootDir, "jobs"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) > 1 {
		t.Fatalf("duplicate submit created %d job dirs", len(entries))
	}
	waitTerminal(t, ex, first)
}

func TestBuildFailureIsReportedAndCleanedUp(t *testing.T) {
	ex, runner, _ := newTestExecutor(t)
	runner.buildctlExit = 1
	snapshot := mintSnapshot(t, ex, "sess-1", map[string]string{"Dockerfile": "FROM scratch\n"})
	id, err := ex.Submit(context.Background(), spec(snapshot))
	if err != nil {
		t.Fatal(err)
	}
	state := waitTerminal(t, ex, id)
	if state.Status != JobFailed || state.ErrCode != ErrCodeBuildFailed {
		t.Fatalf("want failed/%s, got %s/%s (%s)", ErrCodeBuildFailed, state.Status, state.ErrCode, state.Message)
	}
	if _, err := os.Stat(filepath.Join(ex.cfg.RootDir, "jobs", string(id))); !os.IsNotExist(err) {
		t.Fatal("failed job dir must still be cleaned up")
	}
}

func TestContractFailureIsClassified(t *testing.T) {
	ex, runner, _ := newTestExecutor(t)
	runner.migrateExit = 44
	snapshot := mintSnapshot(t, ex, "sess-1", map[string]string{"Dockerfile": "FROM scratch\n"})
	id, err := ex.Submit(context.Background(), spec(snapshot))
	if err != nil {
		t.Fatal(err)
	}
	state := waitTerminal(t, ex, id)
	if state.Status != JobFailed || state.ErrCode != ErrCodeContractFailed {
		t.Fatalf("want failed/%s, got %s/%s", ErrCodeContractFailed, state.Status, state.ErrCode)
	}
	result, _ := ex.Result(context.Background(), id)
	var migrate *CheckResult
	for i := range result.Checks {
		if result.Checks[i].Check == CheckMigrate {
			migrate = &result.Checks[i]
		}
	}
	if migrate == nil || migrate.Passed || migrate.Actual != "exit 44" {
		t.Fatalf("migrate check must record the failing exit code: %+v", result.Checks)
	}
	if result.Message == "" || result.ErrCode != ErrCodeContractFailed {
		t.Fatalf("failure result must carry a message and the contract code: %+v", result)
	}
}

func TestCancelStopsJobAndCleansUp(t *testing.T) {
	ex, runner, _ := newTestExecutor(t)
	snapshot := mintSnapshot(t, ex, "sess-1", map[string]string{"Dockerfile": "FROM scratch\n"})
	// 让 buildkitd 永不就绪：把就绪窗口拉长，并在 Cancel 前提交。
	ex.cfg.BuildkitReadyTimeout = 30 * time.Second
	id, err := ex.Submit(context.Background(), spec(snapshot))
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := ex.Cancel(ctx, id); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	state, err := ex.Status(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if state.Status != JobCanceled {
		t.Fatalf("want canceled, got %s (%s)", state.Status, state.ErrCode)
	}
	if _, err := os.Stat(filepath.Join(ex.cfg.RootDir, "jobs", string(id))); !os.IsNotExist(err) {
		t.Fatal("canceled job dir must be removed")
	}
	// 幂等：再次 Cancel 不报错。
	if err := ex.Cancel(context.Background(), id); err != nil {
		t.Fatalf("second Cancel must be a no-op: %v", err)
	}
	if _, err := ex.Status(context.Background(), "does-not-exist"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown job must be ErrNotFound, got %v", err)
	}
	_ = runner
}

func TestReconcileRemovesOrphanJobsContainersAndNetworks(t *testing.T) {
	ex, runner, _ := newTestExecutor(t)
	orphan := filepath.Join(ex.cfg.RootDir, "jobs", "orphan-1")
	if err := os.MkdirAll(orphan, 0o700); err != nil {
		t.Fatal(err)
	}
	rec := jobRecord{
		ID: "orphan-1", SessionID: "sess-1", SnapshotID: "snap", Preset: "test",
		Status: string(JobRunning), AppContainer: "app-1", PGContainer: "pg-1", Network: "net-1",
	}
	raw, _ := json.Marshal(rec)
	if err := os.WriteFile(filepath.Join(orphan, "job.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	runner.extraPS = "stray-container missing-job\nworking-container active-job"
	ex.jobs["active-job"] = &job{status: JobRunning}

	out, err := ex.Reconcile(context.Background())
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(out.Failures) != 0 {
		t.Fatalf("unexpected reconcile failures: %v", out.Failures)
	}
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatal("orphan job dir must be removed")
	}
	for _, want := range []string{"app-1", "pg-1", "stray-container"} {
		found := false
		for _, got := range out.RemovedContainers {
			if got == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("container %s not reaped: %+v", want, out)
		}
	}
	if len(out.RemovedNetworks) == 0 {
		t.Fatalf("orphan network not reaped: %+v", out)
	}
}

func TestExecRunnerEnforcesWallClockBudget(t *testing.T) {
	budget := sandbox.DefaultExecBudget()
	budget.WallClock = 100 * time.Millisecond
	res, err := ExecRunner{}.Run(context.Background(), []string{"sh", "-c", "sleep 5"}, budget)
	if err == nil && res.ExitCode == 0 {
		t.Fatalf("budget must terminate the command, got %+v", res)
	}
	if !res.TimedOut && !res.Canceled && res.ExitCode == 0 {
		t.Fatalf("expected timeout/cancel signal, got %+v", res)
	}
}

// ---- 小工具 ----

func contains(argv []string, want string) bool {
	for _, arg := range argv {
		if arg == want {
			return true
		}
	}
	return false
}

func containsPrefix(argv []string, prefix string) bool {
	for _, arg := range argv {
		if strings.HasPrefix(arg, prefix) {
			return true
		}
	}
	return false
}

func containsPair(argv []string, flag, value string) bool {
	if value == "" {
		return contains(argv, flag)
	}
	for i := 0; i+1 < len(argv); i++ {
		if argv[i] == flag && argv[i+1] == value {
			return true
		}
	}
	return false
}

func webPreset() Preset {
	return Preset{Name: "web", Stateless: true, Platform: "linux/amd64", AppPort: 9000,
		VersionFields: []string{"app_id", "source_sha", "build_id"}, ReadyTimeout: time.Second, GracePeriod: time.Second}
}

func TestStatelessPresetValidation(t *testing.T) {
	if err := webPreset().validate(); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*Preset){
		"PostgresRef":                    func(p *Preset) { p.PostgresRef = testPreset().PostgresRef },
		"MigrateArgs":                    func(p *Preset) { p.MigrateArgs = []string{"migrate"} },
		"SmokePath":                      func(p *Preset) { p.SmokePath = "relative" },
		"Platform":                       func(p *Preset) { p.Platform = "" },
		"port zero":                      func(p *Preset) { p.AppPort = 0 },
		"port overflow":                  func(p *Preset) { p.AppPort = 65536 },
		"VersionFields":                  func(p *Preset) { p.VersionFields = nil },
		"ReadyTimeout":                   func(p *Preset) { p.ReadyTimeout = 0 },
		"GracePeriod":                    func(p *Preset) { p.GracePeriod = 0 },
		"missing postgres configuration": func(p *Preset) { p.Stateless = false },
	} {
		p := webPreset()
		mutate(&p)
		if err := p.validate(); err == nil {
			t.Errorf("accepted %s", name)
		}
	}
}

func TestStatelessChecksStage(t *testing.T) {
	for _, tc := range []struct {
		name, smoke string
		args        []string
	}{
		{"image-defaults", "", nil},
		{"explicit-command-and-smoke", "/check", []string{"node", "app.js"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ex, runner, prober := newTestExecutor(t)
			p := webPreset()
			p.SmokePath, p.ServeArgs = tc.smoke, tc.args
			prober.smokePath = tc.smoke
			if err := p.validate(); err != nil {
				t.Fatal(err)
			}
			j := &job{ctx: context.Background(), id: JobID(strings.Repeat("a", 64)), preset: p, dir: t.TempDir(), image: "candidate/web"}
			if err := ex.checksStage(j); err != nil {
				t.Fatal(err)
			}
			files, err := os.ReadDir(j.dir)
			if err != nil || len(files) != 0 || j.pg != "" {
				t.Fatalf("unexpected DB state: %v %q %v", files, j.pg, err)
			}

			calls := runner.argv()
			if len(calls) != 6 || !slices.Equal(calls[0], []string{"docker", "network", "create", "--internal", "--label", "shipmate.build=" + string(j.id), j.network}) {
				t.Fatalf("expected internal network, one candidate, two inspections, TERM and exit check: %v", calls)
			}
			wantRun := []string{"docker", "run", "-d", "--pull=never", "--name", j.network + "-app", "--network", j.network, "--label", "shipmate.build=" + string(j.id),
				"--user", "10001:10001", "--read-only", "--tmpfs", "/tmp:noexec,nosuid,nodev", "--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--init",
				"--memory", "512m", "--memory-swap", "512m", "--cpus", "1.0", "--pids-limit", "128", j.image}
			if !slices.Equal(calls[1], append(wantRun, tc.args...)) || !containsPrefix(calls[2], "{{.Config.User}}") ||
				!slices.Equal(calls[4], []string{"docker", "kill", "-s", "TERM", j.app}) || !strings.Contains(strings.Join(calls[5], " "), ".State.Status") {
				t.Fatalf("unexpected Docker commands: %v", calls)
			}
			const base = "http://172.18.0.9:9000"
			wantProbes := []string{"GET " + base + "/livez", "GET " + base + "/livez", "GET " + base + "/readyz", "GET " + base + "/version"}
			wantChecks := []CheckKind{CheckHardening, CheckLivez, CheckReadyz, CheckVersion}
			if tc.smoke != "" {
				wantProbes = append(wantProbes, "POST "+base+tc.smoke)
				wantChecks = append(wantChecks, CheckSmoke)
			}
			wantProbes = append(wantProbes, "GET "+base+"/readyz")
			wantChecks = append(wantChecks, CheckSigterm)
			if !slices.Equal(prober.calls, wantProbes) || len(j.checks) != len(wantChecks) {
				t.Fatalf("probes %v, checks %+v", prober.calls, j.checks)
			}
			for i, kind := range wantChecks {
				if j.checks[i].Check != kind || !j.checks[i].Passed {
					t.Fatalf("checks: %+v", j.checks)
				}
			}
		})
	}
}

func TestNamedOCIImageBindings(t *testing.T) {
	for _, tc := range []struct{ ref, arg string }{
		{"golang", "GOLANG_IMAGE"}, {"python", "PYTHON_IMAGE"}, {"node", "NODE_IMAGE"}, {"node-22", "NODE_22_IMAGE"},
		{"registry.example/node:22", ""}, {"Node", ""}, {strings.Repeat("a", 33), ""},
	} {
		t.Run(tc.ref, func(t *testing.T) {
			ex, runner, _ := newTestExecutor(t)
			f := newOCIFixture(t)
			ex.cfg.EgressProxy = f.proxy(t)
			ex.cfg.OCIImages = []OCIImageSpec{{Reference: tc.ref, Manifest: f.manifest, Config: f.config, Layers: f.layers}}
			j := &job{ctx: context.Background(), id: JobID(strings.Repeat("a", 64)), dir: t.TempDir(), preset: webPreset(), image: "candidate/web"}
			if err := ex.buildStage(j); err != nil {
				t.Fatal(err)
			}
			var build []string
			for _, argv := range runner.argv() {
				if argv[0] == "buildctl" {
					build = argv
				}
			}
			if build == nil {
				t.Fatal("buildctl did not run")
			}
			if tc.arg == "" {
				if contains(build, "--oci-layout") || containsPrefix(build, "context:") || containsPrefix(build, "build-arg:") {
					t.Fatalf("invalid reference bound: %v", build)
				}
				return
			}
			digest := f.manifest.SHA256
			if !containsPair(build, "--oci-layout", tc.ref+"="+filepath.Join(j.dir, "oci-images", digest)) ||
				!containsPair(build, "--opt", "context:"+tc.ref+"=oci-layout:"+tc.ref+"@sha256:"+digest) ||
				!containsPair(build, "--opt", "build-arg:"+tc.arg+"="+tc.ref) {
				t.Fatalf("missing OCI binding: %v", build)
			}
		})
	}
}

// 以 URL 路径作为上游响应体，让同名不同路径的归档具有不同摘要。
func newOfflineBuild(t *testing.T, urls ...string) (*Executor, *fakeRunner, *job) {
	t.Helper()
	ex, runner, _ := newTestExecutor(t)
	upstream := &stubRegistryTransport{responses: make(map[string]stubRegistryResponse)}
	for _, raw := range urls {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		body := []byte(u.Path)
		upstream.responses[u.Path] = stubRegistryResponse{status: http.StatusOK, body: body}
		ex.cfg.Predownloads = append(ex.cfg.Predownloads, PreloadArtifact{
			URL: raw, SHA256: fmt.Sprintf("%x", sha256.Sum256(body)),
		})
	}
	proxy, err := NewEgressProxy(EgressProxyConfig{
		AllowedHosts:     []string{"files.pythonhosted.org", "registry.npmjs.org", "proxy.golang.org"},
		MaxResponseBytes: 1024, Transport: upstream,
	})
	if err != nil {
		t.Fatal(err)
	}
	ex.cfg.EgressProxy = proxy
	j := &job{ctx: context.Background(), id: JobID(strings.Repeat("a", 64)), dir: t.TempDir(), preset: webPreset(), image: "candidate/web"}
	if err := os.Mkdir(filepath.Join(j.dir, "context"), 0o700); err != nil {
		t.Fatal(err)
	}
	return ex, runner, j
}

func TestOfflineDependencyBuild(t *testing.T) {
	const wheel = "flask-3.1.0-py3-none-any.whl"
	const tarball = "pkg-1.0.0.tgz"
	const mod = "example.org/pkg/@v/v1.0.0.mod"
	archives := []struct{ host, path, dir, name string }{
		{"files.pythonhosted.org", "/packages/" + wheel, ".shipmate-pip-wheels", wheel},
		{"registry.npmjs.org", "/@scope/pkg/-/" + tarball, ".shipmate-npm-tarballs", "scope__" + tarball},
		{"registry.npmjs.org", "/pkg/-/" + tarball, ".shipmate-npm-tarballs", tarball},
		{"proxy.golang.org", "/" + mod, ".shipmate-goproxy", mod},
	}
	var urls []string
	for _, a := range archives {
		urls = append(urls, "https://"+a.host+a.path)
	}
	// 每项声明两次，下载和目录硬链接都应去重。
	ex, runner, j := newOfflineBuild(t, slices.Concat(urls, urls)...)
	if err := ex.buildStage(j); err != nil {
		t.Fatal(err)
	}
	upstream := ex.cfg.EgressProxy.client.Transport.(*stubRegistryTransport)
	if got := upstream.calls.Load(); int(got) != len(archives) {
		t.Errorf("upstream calls = %d, want %d", got, len(archives))
	}
	for i, a := range archives {
		dir := filepath.Join(j.dir, "context", a.dir)
		if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0o700 {
			t.Fatalf("directory %s: %v %v", dir, info, err)
		}
		checkCachedArtifact(t, filepath.Join(j.dir, "content", ex.cfg.Predownloads[i].SHA256),
			filepath.Join(dir, a.name), []byte(a.path))
	}
	var build []string
	for _, argv := range runner.argv() {
		if argv[0] == "buildctl" {
			build = argv
		}
	}
	for _, arg := range []string{
		"build-arg:PIP_FIND_LINKS=/workspace/.shipmate-pip-wheels",
		"build-arg:NPM_TARBALL_DIR=/workspace/.shipmate-npm-tarballs",
		"build-arg:GOPROXY_URL=file:///workspace/.shipmate-goproxy",
	} {
		if !containsPair(build, "--opt", arg) {
			t.Errorf("missing --opt %s in %v", arg, build)
		}
	}
}

func TestOfflineBuildKeepsSignedArchivesPrivate(t *testing.T) {
	ex, runner, j := newOfflineBuild(t,
		"https://files.pythonhosted.org/a.whl?signature=private",
		"https://registry.npmjs.org/pkg/-/pkg.tgz?signature=private",
		"https://proxy.golang.org/example.org/pkg/@v/v1.0.0.mod")
	if err := ex.buildStage(j); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(filepath.Join(j.dir, "context"))
	if err != nil || len(entries) != 1 || entries[0].Name() != ".shipmate-goproxy" {
		t.Fatalf("unexpected context entries: %v %v", entries, err)
	}
	for _, argv := range runner.argv() {
		if argv[0] == "buildctl" {
			if !containsPair(argv, "--opt", "build-arg:GOPROXY_URL=file:///workspace/.shipmate-goproxy") ||
				containsPrefix(argv, "build-arg:PIP_FIND_LINKS=") || containsPrefix(argv, "build-arg:NPM_TARBALL_DIR=") {
				t.Fatalf("unexpected build arguments: %v", argv)
			}
			return
		}
	}
	t.Fatal("buildctl did not run")
}

func TestOfflineDependencyCollisionStopsBeforeBuildkit(t *testing.T) {
	for _, tc := range []struct{ name, first, second string }{
		{"pip", "https://files.pythonhosted.org/a/pkg.whl", "https://files.pythonhosted.org/b/pkg.whl"},
		{"npm", "https://registry.npmjs.org/@scope/pkg/-/pkg.tgz", "https://registry.npmjs.org/npm/@scope/pkg/-/pkg.tgz"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ex, runner, j := newOfflineBuild(t, tc.first, tc.second)
			if err := ex.buildStage(j); err == nil || !strings.Contains(err.Error(), "filename collision") {
				t.Fatalf("expected filename collision, got %v", err)
			}
			if calls := runner.argv(); len(calls) > 0 {
				t.Fatalf("started build despite collision: %v", calls)
			}
		})
	}
}

func TestPostgresSmokeOverride(t *testing.T) {
	ex, _, prober := newTestExecutor(t)
	p := testPreset()
	p.SmokePath = "/custom"
	prober.smokePath = p.SmokePath
	j := &job{ctx: context.Background(), id: JobID(strings.Repeat("a", 64)), preset: p, dir: t.TempDir(), image: "candidate/web"}
	if err := ex.checksStage(j); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(prober.calls, "POST http://172.18.0.9:8080/custom") || j.pg == "" || j.checks[0].Check != CheckMigrate {
		t.Fatalf("PostgreSQL checks: %+v, probes: %v", j.checks, prober.calls)
	}
}
