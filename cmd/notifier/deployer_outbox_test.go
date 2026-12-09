package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func deployerOutboxTestLine(releaseID, at string) string {
	return `{"level":"P0_CRITICAL","err_code":"ManualRequired","release_id":"` + releaseID +
		`","message":"operator required","runbook":"runbooks/ManualRequired.md","at":"` + at + `"}` + "\n"
}

func writeDeployerCursor(t *testing.T, path string, offset int64) {
	t.Helper()
	if err := os.WriteFile(path+".offset", []byte(strconv.FormatInt(offset, 10)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readDeployerCursor(t *testing.T, path string) int64 {
	t.Helper()
	raw, err := os.ReadFile(path + ".offset")
	if err != nil {
		t.Fatal(err)
	}
	offset, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return offset
}

func TestDeployerOutboxMidlineCursorRecovers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "alerts.jsonl")
	first := deployerOutboxTestLine("prod-17-1", "2026-11-26T12:00:00Z")
	second := deployerOutboxTestLine("prod-18-1", "2026-11-26T12:01:00Z")
	if err := os.WriteFile(path, []byte(first+second), 0o600); err != nil {
		t.Fatal(err)
	}
	staleOffset := int64(len(first) / 2)
	writeDeployerCursor(t, path, staleOffset)
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	count, err := drainDeployerOutbox(context.Background(), path, func(_ context.Context, a *Alert) (string, error) {
		if a.ReleaseID != "prod-18-1" {
			t.Fatalf("consumed wrong record: %+v", a)
		}
		return "sent", nil
	})
	if err != nil || count != 1 {
		t.Fatalf("drain count=%d err=%v; expected recovery to the next complete record", count, err)
	}
	if got := readDeployerCursor(t, path); got != int64(len(first)+len(second)) {
		t.Fatalf("cursor=%d, want %d", got, len(first)+len(second))
	}
	if !strings.Contains(logs.String(), strconv.FormatInt(staleOffset, 10)) {
		t.Fatalf("resync warning missing original offset %d: %s", staleOffset, logs.String())
	}
	if !strings.Contains(logs.String(), "resynchronized") {
		t.Fatalf("resync warning missing: %s", logs.String())
	}
}

func TestDeployerOutboxDefersIncompleteLastLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "alerts.jsonl")
	first := deployerOutboxTestLine("prod-17-1", "2026-11-26T12:00:00Z")
	second := deployerOutboxTestLine("prod-18-1", "2026-11-26T12:01:00Z")
	cut := len(second) / 2
	if err := os.WriteFile(path, []byte(first+second[:cut]), 0o600); err != nil {
		t.Fatal(err)
	}
	count, err := drainDeployerOutbox(context.Background(), path, func(_ context.Context, a *Alert) (string, error) {
		return "sent", nil
	})
	if err != nil || count != 1 {
		t.Fatalf("first drain count=%d err=%v; expected complete lines only", count, err)
	}
	if got := readDeployerCursor(t, path); got != int64(len(first)) {
		t.Fatalf("cursor=%d, want incomplete line start %d", got, len(first))
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(second[cut:]); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	count, err = drainDeployerOutbox(context.Background(), path, func(_ context.Context, a *Alert) (string, error) {
		if a.ReleaseID != "prod-18-1" {
			t.Fatalf("consumed wrong record after append: %+v", a)
		}
		return "sent", nil
	})
	if err != nil || count != 1 {
		t.Fatalf("second drain count=%d err=%v", count, err)
	}
	if got := readDeployerCursor(t, path); got != int64(len(first)+len(second)) {
		t.Fatalf("cursor=%d, want %d", got, len(first)+len(second))
	}
}

func TestDeployerOutboxRejectsCompleteMalformedLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "alerts.jsonl")
	first := deployerOutboxTestLine("prod-17-1", "2026-11-26T12:00:00Z")
	if err := os.WriteFile(path, []byte(first+"not-json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeDeployerCursor(t, path, int64(len(first)))
	count, err := drainDeployerOutbox(context.Background(), path, func(context.Context, *Alert) (string, error) {
		t.Fatal("malformed complete line must not dispatch")
		return "", nil
	})
	if count != 0 || err == nil || !strings.Contains(err.Error(), "decode deployer outbox at "+strconv.Itoa(len(first))) {
		t.Fatalf("drain count=%d err=%v; want strict decode failure at original offset", count, err)
	}
	if got := readDeployerCursor(t, path); got != int64(len(first)) {
		t.Fatalf("cursor=%d, want unchanged %d", got, len(first))
	}
}

func TestDeployerOutboxAlignedCursorUnchanged(t *testing.T) {
	path := filepath.Join(t.TempDir(), "alerts.jsonl")
	first := deployerOutboxTestLine("prod-17-1", "2026-11-26T12:00:00Z")
	second := deployerOutboxTestLine("prod-18-1", "2026-11-26T12:01:00Z")
	if err := os.WriteFile(path, []byte(first+second), 0o600); err != nil {
		t.Fatal(err)
	}
	writeDeployerCursor(t, path, int64(len(first)))
	count, err := drainDeployerOutbox(context.Background(), path, func(_ context.Context, a *Alert) (string, error) {
		if a.ReleaseID != "prod-18-1" {
			t.Fatalf("consumed wrong record: %+v", a)
		}
		return "sent", nil
	})
	if err != nil || count != 1 {
		t.Fatalf("drain count=%d err=%v", count, err)
	}
	if got := readDeployerCursor(t, path); got != int64(len(first)+len(second)) {
		t.Fatalf("cursor=%d, want %d", got, len(first)+len(second))
	}
}

func TestDeployerOutboxResyncMalformedReportsAlignedOffset(t *testing.T) {
	path := filepath.Join(t.TempDir(), "alerts.jsonl")
	first := deployerOutboxTestLine("prod-17-1", "2026-11-26T12:00:00Z")
	if err := os.WriteFile(path, []byte(first+"not-json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	staleOffset := int64(len(first) / 2)
	writeDeployerCursor(t, path, staleOffset)
	count, err := drainDeployerOutbox(context.Background(), path, func(context.Context, *Alert) (string, error) {
		t.Fatal("malformed complete line must not dispatch")
		return "", nil
	})
	if count != 0 || err == nil {
		t.Fatalf("drain count=%d err=%v; want strict decode failure", count, err)
	}
	aligned := "decode deployer outbox at " + strconv.Itoa(len(first))
	stale := "decode deployer outbox at " + strconv.FormatInt(staleOffset, 10)
	if !strings.Contains(err.Error(), aligned) || strings.Contains(err.Error(), stale) {
		t.Fatalf("error offset mismatch: %v; want %s, not %s", err, aligned, stale)
	}
}

func TestDeployerOutboxEOFResyncRetriesAfterAppend(t *testing.T) {
	path := filepath.Join(t.TempDir(), "alerts.jsonl")
	first := deployerOutboxTestLine("prod-17-1", "2026-11-26T12:00:00Z")
	second := deployerOutboxTestLine("prod-18-1", "2026-11-26T12:01:00Z")
	cut := len(second) / 2
	if err := os.WriteFile(path, []byte(first+second[:cut]), 0o600); err != nil {
		t.Fatal(err)
	}
	staleOffset := int64(len(first) / 2)
	writeDeployerCursor(t, path, staleOffset)
	count, err := drainDeployerOutbox(context.Background(), path, func(context.Context, *Alert) (string, error) {
		t.Fatal("incomplete tail must not dispatch")
		return "", nil
	})
	if err != nil || count != 0 {
		t.Fatalf("drain count=%d err=%v; expected wait for tail completion", count, err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(second[cut:]); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	count, err = drainDeployerOutbox(context.Background(), path, func(_ context.Context, a *Alert) (string, error) {
		if a.ReleaseID != "prod-18-1" {
			t.Fatalf("consumed wrong record after append: %+v", a)
		}
		return "sent", nil
	})
	if err != nil || count != 1 {
		t.Fatalf("drain count=%d err=%v; expected appended record", count, err)
	}
}

func TestDeployerOutboxAlignedCursorDoesNotWarn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "alerts.jsonl")
	first := deployerOutboxTestLine("prod-17-1", "2026-11-26T12:00:00Z")
	second := deployerOutboxTestLine("prod-18-1", "2026-11-26T12:01:00Z")
	if err := os.WriteFile(path, []byte(first+second), 0o600); err != nil {
		t.Fatal(err)
	}
	writeDeployerCursor(t, path, int64(len(first)))
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	count, err := drainDeployerOutbox(context.Background(), path, func(_ context.Context, a *Alert) (string, error) {
		return "sent", nil
	})
	if err != nil || count != 1 {
		t.Fatalf("drain count=%d err=%v", count, err)
	}
	if logs.Len() != 0 {
		t.Fatalf("aligned cursor produced resync warning: %s", logs.String())
	}
}

func TestDeployerOutboxPersistentMidlineFailsAfterThreeRounds(t *testing.T) {
	outboxResyncState.Lock()
	outboxResyncState.path = ""
	outboxResyncState.offset = 0
	outboxResyncState.rounds = 0
	outboxResyncState.Unlock()
	path := filepath.Join(t.TempDir(), "alerts.jsonl")
	second := deployerOutboxTestLine("prod-18-1", "2026-11-26T12:01:00Z")
	if err := os.WriteFile(path, []byte(second[:len(second)/2]), 0o600); err != nil {
		t.Fatal(err)
	}
	staleOffset := int64(len(second) / 4)
	writeDeployerCursor(t, path, staleOffset)
	for round := 1; round <= 3; round++ {
		count, err := drainDeployerOutbox(context.Background(), path, func(context.Context, *Alert) (string, error) {
			t.Fatal("persistent midline must not dispatch")
			return "", nil
		})
		if count != 0 {
			t.Fatalf("round %d count=%d", round, count)
		}
		if round < 3 && err != nil {
			t.Fatalf("round %d returned early error: %v", round, err)
		}
		if round == 3 && (err == nil || !strings.Contains(err.Error(), strconv.FormatInt(staleOffset, 10))) {
			t.Fatalf("round 3 should fail with original offset %d: %v", staleOffset, err)
		}
	}
}

func TestDeployerOutboxRetriesUnacceptedLineAndCheckpointsSpool(t *testing.T) {
	path := filepath.Join(t.TempDir(), "alerts.jsonl")
	first := `{"level":"P1_MAJOR","err_code":"ERR_CANDIDATE_ROLLED_BACK","release_id":"prod-17-1","message":"password=fake-secret","runbook":"runbooks/ERR_CANDIDATE_ROLLED_BACK.md","at":"2026-11-26T12:00:00Z"}` + "\n"
	second := `{"level":"P0_CRITICAL","err_code":"ManualRequired","release_id":"prod-17-1","message":"operator required","runbook":"runbooks/ManualRequired.md","at":"2026-11-26T12:01:00Z"}` + "\n"
	if err := os.WriteFile(path, []byte(first+second), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	count, err := drainDeployerOutbox(ctx, path, func(_ context.Context, a *Alert) (string, error) {
		if a.ErrCode == "ManualRequired" {
			return "", errors.New("retry spool unavailable")
		}
		if a.Severity != "P1_HIGH" || strings.Contains(a.Summary, "fake-secret") || a.RunbookPath != "student-ops/runbooks/ERR_CANDIDATE_ROLLED_BACK.md" {
			t.Fatalf("unexpected normalized alert: %+v", a)
		}
		return "spooled", nil
	})
	if count != 1 || err == nil {
		t.Fatalf("drained=%d err=%v; expected stop at second alert", count, err)
	}
	count, err = drainDeployerOutbox(ctx, path, func(_ context.Context, a *Alert) (string, error) {
		if a.ErrCode != "ManualRequired" || a.Severity != "P0_CRITICAL" {
			t.Fatalf("unexpected replay: %+v", a)
		}
		return "sent", nil
	})
	if count != 1 || err != nil {
		t.Fatalf("recovered=%d err=%v", count, err)
	}
	count, err = drainDeployerOutbox(ctx, path, func(context.Context, *Alert) (string, error) {
		t.Fatal("duplicate after cursor persisted")
		return "", nil
	})
	if count != 0 || err != nil {
		t.Fatalf("empty drain=%d err=%v", count, err)
	}
}
