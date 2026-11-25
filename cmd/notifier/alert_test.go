package main

// alert_test.go — 标准告警载荷校验、runbook 映射、必达管线（failover + 落盘兜底 + 补投）
// 与 /v1/alerts 入口严格解码验收。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNewAlertValidation(t *testing.T) {
	base := AlertIntake{
		Severity:    "P1_HIGH",
		AppID:       "student-app",
		Environment: "production",
		ErrCode:     ErrManualRequired,
		Summary:     "rollback failed on both slots",
	}
	if _, err := NewAlert(base); err != nil {
		t.Fatalf("valid intake rejected: %v", err)
	}

	// 非法 severity。
	bad := base
	bad.Severity = "P3_WHATEVER"
	if _, err := NewAlert(bad); err == nil {
		t.Fatal("invalid severity must be rejected")
	}

	// 非法 err_code（runbook 文件名注入）。
	bad = base
	bad.ErrCode = "../../etc/passwd"
	if _, err := NewAlert(bad); err == nil {
		t.Fatal("path-injection err_code must be rejected")
	}
	bad.ErrCode = "x"
	if _, err := NewAlert(bad); err == nil {
		t.Fatal("too-short err_code must be rejected")
	}

	// 必填缺失。
	bad = base
	bad.AppID = ""
	if _, err := NewAlert(bad); err == nil {
		t.Fatal("missing app_id must be rejected")
	}
	bad = base
	bad.Summary = "  "
	if _, err := NewAlert(bad); err == nil {
		t.Fatal("blank summary must be rejected")
	}
	bad = base
	bad.Timestamp = "not-rfc3339"
	if _, err := NewAlert(bad); err == nil {
		t.Fatal("bad timestamp must be rejected")
	}
}

func TestAlertSeverityDefaultsAndRunbookMapping(t *testing.T) {
	cases := []struct {
		code string
		sev  string
	}{
		{ErrManualRequired, "P0_CRITICAL"},
		{ErrMigrationDriftOrTamper, "P0_CRITICAL"},
		{ErrInitialDeployFailed, "P1_HIGH"},
		{ErrDependencyDBDown, "P1_HIGH"},
		{ErrMigrationSQLFailed, "P1_HIGH"},
		{ErrAutoRollbackCompleted, "P1_HIGH"},
		{ErrBackupFailed, "P1_HIGH"},
		{ErrHostDiskUsageHigh, "P2_WARN"},
		{ErrTLSCertExpiring, "P2_WARN"},
		{"ERR_SOMETHING_NEW", "P1_HIGH"}, // 未知码按 P1 必达
	}
	for _, c := range cases {
		a, err := NewAlert(AlertIntake{
			AppID:       "student-app",
			Environment: "production",
			ErrCode:     c.code,
			Summary:     "s",
		})
		if err != nil {
			t.Fatalf("code %s: %v", c.code, err)
		}
		if a.Severity != c.sev {
			t.Fatalf("code %s: severity = %s want %s", c.code, a.Severity, c.sev)
		}
		if a.RunbookPath != "student-ops/runbooks/"+c.code+".md" {
			t.Fatalf("code %s: runbook = %s", c.code, a.RunbookPath)
		}
	}
}

func TestAlertRenderRedactsSecrets(t *testing.T) {
	a, err := NewAlert(AlertIntake{
		AppID:       "student-app",
		Environment: "production",
		ReleaseID:   "prod-129845102-1",
		ErrCode:     ErrManualRequired,
		Summary:     "db check failed dsn=postgres://svc:SuperSecret9@db.internal:5432/app token=ghp_16CharTokenData9x and password=hunter2restart",
	})
	if err != nil {
		t.Fatal(err)
	}
	rendered := a.RenderText()
	for _, leak := range []string{"SuperSecret9", "ghp_16CharTokenData9x", "hunter2restart"} {
		if strings.Contains(rendered, leak) {
			t.Fatalf("leaked secret %q in rendered alert:\n%s", leak, rendered)
		}
	}
	if !strings.Contains(rendered, "runbook_path: student-ops/runbooks/ManualRequired.md") {
		t.Fatalf("missing runbook line:\n%s", rendered)
	}
}

func TestAlertReleaseIDDefaultsPlaceholder(t *testing.T) {
	a, err := NewAlert(AlertIntake{
		AppID:       "shipmate-core",
		Environment: "production",
		ErrCode:     ErrHostDiskUsageHigh,
		Summary:     "disk 91%",
	})
	if err != nil {
		t.Fatal(err)
	}
	if a.ReleaseID != "-" {
		t.Fatalf("release_id = %q want \"-\"", a.ReleaseID)
	}
}

func newTestAlerter(t *testing.T, chans ...Channel) (*Alerter, *AlertSpool) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), defaultSpoolSubdir)
	spool := &AlertSpool{dir: filepath.Join(dir, "alerts"), deadDir: filepath.Join(dir, "dead")}
	if err := os.MkdirAll(spool.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(spool.deadDir, 0o700); err != nil {
		t.Fatal(err)
	}
	return &Alerter{
		channels:  chans,
		spool:     spool,
		log:       discardLogger(),
		attempts:  1,
		timeout:   2 * time.Second,
		maxAgeSec: 24 * 3600,
	}, spool
}

func sampleAlert(t *testing.T) *Alert {
	t.Helper()
	a, err := NewAlert(AlertIntake{
		AppID:       "student-app",
		Environment: "production",
		ReleaseID:   "prod-1",
		ErrCode:     ErrManualRequired,
		Summary:     "both slots unhealthy",
	})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestDispatchFailoverChain(t *testing.T) {
	down := &recordingChannel{fail: true}
	up := &recordingChannel{}
	al, _ := newTestAlerter(t, down, up)

	status, err := al.Dispatch(context.Background(), sampleAlert(t))
	if err != nil || status != "sent" {
		t.Fatalf("status=%s err=%v", status, err)
	}
	if up.count() != 1 || down.count() != 0 {
		t.Fatalf("failover broken: up=%d down-recorder=%d", up.count(), down.count())
	}
}

func TestDispatchAllChannelsFailSpools(t *testing.T) {
	down1 := &recordingChannel{fail: true}
	down2 := &recordingChannel{fail: true}
	al, spool := newTestAlerter(t, down1, down2)

	status, err := al.Dispatch(context.Background(), sampleAlert(t))
	if err != nil {
		t.Fatalf("spool fallback must not fail: %v", err)
	}
	if status != "spooled" {
		t.Fatalf("status = %s", status)
	}
	items, err := spool.List()
	if err != nil || len(items) != 1 {
		t.Fatalf("spool items = %d err=%v", len(items), err)
	}
	if items[0].Alert.ErrCode != ErrManualRequired {
		t.Fatalf("spooled alert err_code = %s", items[0].Alert.ErrCode)
	}

	// 通道恢复后补投成功并清理落盘。
	up := &recordingChannel{}
	al.channels = []Channel{up}
	sent, remaining, dead := al.DrainSpool(context.Background())
	if sent != 1 || remaining != 0 || dead != 0 || up.count() != 1 {
		t.Fatalf("sent=%d remaining=%d dead=%d count=%d", sent, remaining, dead, up.count())
	}
	items, _ = spool.List()
	if len(items) != 0 {
		t.Fatalf("spool must be empty, got %d", len(items))
	}
}

func TestSpoolExpiryMovesToDead(t *testing.T) {
	al, spool := newTestAlerter(t, &recordingChannel{})
	al.maxAgeSec = 1
	old := sampleAlert(t)
	old.Timestamp = time.Now().UTC().Add(-2 * time.Hour).Format(time.RFC3339)
	if err := spool.Put(old); err != nil {
		t.Fatal(err)
	}
	up := &recordingChannel{}
	al.channels = []Channel{up}
	sent, remaining, dead := al.DrainSpool(context.Background())
	if sent != 0 || remaining != 0 || dead != 1 {
		t.Fatalf("sent=%d remaining=%d dead=%d", sent, remaining, dead)
	}
	entries, err := os.ReadDir(spool.deadDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("dead dir entries = %d err=%v", len(entries), err)
	}
}

func TestDispatchRetriesWithinChannel(t *testing.T) {
	flake := &flakyChannel{failuresBeforeSuccess: 2}
	al, _ := newTestAlerter(t, flake)
	al.attempts = 3
	al.backoffs = []time.Duration{time.Millisecond}
	status, err := al.Dispatch(context.Background(), sampleAlert(t))
	if err != nil || status != "sent" {
		t.Fatalf("status=%s err=%v", status, err)
	}
	if flake.calls != 3 {
		t.Fatalf("calls = %d want 3", flake.calls)
	}
}

type flakyChannel struct {
	calls                 int
	failuresBeforeSuccess int
}

func (f *flakyChannel) Name() string { return "flaky" }

func (f *flakyChannel) Send(_ context.Context, a *Alert) error {
	f.calls++
	if f.calls <= f.failuresBeforeSuccess {
		return errTestChannel
	}
	return nil
}

var errTestChannel = errors.New("channel temporarily down")

// ---- /v1/alerts 控制面入口 ----

func newIntakeTestBackend(t *testing.T) (*serveBackend, *recordingChannel) {
	t.Helper()
	cfg := testConfig(t)
	recorder := &recordingChannel{}
	al := &Alerter{
		channels: []Channel{recorder},
		spool: &AlertSpool{
			dir:     filepath.Join(cfg.StateDir, defaultSpoolSubdir, "alerts"),
			deadDir: filepath.Join(cfg.StateDir, defaultSpoolSubdir, "dead"),
		},
		log:      discardLogger(),
		attempts: 1,
		timeout:  2 * time.Second,
	}
	if err := os.MkdirAll(al.spool.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(al.spool.deadDir, 0o700); err != nil {
		t.Fatal(err)
	}
	logcap := newCaptureLogger()
	return &serveBackend{
		cfg:      cfg,
		log:      logcap.log,
		alerter:  al,
		sessions: nil,
		wake:     nil,
	}, recorder
}

func postJSONToBackend(t *testing.T, b *serveBackend, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/alerts", strings.NewReader(body))
	rec := httptest.NewRecorder()
	b.handleAlertIntake(rec, req)
	return rec
}

func TestAlertIntakeHTTPRoundTrip(t *testing.T) {
	b, recorder := newIntakeTestBackend(t)

	rec := postJSONToBackend(t, b, `{
		"severity": "P0_CRITICAL",
		"app_id": "student-app",
		"environment": "production",
		"release_id": "prod-129845102-1",
		"err_code": "ManualRequired",
		"summary": "rollback target also unhealthy"
	}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("got %d body=%s want 200", rec.Code, rec.Body.String())
	}
	var reply map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil {
		t.Fatal(err)
	}
	if reply["status"] != "sent" || reply["err_code"] != "ManualRequired" {
		t.Fatalf("reply = %v", reply)
	}
	if recorder.count() != 1 {
		t.Fatalf("channel deliveries = %d", recorder.count())
	}
	got := recorder.deliveries()[0]
	if got.RunbookPath != "student-ops/runbooks/ManualRequired.md" {
		t.Fatalf("runbook = %s", got.RunbookPath)
	}
	if got.Timestamp == "" {
		t.Fatal("timestamp must be auto-filled")
	}
}

func TestAlertIntakeStrictSchema(t *testing.T) {
	b, _ := newIntakeTestBackend(t)

	cases := []struct {
		name string
		body string
		code int
	}{
		{"unknown field", `{"err_code":"X_ERR","app_id":"a","environment":"e","summary":"s","extra":1}`, http.StatusBadRequest},
		{"duplicate key", `{"err_code":"X_ERR","err_code":"X_ERR","app_id":"a","environment":"e","summary":"s"}`, http.StatusBadRequest},
		{"trailing garbage", `{"err_code":"X_ERR","app_id":"a","environment":"e","summary":"s"} trailing`, http.StatusBadRequest},
		{"bad severity", `{"severity":"P9","err_code":"X_ERR","app_id":"a","environment":"e","summary":"s"}`, http.StatusBadRequest},
		{"missing summary", `{"err_code":"X_ERR","app_id":"a","environment":"e"}`, http.StatusBadRequest},
		{"bad err_code", `{"err_code":"a/b","app_id":"a","environment":"e","summary":"s"}`, http.StatusBadRequest},
		{"oversize body", `{"err_code":"X_ERR","app_id":"a","environment":"e","summary":"` + strings.Repeat("x", 300*1024) + `"}`, http.StatusRequestEntityTooLarge},
	}
	for _, c := range cases {
		rec := postJSONToBackend(t, b, c.body)
		if rec.Code != c.code {
			t.Fatalf("%s: got %d want %d body=%s", c.name, rec.Code, c.code, rec.Body.String())
		}
	}
}

func TestAlertIntakeFallsBackToSpoolWhenChannelsDown(t *testing.T) {
	b, _ := newIntakeTestBackend(t)
	b.alerter.channels = []Channel{&recordingChannel{fail: true}}

	rec := postJSONToBackend(t, b, `{"err_code":"ERR_BACKUP_FAILED","app_id":"scripts","environment":"production","summary":"backup upload failed"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("got %d body=%s", rec.Code, rec.Body.String())
	}
	var reply map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &reply)
	if reply["status"] != "spooled" {
		t.Fatalf("status = %v", reply["status"])
	}
	// DEP07 语义：AgentKit 在不在线与告警通道无关；通道恢复后补投。
	up := &recordingChannel{}
	b.alerter.channels = []Channel{up}
	sent, remaining, dead := b.alerter.DrainSpool(context.Background())
	if sent != 1 || remaining != 0 || dead != 0 {
		t.Fatalf("sent=%d remaining=%d dead=%d", sent, remaining, dead)
	}
	if got := up.deliveries()[0]; got.ErrCode != ErrBackupFailed {
		t.Fatalf("err_code = %s", got.ErrCode)
	}
}
