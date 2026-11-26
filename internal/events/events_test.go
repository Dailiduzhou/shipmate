package events

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Dailiduzhou/shipmate/internal/schema"
)

func TestErrorCodesDictionaryMatchesImplementation(t *testing.T) {
	// 与 implementation.md §2.2 错误码字典逐字对齐（防止零漂移）。
	want := map[string]bool{
		// Broker
		"ERR_AUTH_INVALID":          false,
		"ERR_SCHEMA_STRICT":         false,
		"ERR_POLICY_PROTECTED_PATH": false,
		"ERR_AUDIT_UNAVAILABLE":     false,
		// Migrate
		"ERR_MIGRATION_BUNDLE_MISMATCH": false,
		"ERR_MIGRATION_LOCK_BUSY":       false,
		"ERR_MIGRATION_DRIFT_OR_TAMPER": false,
		"ERR_MIGRATION_SQL_FAILED":      false,
		// Deployer
		"ALREADY_APPLIED":           false,
		"ERR_MANIFEST_UNAUTHORIZED": false,
		"ERR_DEPENDENCY_DB_DOWN":    false,
		"INITIAL_DEPLOY_FAILED":     false,
		"ManualRequired":            false,
	}
	for _, code := range ErrCodes() {
		if _, ok := want[code]; !ok {
			t.Fatalf("unexpected extra error code %q", code)
		}
		want[code] = true
	}
	for code, seen := range want {
		if !seen {
			t.Fatalf("dictionary missing error code %q", code)
		}
	}
	if got := ErrCodeSchemaStrict; got != schema.ErrCodeSchemaStrict {
		t.Fatalf("schema.Strict error code drift: %s != %s", got, schema.ErrCodeSchemaStrict)
	}
}

func TestMigrateExitCodeMapping(t *testing.T) {
	for exit, want := range map[int]string{
		41: ErrCodeMigrationBundleMismatch,
		42: ErrCodeMigrationLockBusy,
		43: ErrCodeMigrationDriftOrTamper,
		44: ErrCodeMigrationSQLFailed,
	} {
		code, ok := MigrateErrCode(exit)
		if !ok || code != want {
			t.Fatalf("exit %d → %q (ok=%v), want %q", exit, code, ok, want)
		}
		back, ok := MigrateExitCode(want)
		if !ok || back != exit {
			t.Fatalf("err code %q → exit %d, want %d", want, back, exit)
		}
	}
	if _, ok := MigrateErrCode(45); ok {
		t.Fatalf("unknown migrate exit must not map")
	}
	if _, ok := MigrateExitCode("whatever"); ok {
		t.Fatalf("unknown migrate code must not map")
	}
}

func TestRunbookPathBinding(t *testing.T) {
	if got := RunbookPath(ErrCodeManifestUnauthorized); got != "runbooks/ERR_MANIFEST_UNAUTHORIZED.md" {
		t.Fatalf("runbook path wrong: %s", got)
	}
	if got := RunbookPath(CodeManualRequired); got != "runbooks/ManualRequired.md" {
		t.Fatalf("ManualRequired casing must be preserved: %s", got)
	}
	for _, bad := range []string{"", "../secrets", "x/yz", "a b", "code.md"} {
		if got := RunbookPath(bad); got != "" {
			t.Fatalf("illegal err code %q must not bind runbook, got %q", bad, got)
		}
	}
}

func TestSeverities(t *testing.T) {
	if SeverityP0Critical != "P0_CRITICAL" || SeverityP1High != "P1_HIGH" || SeverityP2Warn != "P2_WARN" {
		t.Fatalf("severity enums drifted")
	}
}

func TestStepNameConvention(t *testing.T) {
	for _, s := range []string{StepVerifyAuthorization, StepRunExpandMigration, StepSwitchCaddyRoute,
		StepObserveWindow, StepRollbackCaddyRoute, StepPreflight, StepStartCandidate, StepReconcile} {
		if !stepRe.MatchString(s) {
			t.Fatalf("step constant %q violates step schema pattern", s)
		}
	}
}

func newWriter(t *testing.T) (*Writer, string, string) {
	t.Helper()
	dir := t.TempDir()
	eventsPath := filepath.Join(dir, "deploy-events.jsonl")
	timingsPath := filepath.Join(dir, "timings.json")
	w, err := Open(eventsPath, timingsPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close() })
	return w, eventsPath, timingsPath
}

func TestEmitWritesContractLineAndTimings(t *testing.T) {
	w, eventsPath, timingsPath := newWriter(t)

	if err := w.EmitStep("prod-129845102-1", StepVerifyAuthorization, StatusSuccess, 642*time.Millisecond, "",
		"verified ops run 129845102 and immutable commit 3c59dc0"); err != nil {
		t.Fatal(err)
	}
	if err := w.EmitStep("prod-129845102-1", StepSwitchCaddyRoute, StatusSuccess, 310*time.Millisecond, "",
		"switched upstream 127.0.0.1:18080 -> 127.0.0.1:18081"); err != nil {
		t.Fatal(err)
	}
	if err := w.EmitStep("prod-129845102-1", StepStartCandidate, StatusFailure, 1200*time.Millisecond,
		ErrCodeManifestUnauthorized, "candidate readyz 503"); err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(eventsPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("want 3 event lines, got %d", len(lines))
	}
	var ev Event
	if err := json.Unmarshal([]byte(lines[0]), &ev); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(lines[0], `{"timestamp":"`) || strings.Index(lines[0], `"release_id":"prod-129845102-1"`) > strings.Index(lines[0], `"step":"verify_authorization"`) {
		t.Fatalf("event field ordering drifted: %s", lines[0])
	}
	if strings.Index(lines[0], `"status":"success"`) > strings.Index(lines[0], `"duration_ms":642`) ||
		strings.Index(lines[0], `"err_code":""`) < strings.Index(lines[0], `"duration_ms":642`) ||
		strings.Index(lines[0], `"message":"verified`) < strings.Index(lines[0], `"err_code":""`) ||
		!strings.HasSuffix(lines[0], `verified ops run 129845102 and immutable commit 3c59dc0"}`) {
		t.Fatalf("event field tail drifted: %s", lines[0])
	}
	// 每行均通过 internal/schema 的 deploy-event Schema（跨包契约锁）。
	for _, line := range lines {
		if err := schema.Validate(schema.NameDeployEvent, []byte(line)); err != nil {
			t.Fatalf("emitted line violates schema: %v\nline: %s", err, line)
		}
	}

	// timings.json 聚合了步骤耗时、墙钟与失败计数。
	td, err := os.ReadFile(timingsPath)
	if err != nil {
		t.Fatal(err)
	}
	var doc TimingsDoc
	if err := json.Unmarshal(td, &doc); err != nil {
		t.Fatal(err)
	}
	rel := doc.Releases["prod-129845102-1"]
	if rel == nil {
		t.Fatalf("missing release timing: %s", td)
	}
	if rel.TotalStepMS != 642+310+1200 || rel.FailureCount != 1 || len(rel.Steps) != 3 {
		t.Fatalf("release timing wrong: %+v", rel)
	}
	if rel.Steps[StepSwitchCaddyRoute].DurationMS != 310 || rel.Steps[StepStartCandidate].ErrCode != ErrCodeManifestUnauthorized {
		t.Fatalf("step timings wrong: %+v", rel.Steps)
	}
	if rel.FirstEventAt == "" || rel.LastEventAt == "" {
		t.Fatalf("boundary timestamps missing")
	}
}

func TestEmitValidationAndFailures(t *testing.T) {
	w, _, _ := newWriter(t)
	cases := []struct {
		name string
		ev   Event
	}{
		{"bad step", Event{ReleaseID: "r-1", Step: "Bad Step", Status: StatusSuccess, Message: "x"}},
		{"empty step", Event{ReleaseID: "r-1", Status: StatusSuccess, Message: "x"}},
		{"bad status", Event{ReleaseID: "r-1", Step: "ok_step", Status: "running", Message: "x"}},
		{"success with err_code", Event{ReleaseID: "r-1", Step: "ok_step", Status: StatusSuccess, ErrCode: ErrCodeManifestUnauthorized, Message: "x"}},
		{"failure without err_code", Event{ReleaseID: "r-1", Step: "ok_step", Status: StatusFailure, Message: "x"}},
		{"failure with invalid err_code", Event{ReleaseID: "r-1", Step: "ok_step", Status: StatusFailure, ErrCode: "../evil", Message: "x"}},
		{"negative duration", Event{ReleaseID: "r-1", Step: "ok_step", Status: StatusSuccess, DurationMS: -1, Message: "x"}},
		{"bad timestamp", Event{ReleaseID: "r-1", Timestamp: "2026-13-99T00:00:00Z", Step: "ok_step", Status: StatusSuccess, Message: "x"}},
		{"empty release_id", Event{Step: "ok_step", Status: StatusSuccess, Message: "x"}},
		{"bad release_id", Event{ReleaseID: "Bad Release", Step: "ok_step", Status: StatusSuccess, Message: "x"}},
	}
	for _, tc := range cases {
		if err := w.Emit(tc.ev); err == nil {
			t.Fatalf("%s: must be rejected: %+v", tc.name, tc.ev)
		}
	}
	// 校验失败零副作用：此前成功写入一个事件，现仍只有一行。
	if err := w.EmitStep("r-ok", StepReconcile, StatusSuccess, 0, "", "noop"); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(w.path)
	if n := strings.Count(string(data), "\n"); n != 1 {
		t.Fatalf("invalid events must not be written, lines=%d", n)
	}
}

func TestEventMessageTruncated(t *testing.T) {
	w, _, _ := newWriter(t)
	long := strings.Repeat("α", 4000) // 多字节确保按字符（rune）而非字节截断
	if err := w.EmitStep("r-1", StepPreflight, StatusSuccess, time.Millisecond, "", long); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(w.path)
	var ev Event
	if err := json.Unmarshal([]byte(strings.Split(strings.TrimRight(string(data), "\n"), "\n")[0]), &ev); err != nil {
		t.Fatal(err)
	}
	if runes := len([]rune(ev.Message)); runes > maxMessageLen {
		t.Fatalf("message not truncated to <=%d chars: %d", maxMessageLen, runes)
	}
	if err := schema.Validate(schema.NameDeployEvent, []byte(strings.Split(strings.TrimRight(string(data), "\n")[0:0]+string(data), "\n")[0])); err != nil {
		t.Fatalf("truncated line must still satisfy schema: %v", err)
	}
}

func TestWriterReopenContinuesTimings(t *testing.T) {
	w, eventsPath, timingsPath := newWriter(t)
	w.EmitStep("prod-x-1", StepSwitchCaddyRoute, StatusSuccess, 310*time.Millisecond, "", "switched")
	w.Close()

	w2, err := Open(eventsPath, timingsPath)
	if err != nil {
		t.Fatal(err)
	}
	defer w2.Close()
	// 重新打开后累计继续而不是清零。
	if err := w2.EmitStep("prod-x-1", StepObserveWindow, StatusFailure, 10*time.Second, ErrCodeDependencyDBDown, "db down"); err != nil {
		t.Fatal(err)
	}
	rel := w2.Timings()["prod-x-1"]
	if rel == nil || rel.TotalStepMS != 310+10000 || rel.FailureCount != 1 {
		t.Fatalf("timings not preserved across reopen: %+v", rel)
	}
	data, _ := os.ReadFile(eventsPath)
	if strings.Count(string(data), "\n") != 2 {
		t.Fatalf("events must append across reopen, got %q", data)
	}
}

func TestTimingsDisabledWhenEmpty(t *testing.T) {
	dir := t.TempDir()
	eventsPath := filepath.Join(dir, "deploy-events.jsonl")
	w, err := Open(eventsPath, "")
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if err := w.EmitStep("r", StepSwitchCaddyRoute, StatusSuccess, time.Second, "", "ok"); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("timings must not be created when disabled, dir=%v", entries)
	}
}

func TestAtomicWriteFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	if err := AtomicWriteFile(path, []byte(`{"a":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != `{"a":1}` {
		t.Fatalf("atomic write content wrong: %q %v", data, err)
	}
	fi, _ := os.Stat(path)
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("atomic write perm wrong: %v", fi.Mode())
	}
	// 覆盖更新等价于原子替换。
	if err := AtomicWriteFile(path, []byte(`{"a":2}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(path); string(data) != `{"a":2}` {
		t.Fatalf("overwrite failed: %q", data)
	}
	// 临时文件无残骸。
	for _, e := range mustReadDir(t, dir) {
		if strings.HasPrefix(e, ".tmp-") {
			t.Fatalf("temp leftover: %s", e)
		}
	}
	// 父目录不存在 → 明确报错，不创建半成品。
	if err := AtomicWriteFile(filepath.Join(dir, "no/such/dir/f"), []byte("x"), 0o600); err == nil {
		t.Fatalf("missing dir must fail")
	}
}

func mustReadDir(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestAtomicWriteCrashWindowConsistency(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "journal.json")
	// 先写入旧版本，再在“崩溃窗口”中并发原子更新；任何时刻读到的都是完整版本。
	if err := AtomicWriteFile(path, []byte("v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 50; i++ {
			if err := AtomicWriteFile(path, []byte("v2"), 0o600); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	for i := 0; i < 100; i++ {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		switch string(data) {
		case "v1", "v2":
		default:
			t.Fatalf("torn content observed: %q", data)
		}
	}
	<-done
}

func TestTrimToLimit(t *testing.T) {
	if got := TrimToLimit("hello", 10); got != "hello" {
		t.Fatalf("unnecessary trim: %q", got)
	}
	long := strings.Repeat("a", 3000)
	if got := TrimToLimit(long, 10); got != "aaaaaaaaa…" {
		t.Fatalf("trim wrong: %q", got)
	}
	if got := TrimToLimit("中文测试内容", 3); got != "中文…" {
		t.Fatalf("rune trim wrong: %q", got)
	}
	if got := TrimToLimit("x", 0); got != "" {
		t.Fatalf("zero limit wrong: %q", got)
	}
}

// TestAlertCodesHaveRunbooks 强制「告警码 → 值守手册」的零漂移对应关系：
// internal/events.AlertCodes() 中每一码都必须在 student-ops/runbooks/<code>.md 有手册。
func TestAlertCodesHaveRunbooks(t *testing.T) {
	for _, code := range AlertCodes() {
		rel := RunbookPath(code)
		if rel == "" {
			t.Fatalf("alert code %q is not a valid error code", code)
		}
		path := filepath.Join("..", "..", "student-ops", rel)
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("alert code %q has no runbook at %s: %v", code, path, err)
		}
	}
}

// TestRunbookPathRejectsTraversal 保证错误码不会拼出越界路径。
func TestRunbookPathRejectsTraversal(t *testing.T) {
	for _, bad := range []string{"", "../../etc/passwd", "ERR/X", "ERR X", strings.Repeat("A", 65)} {
		if got := RunbookPath(bad); got != "" {
			t.Fatalf("RunbookPath(%q) = %q, want empty", bad, got)
		}
	}
}
