package statemachine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Dailiduzhou/shipmate/internal/events"
	"github.com/Dailiduzhou/shipmate/internal/releaseauth"
	"github.com/Dailiduzhou/shipmate/internal/schema"
)

func TestLoadStateStrictAndFresh(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")

	// 文件不存在 → 空白初始状态。
	st, err := LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.ActiveSlot != "" || st.FailedReleaseIDs == nil {
		t.Fatalf("fresh state expected: %+v", st)
	}

	// 未知字段 → ERR_STATE_DAMAGED（Fail-Closed）。
	if err := os.WriteFile(path, []byte(`{"schema_version":1,"last_successful_generation":5,
		"failed_release_ids":[],"manual_required":false,"updated_at":"x","sneaky":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadState(path); err == nil || !strings.Contains(err.Error(), releaseauth.ErrCodeStateDamaged) {
		t.Fatalf("unknown fields must be rejected fail-closed, got %v", err)
	}

	// 空文件 → 损坏。
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadState(path); err == nil {
		t.Fatal("empty state file must be rejected")
	}

	// 缺必需字段 → 损坏。
	if err := os.WriteFile(path, []byte(`{"schema_version":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadState(path); err == nil {
		t.Fatal("partial state must be rejected")
	}
}

func TestLoadJournalStrict(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "journal.json")

	// 缺失 → 无事务。
	j, err := LoadJournal(path)
	if err != nil || j != nil {
		t.Fatalf("missing journal must be nil,nil; got %v %v", j, err)
	}

	good := `{` +
		`"schema_version":1,` +
		`"in_progress":true,` +
		`"release_id":"prod-129845102-1",` +
		`"generation":18,` +
		`"manifest_hash":"` + strings.Repeat("8", 64) + `",` +
		`"phase":"Switching",` +
		`"previous_slot":"blue",` +
		`"target_slot":"green",` +
		`"target_image":"ghcr.io/shipmate-demo/student-app@sha256:` + strings.Repeat("4", 64) + `",` +
		`"target_source_sha":"` + strings.Repeat("9", 40) + `",` +
		`"migration_mode":"expand",` +
		`"migration_target_version":2,` +
		`"migration_completed":true,` +
		`"migration_exit_code":0,` +
		`"updated_at":"2026-11-25T10:15:27Z"}`
	if err := AtomicWriteFile(path, []byte(good), 0o600); err != nil {
		t.Fatal(err)
	}
	j, err = LoadJournal(path)
	if err != nil {
		t.Fatalf("PRD §8.3 journal fixture must parse: %v", err)
	}
	if j.Phase != PhaseSwitching || !j.MigrationCompleted || j.MigrationMode != releaseauth.MigrationExpand {
		t.Fatalf("journal fields wrong: %+v", j)
	}

	// 非法相位 → 损坏。
	bad := strings.Replace(good, `"phase":"Switching"`, `"phase":"Halfway"`, 1)
	if err := AtomicWriteFile(path, []byte(bad), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadJournal(path); err == nil {
		t.Fatal("unknown phase must be rejected")
	}
}

func TestQuarantineIsIdempotentAndBounded(t *testing.T) {
	st := NewState()
	for i := 0; i < MaxFailedReleaseIDs+10; i++ {
		st.QuarantineFailed("prod-" + strings.Repeat("9", 3))
	}
	st = NewState()
	if ok := st.QuarantineFailed("prod-a"); !ok {
		t.Fatal("first quarantine must record")
	}
	if ok := st.QuarantineFailed("prod-a"); ok {
		t.Fatal("duplicate quarantine must be idempotent")
	}
	for i := 0; i < MaxFailedReleaseIDs; i++ {
		st.QuarantineFailed("prod-bulk")
	}
	if len(st.FailedReleaseIDs) > MaxFailedReleaseIDs {
		t.Fatalf("isolation list must be bounded: %d", len(st.FailedReleaseIDs))
	}
}

func TestAtomicWriteReplacesContentAndMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "f.json")
	if err := AtomicWriteFile(path, []byte("v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := AtomicWriteFile(path, []byte("v2"), 0o600); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil || string(raw) != "v2" {
		t.Fatalf("atomic replace failed: %q %v", raw, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode must be 0600, got %v", info.Mode())
	}
	// 无残留临时文件。
	entries, _ := os.ReadDir(filepath.Dir(path))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") && strings.Contains(e.Name(), "tmp-") {
			t.Fatalf("temp file leaked: %s", e.Name())
		}
	}
}

func TestFlockSerializesConcurrentAcquire(t *testing.T) {
	path := filepath.Join(t.TempDir(), "student-deployer.lock")
	first, err := AcquireHostLock(context.Background(), path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	errCh := make(chan error, 1)
	go func() {
		if _, err := AcquireHostLock(context.Background(), path, 150*time.Millisecond); err != nil {
			errCh <- err
		} else {
			errCh <- nil
		}
	}()
	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("second acquirer must time out while lock held")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("lock acquisition goroutine did not finish")
	}
	first.Release()
	second, err := AcquireHostLock(context.Background(), path, time.Second)
	if err != nil {
		t.Fatalf("after release must be acquirable: %v", err)
	}
	second.Release()
}

func TestEventLogPersistsEventsAndTimings(t *testing.T) {
	dir := t.TempDir()
	el, err := NewEventLog(filepath.Join(dir, "deploy-events.jsonl"), filepath.Join(dir, "timings.json"))
	if err != nil {
		t.Fatal(err)
	}
	now := newFakeClock().Now()
	if err := el.Emit(now, "prod-r18-1", StepSwitchCaddyRoute, EventStatusSuccess, 310*time.Millisecond, "",
		"switched upstream 127.0.0.1:18080 -> 127.0.0.1:18081"); err != nil {
		t.Fatal(err)
	}
	if err := el.Emit(now, "prod-r18-1", StepRunExpandMigration, EventStatusFailed, 1820*time.Millisecond,
		releaseauth.ErrCodeMigrationSQLFailed, "exit 44"); err != nil {
		t.Fatal(err)
	}

	raw, err := os.ReadFile(filepath.Join(dir, "deploy-events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 events, got %d", len(lines))
	}
	if !strings.Contains(lines[0], `"switch_caddy_route"`) || !strings.Contains(lines[0], `"duration_ms":310`) {
		t.Fatalf("PRD §8.4 event shape violated: %s", lines[0])
	}
	if !strings.Contains(lines[1], `"err_code":"ERR_MIGRATION_SQL_FAILED"`) {
		t.Fatalf("failed events must carry err_code: %s", lines[1])
	}
	if !strings.Contains(lines[1], `"status":"failure"`) {
		t.Fatalf("deployer failed status must map to contract failure: %s", lines[1])
	}
	for i, line := range lines {
		if err := schema.Validate(schema.NameDeployEvent, []byte(line)); err != nil {
			t.Fatalf("line %d violates deploy-event schema: %v: %s", i, err, line)
		}
	}

	rawT, err := os.ReadFile(filepath.Join(dir, "timings.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc events.TimingsDoc
	if err := json.Unmarshal(rawT, &doc); err != nil {
		t.Fatalf("timings.json must be a TimingsDoc: %v", err)
	}
	rel := doc.Releases["prod-r18-1"]
	if rel == nil || rel.TotalStepMS != 2130 || rel.FailureCount != 1 {
		t.Fatalf("timings per-release aggregation broken: %s", rawT)
	}
	if step := rel.Steps[StepRunExpandMigration]; step == nil || step.DurationMS != 1820 || step.Status != events.StatusFailure {
		t.Fatalf("timings step aggregation broken: %s", rawT)
	}
}

// TestEventLogMapsInternalStatusesToContract 固化 deployer 内部状态到
// deploy-events 契约状态的映射：skipped/info → success 且带消息前缀，
// 主机级空 release_id → host，四行全部通过 Schema 复验。
func TestEventLogMapsInternalStatusesToContract(t *testing.T) {
	dir := t.TempDir()
	el, err := NewEventLog(filepath.Join(dir, "deploy-events.jsonl"), filepath.Join(dir, "timings.json"))
	if err != nil {
		t.Fatal(err)
	}
	now := newFakeClock().Now()
	cases := []struct {
		releaseID string
		status    string
	}{
		{"", EventStatusSkipped},
		{"", EventStatusInfo},
		{"prod-r18-1", EventStatusSkipped},
		{"prod-r18-1", EventStatusInfo},
	}
	for _, c := range cases {
		if err := el.Emit(now, c.releaseID, StepReleasePoll, c.status, time.Second, "", "poll"); err != nil {
			t.Fatalf("emit %s/%q: %v", c.status, c.releaseID, err)
		}
	}
	raw, err := os.ReadFile(filepath.Join(dir, "deploy-events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != len(cases) {
		t.Fatalf("expected %d events, got %d", len(cases), len(lines))
	}
	for i, line := range lines {
		if err := schema.Validate(schema.NameDeployEvent, []byte(line)); err != nil {
			t.Fatalf("line %d violates deploy-event schema: %v: %s", i, err, line)
		}
		if !strings.Contains(line, `"status":"success"`) {
			t.Fatalf("skipped/info must map to success: %s", line)
		}
	}
	if !strings.Contains(lines[0], `"release_id":"host"`) || !strings.Contains(lines[0], `"message":"[skipped] poll"`) {
		t.Fatalf("host-level skipped mapping wrong: %s", lines[0])
	}
	if !strings.Contains(lines[1], `"message":"[info] poll"`) {
		t.Fatalf("info mapping wrong: %s", lines[1])
	}

	rawT, err := os.ReadFile(filepath.Join(dir, "timings.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawT), `"releases"`) || !strings.Contains(string(rawT), `"host"`) ||
		!strings.Contains(string(rawT), `"prod-r18-1"`) {
		t.Fatalf("timings must aggregate per release: %s", rawT)
	}
}

func TestOutboxAlerterPersistsRunbookIndexedAlert(t *testing.T) {
	path := filepath.Join(t.TempDir(), "alerts.jsonl")
	a := NewOutboxAlerter(path)
	if err := a.Send(context.Background(), Alert{Level: "P0_CRITICAL", ErrCode: releaseauth.ErrCodeManualRequired,
		Message: "previous slot unhealthy"}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"runbook":"runbooks/ManualRequired.md"`) {
		t.Fatalf("alarm must carry runbook index (OPS02): %s", raw)
	}
}

func TestScriptBackupGateVerifiesPinnedSHA(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "backup-db.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("#!/bin/sh\nexit 0\n"))
	pinned := hex.EncodeToString(sum[:])

	// SHA 不匹配 → 拒绝执行（ 防 root 执行被篡改脚本）。
	tampered := NewScriptBackupGate(script, strings.Repeat("0", 64))
	if err := tampered.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Fatalf("tampered backup script must be refused, got %v", err)
	}

	// SHA 匹配 → 允许执行。
	good := NewScriptBackupGate(script, pinned)
	if err := good.Run(context.Background()); err != nil {
		t.Fatalf("pinned backup script must execute: %v", err)
	}

	// 脚本自身失败 → 返回错误。
	fail := filepath.Join(dir, "fail.sh")
	if err := os.WriteFile(fail, []byte("#!/bin/sh\nexit 3\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	sumF := sha256.Sum256([]byte("#!/bin/sh\nexit 3\n"))
	gate := NewScriptBackupGate(fail, hex.EncodeToString(sumF[:]))
	if err := gate.Run(context.Background()); err == nil {
		t.Fatal("failing backup script must surface error")
	}
}

func TestSlotHelpers(t *testing.T) {
	if SlotBlue.Port() != 18080 || SlotGreen.Port() != 18081 {
		t.Fatal("slot port contract violated")
	}
	if OtherSlot(SlotBlue) != SlotGreen || OtherSlot(SlotGreen) != SlotBlue {
		t.Fatal("OtherSlot must be complementary")
	}
	if s, ok := SlotFromPort(18081); !ok || s != SlotGreen {
		t.Fatal("port→slot mapping broken")
	}
	if _, ok := SlotFromPort(18082); ok {
		t.Fatal("unknown port must not map")
	}
	if SlotBlue.ComposeProject() != "student-app-blue" {
		t.Fatal("compose project naming contract violated")
	}
}

// 并发 Apply 在锁层被串行（flock 排他）——直接验证锁释放前的全部尝试均失败。
func TestConcurrentExecuteSerializedByFlock(t *testing.T) {
	h := newHarness(t)
	h.seedActiveState(t)
	lock, err := AcquireHostLock(context.Background(), h.paths.LockFile, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	h.m.LockWait = 100 * time.Millisecond

	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := h.m.Execute(context.Background(), CmdReconcile)
			if err != nil {
				t.Error(err)
				return
			}
			if res.Code != releaseauth.ErrCodeHostLockBusy {
				t.Errorf("expected lock-busy while held, got %+v", res)
			}
		}()
	}
	wg.Wait()
}
