package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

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
