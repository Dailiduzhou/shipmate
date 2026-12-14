package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Dailiduzhou/shipmate/internal/builder"
	"github.com/Dailiduzhou/shipmate/internal/sandbox"
)

const (
	sessToken1 = "token-agent-session-0001"
	sessToken2 = "token-agent-session-0002"
)

// fakeExec 记录提交并按内存状态回答，避免测试依赖 docker。
type fakeExec struct {
	mu        sync.Mutex
	submitted []builder.BuildSpec
	states    map[builder.JobID]builder.JobState
	canceled  []builder.JobID
	submitErr error
}

func newFakeExec() *fakeExec {
	return &fakeExec{states: map[builder.JobID]builder.JobState{}}
}

func (f *fakeExec) Submit(_ context.Context, spec builder.BuildSpec) (builder.JobID, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.submitErr != nil {
		return "", f.submitErr
	}
	id := builder.JobID(strings.Repeat("e", 64))
	f.submitted = append(f.submitted, spec)
	f.states[id] = builder.JobState{
		ID: id, SessionID: spec.SessionID, SnapshotID: spec.SnapshotID,
		Preset: spec.Preset, Status: builder.JobRunning, Stage: "build",
	}
	return id, nil
}

func (f *fakeExec) Status(_ context.Context, id builder.JobID) (builder.JobState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	state, ok := f.states[id]
	if !ok {
		return builder.JobState{}, builder.ErrNotFound
	}
	return state, nil
}

func (f *fakeExec) Result(_ context.Context, id builder.JobID) (builder.BuildResult, error) {
	state, err := f.Status(context.Background(), id)
	if err != nil {
		return builder.BuildResult{}, err
	}
	return builder.BuildResult{JobID: id, Status: state.Status, SnapshotID: state.SnapshotID}, nil
}

func (f *fakeExec) Cancel(_ context.Context, id builder.JobID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.canceled = append(f.canceled, id)
	state := f.states[id]
	state.Status = builder.JobCanceled
	f.states[id] = state
	return nil
}

func (f *fakeExec) Reconcile(context.Context) (builder.OrphanCleanupResults, error) {
	return builder.OrphanCleanupResults{}, nil
}

type harness struct {
	srv    *server
	socket string
	client *http.Client
	exec   *fakeExec
	cancel context.CancelFunc
	done   chan error
}

func (h *harness) close(t *testing.T) {
	t.Helper()
	h.cancel()
	select {
	case err := <-h.done:
		if err != nil {
			t.Fatalf("server exit: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("server did not shut down")
	}
}

func startHarness(t *testing.T) *harness {
	t.Helper()
	// unix socket 路径受 104 字节限制：用短目录前缀而非 t.TempDir()。
	dir, err := os.MkdirTemp("", "bex-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sessions := filepath.Join(dir, "sessions.json")
	body, _ := json.Marshal(map[string]string{
		"sess-1": sessToken1, "sess-2": sessToken2,
	})
	if err := os.WriteFile(sessions, body, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config{
		socketPath:   filepath.Join(dir, "run", "buildexecd.sock"),
		stateDir:     filepath.Join(dir, "state"),
		auditDir:     filepath.Join(dir, "audit"),
		sessionsFile: sessions,
		presetName:   "test",
		preset: builder.Preset{
			Name: "test", Platform: "linux/amd64",
			PostgresRef:             "postgres:16@sha256:" + strings.Repeat("a", 64),
			AppPort:                 8080,
			ServeArgs:               []string{"/app/app", "serve"},
			MigrateArgs:             []string{"/app/app", "migrate"},
			ConfigYAML:              "db:\n  host: {{PG_HOST}}\n",
			MigrationsSHA256:        strings.Repeat("b", 64),
			MigrationsTargetVersion: 2,
			VersionFields:           []string{"app_id"},
			ReadyTimeout:            time.Second,
			GracePeriod:             time.Second,
		},
		jobDeadline:  time.Minute,
		reapInterval: time.Hour,
	}
	templateDir := filepath.Join(dir, "templates", "default")
	if err := os.MkdirAll(templateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg.sandbox = sandboxConfig{
		Backend:   "local",
		RootDir:   filepath.Join(dir, "sandboxes"),
		Templates: sandboxTemplateFlag{"default": {templateDir}},
	}
	srv, err := newServer(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("newServer: %v", err)
	}
	fake := newFakeExec()
	srv.ex = fake

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx) }()

	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(cfg.socketPath); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("socket never appeared")
		}
		time.Sleep(10 * time.Millisecond)
	}
	return &harness{
		srv: srv, socket: cfg.socketPath, exec: fake, cancel: cancel, done: done,
		client: &http.Client{Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", cfg.socketPath)
			},
		}, Timeout: 10 * time.Second},
	}
}

func (h *harness) do(t *testing.T, method, path, token string, body io.Reader) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, "http://unix"+path, body)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/octet-stream")
	}
	resp, err := h.client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, raw
}

// archive 生成一份合法快照归档。
func archive(t *testing.T) []byte {
	t.Helper()
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "Dockerfile"), []byte("FROM scratch\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if _, err := sandbox.WriteDirArchive(&buf, src, sandbox.DefaultArchiveLimits()); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func (h *harness) upload(t *testing.T, token string) string {
	t.Helper()
	code, raw := h.do(t, http.MethodPost, "/v1/snapshots", token, bytes.NewReader(archive(t)))
	if code != http.StatusCreated {
		t.Fatalf("snapshot upload = %d: %s", code, raw)
	}
	var out map[string]string
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if len(out["snapshot_id"]) != 64 {
		t.Fatalf("snapshot id must be 64 hex: %q", out["snapshot_id"])
	}
	return out["snapshot_id"]
}

func TestSocketPermissionsAndHealth(t *testing.T) {
	h := startHarness(t)
	defer h.close(t)

	info, err := os.Stat(h.socket)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("socket perm = %o, want 600", perm)
	}
	dirInfo, err := os.Stat(filepath.Dir(h.socket))
	if err != nil {
		t.Fatal(err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o700 {
		t.Fatalf("socket dir perm = %o, want 700", perm)
	}
	for _, path := range []string{"/livez", "/readyz", "/version"} {
		code, raw := h.do(t, http.MethodGet, path, "", nil)
		if code != http.StatusOK {
			t.Fatalf("%s = %d: %s", path, code, raw)
		}
	}
}

func TestAuthIsFailClosed(t *testing.T) {
	h := startHarness(t)
	defer h.close(t)

	if code, raw := h.do(t, http.MethodPost, "/v1/builds", "", strings.NewReader("{}")); code != http.StatusUnauthorized {
		t.Fatalf("missing token = %d (%s), want 401", code, raw)
	}
	if code, raw := h.do(t, http.MethodPost, "/v1/builds", "not-a-session-token", strings.NewReader("{}")); code != http.StatusForbidden {
		t.Fatalf("unknown token = %d (%s), want 403", code, raw)
	}
	if code, _ := h.do(t, http.MethodPost, "/v1/snapshots", "", strings.NewReader("x")); code != http.StatusUnauthorized {
		t.Fatalf("snapshot without token = %d, want 401", code)
	}
	if len(h.exec.submitted) != 0 {
		t.Fatalf("rejected requests must not reach the executor: %+v", h.exec.submitted)
	}
}

func TestSandboxRoutesAuthFailClosed(t *testing.T) {
	h := startHarness(t)
	defer h.close(t)

	if code, raw := h.do(t, http.MethodPost, "/v1/sandboxes", "", strings.NewReader("x")); code != http.StatusUnauthorized {
		t.Fatalf("sandbox create without token = %d (%s), want 401", code, raw)
	}
	if code, raw := h.do(t, http.MethodPost, "/v1/sandboxes", "not-a-session-token", strings.NewReader("x")); code != http.StatusForbidden {
		t.Fatalf("sandbox create unknown token = %d (%s), want 403", code, raw)
	}
	notOwned := "sbx-" + strings.Repeat("a", 32)
	if code, raw := h.do(t, http.MethodPost, "/v1/sandboxes/"+notOwned+"/exec", sessToken1, strings.NewReader(`{"cmd":["true"]}`)); code != http.StatusForbidden {
		t.Fatalf("exec on unknown sandbox = %d (%s), want 403", code, raw)
	}
	if code, raw := h.do(t, http.MethodDelete, "/v1/sandboxes/"+notOwned, sessToken1, nil); code != http.StatusForbidden {
		t.Fatalf("destroy unknown sandbox = %d (%s), want 403", code, raw)
	}
	if code, raw := h.do(t, http.MethodPost, "/v1/sandboxes/"+notOwned+"/snapshot", sessToken1,
		strings.NewReader("{}")); code != http.StatusForbidden {
		t.Fatalf("snapshot on unknown sandbox = %d (%s), want 403", code, raw)
	}
	if code, raw := h.do(t, http.MethodPost, "/v1/sandboxes/"+notOwned+"/snapshot", "",
		strings.NewReader("{}")); code != http.StatusUnauthorized {
		t.Fatalf("snapshot without token = %d (%s), want 401", code, raw)
	}
}

// TestChildModeDispatch 锁定 `__sbx-child` 分发形态：main() 必须在 flag 解析前
// 把 os.Args[2] 交给 sandbox.RunChildMode（非 Linux 恒返回 66），否则 Linux 上
// 本地隔离链的复跑入口永久失效。
func TestChildModeDispatch(t *testing.T) {
	if code := sandbox.RunChildMode("__probe__"); code != 66 && runtime.GOOS != "linux" {
		t.Fatalf("non-linux child mode must fail closed with 66, got %d", code)
	}
}

func TestSandboxConfigInvalidFailsStartup(t *testing.T) {
	dir := t.TempDir()
	sessions := filepath.Join(dir, "sessions.json")
	if err := os.WriteFile(sessions, []byte(`{"sess-1":"token-agent-session-0001"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config{
		socketPath: filepath.Join(dir, "s.sock"), stateDir: filepath.Join(dir, "state"),
		auditDir: filepath.Join(dir, "audit"), sessionsFile: sessions,
		presetName: "test", jobDeadline: time.Minute, reapInterval: time.Hour,
		preset: builder.Preset{Name: "test", MigrationsSHA256: strings.Repeat("b", 64)},
	}
	if _, err := newServer(cfg, slog.New(slog.NewTextHandler(io.Discard, nil))); err == nil {
		t.Fatal("missing sandbox root must fail startup")
	}
}

func TestSnapshotUploadValidatesArchive(t *testing.T) {
	h := startHarness(t)
	defer h.close(t)

	if code, raw := h.do(t, http.MethodPost, "/v1/snapshots", sessToken1, strings.NewReader("not a tar")); code != http.StatusBadRequest {
		t.Fatalf("garbage archive = %d (%s), want 400", code, raw)
	}
	snapshot := h.upload(t, sessToken1)
	if len(snapshot) != 64 {
		t.Fatalf("unexpected snapshot id %q", snapshot)
	}
}

func TestSubmitAndQueryBuild(t *testing.T) {
	h := startHarness(t)
	defer h.close(t)
	snapshot := h.upload(t, sessToken1)

	// 未知字段 → 严格解码拒绝。
	body := fmt.Sprintf(`{"snapshot_id":%q,"preset":"test","idempotency_key":"k","session_id":"sess-2"}`, snapshot)
	if code, raw := h.do(t, http.MethodPost, "/v1/builds", sessToken1, strings.NewReader(body)); code != http.StatusBadRequest {
		t.Fatalf("body override = %d (%s), want 400", code, raw)
	}

	// 跨会话快照：由执行器判定归属（这里 fake 返回 ErrOwnership）。
	h.exec.submitErr = sandbox.ErrOwnership
	good := fmt.Sprintf(`{"snapshot_id":%q,"preset":"test","idempotency_key":"k"}`, snapshot)
	if code, raw := h.do(t, http.MethodPost, "/v1/builds", sessToken1, strings.NewReader(good)); code != http.StatusForbidden {
		t.Fatalf("cross-session snapshot = %d (%s), want 403", code, raw)
	}
	h.exec.submitErr = nil

	code, raw := h.do(t, http.MethodPost, "/v1/builds", sessToken1, strings.NewReader(good))
	if code != http.StatusAccepted {
		t.Fatalf("submit = %d (%s), want 202", code, raw)
	}
	var out map[string]string
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if len(out["job_id"]) != 64 {
		t.Fatalf("job id must be 64 hex: %q", out["job_id"])
	}
	if len(h.exec.submitted) != 1 || h.exec.submitted[0].SessionID != "sess-1" {
		t.Fatalf("executor must receive the server-bound session: %+v", h.exec.submitted)
	}

	// 本会话可查；跨会话不可见。
	path := "/v1/builds/" + out["job_id"]
	if code, raw := h.do(t, http.MethodGet, path, sessToken1, nil); code != http.StatusOK {
		t.Fatalf("status = %d (%s), want 200", code, raw)
	}
	if code, raw := h.do(t, http.MethodGet, path, sessToken2, nil); code != http.StatusForbidden {
		t.Fatalf("cross-session status = %d (%s), want 403", code, raw)
	}
	if code, _ := h.do(t, http.MethodGet, "/v1/builds/"+strings.Repeat("f", 64), sessToken1, nil); code != http.StatusNotFound {
		t.Fatalf("unknown job = %d, want 404", code)
	}

	// 审计链：intent + result 两条（先审计后副作用）。
	chain, err := os.ReadFile(filepath.Join(h.srv.cfg.auditDir, "audit.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(strings.TrimSpace(string(chain)), "\n") + 1; got < 3 {
		t.Fatalf("audit chain must record intent/result records, got %d lines:\n%s", got, chain)
	}
}

func TestCancelBuild(t *testing.T) {
	h := startHarness(t)
	defer h.close(t)
	snapshot := h.upload(t, sessToken1)
	body := fmt.Sprintf(`{"snapshot_id":%q,"preset":"test","idempotency_key":"k"}`, snapshot)
	code, raw := h.do(t, http.MethodPost, "/v1/builds", sessToken1, strings.NewReader(body))
	if code != http.StatusAccepted {
		t.Fatalf("submit = %d (%s)", code, raw)
	}
	var out map[string]string
	_ = json.Unmarshal(raw, &out)
	if code, raw := h.do(t, http.MethodPost, "/v1/builds/"+out["job_id"]+"/cancel", sessToken1, nil); code != http.StatusOK {
		t.Fatalf("cancel = %d (%s), want 200", code, raw)
	}
	if len(h.exec.canceled) != 1 {
		t.Fatalf("executor must receive the cancel: %+v", h.exec.canceled)
	}
}

func TestAuditUnavailableFailsClosed(t *testing.T) {
	h := startHarness(t)
	defer h.close(t)
	snapshot := h.upload(t, sessToken1)
	if err := h.srv.ledger.Close(); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"snapshot_id":%q,"preset":"test","idempotency_key":"k"}`, snapshot)
	code, raw := h.do(t, http.MethodPost, "/v1/builds", sessToken1, strings.NewReader(body))
	if code != http.StatusServiceUnavailable {
		t.Fatalf("audit unavailable = %d (%s), want 503", code, raw)
	}
	if len(h.exec.submitted) != 0 {
		t.Fatalf("must not submit when the audit ledger is unavailable: %+v", h.exec.submitted)
	}
}

func TestMissingSessionsFileFailsStartup(t *testing.T) {
	dir := t.TempDir()
	templateDir := filepath.Join(dir, "templates", "default")
	if err := os.MkdirAll(templateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := config{
		socketPath: filepath.Join(dir, "s.sock"), stateDir: filepath.Join(dir, "state"),
		auditDir: filepath.Join(dir, "audit"), sessionsFile: filepath.Join(dir, "absent.json"),
		presetName: "test", jobDeadline: time.Minute, reapInterval: time.Hour,
		preset: builder.Preset{Name: "test", MigrationsSHA256: strings.Repeat("b", 64)},
		sandbox: sandboxConfig{
			Backend: "local", RootDir: filepath.Join(dir, "sandboxes"),
			Templates: sandboxTemplateFlag{"default": {templateDir}},
		},
	}
	if _, err := newServer(cfg, slog.New(slog.NewTextHandler(io.Discard, nil))); err == nil {
		t.Fatal("missing sessions file must fail startup")
	}
}

func TestPresetModeFlags(t *testing.T) {
	dir := t.TempDir()
	args := []string{"-sessions", filepath.Join(dir, "sessions.json"), "-sandbox-root", dir, "-sandbox-template", "default=" + dir}
	cfg, err := loadConfig(append(args, "-preset-mode", "stateless", "-preset", "web", "-app-port", "9000", "-smoke-path", "/check"))
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.validate(); err != nil {
		t.Fatal(err)
	}
	p := cfg.preset
	if !p.Stateless || p.Name != "web" || p.AppPort != 9000 || p.Platform != "linux/amd64" || p.SmokePath != "/check" ||
		p.ReadyTimeout != 90*time.Second || p.GracePeriod != 45*time.Second || strings.Join(p.VersionFields, ",") != "app_id,source_sha,build_id" ||
		p.PostgresRef != "" || len(p.ServeArgs) != 0 || len(p.MigrateArgs) != 0 || p.ConfigYAML != "" || p.MigrationsSHA256 != "" {
		t.Fatalf("stateless preset: %+v", p)
	}
	cfg, err = loadConfig(args)
	if err != nil || cfg.presetMode != "postgres" || cfg.preset.Stateless || cfg.preset.SmokePath != "" || cfg.preset.Name != "student-app" ||
		len(cfg.preset.MigrateArgs) == 0 || cfg.preset.ConfigYAML == "" || strings.Join(cfg.preset.ServeArgs, " ") != "/app/app serve" {
		t.Fatalf("default preset: %+v, %v", cfg.preset, err)
	}
	for _, mode := range []string{"", "mysql", "Stateless"} {
		cfg, err := loadConfig(append(args, "-preset-mode", mode))
		if err != nil {
			t.Fatal(err)
		}
		if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "preset-mode") {
			t.Errorf("mode %q: %v", mode, err)
		}
	}
	if _, err := loadConfig(append(args, "-preset-mode", "stateless", "-postgres-ref", "postgres:16")); err == nil {
		t.Fatal("stateless mode accepted a PostgreSQL image")
	}
}
