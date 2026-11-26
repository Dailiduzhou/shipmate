package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Dailiduzhou/shipmate/internal/audit"
	"github.com/Dailiduzhou/shipmate/internal/auth"
)

type diagnosticBuild struct{ status string }

func (b diagnosticBuild) Build(context.Context, string, string, string, string) (BuildOutcome, error) {
	return BuildOutcome{JobID: "build-1", Status: b.status, ExitCode: 1, LogTail: "compilation failed: password=fake-diagnostic-secret", Checks: []BuildCheck{
		{Check: "compile", Expected: "exit 0", Actual: "exit 1: password=fake-diagnostic-secret"},
	}}, nil
}

func TestUnsuccessfulBuildReturnsRedactedDiagnostics(t *testing.T) {
	l, err := audit.Open(audit.Options{ChainPath: filepath.Join(t.TempDir(), "audit.jsonl")})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	r := auth.NewRegistry(auth.Defaults{})
	snapshot := strings.Repeat("a", 64)
	const sid = "test-diagnostics"
	_, _, err = r.Register(auth.SessionSpec{SessionID: sid, ClientIdentity: "fixture", BaseSHA: strings.Repeat("b", 40)})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.RegisterSnapshot(sid, snapshot); err != nil {
		t.Fatalf("register snapshot: %v", err)
	}
	s, _ := r.Lookup(sid)
	h := NewHandler(r, l, nil)
	for _, state := range []struct{ status, code string }{{"failed", "ERR_BUILD_FAILED"}, {"canceled", "ERR_BUILD_CANCELED"}} {
		t.Run(state.status, func(t *testing.T) {
			h.builds = diagnosticBuild{state.status}
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
			h.sandboxBuild(w, req, s, rpcRequest{id: json.RawMessage("1"), params: map[string]json.RawMessage{
				"arguments": json.RawMessage(fmt.Sprintf(`{"snapshot_id":%q,"preset":"student-app","idempotency_key":%q}`, snapshot, state.status)),
			}})
			if w.Code != http.StatusBadGateway || strings.Contains(w.Body.String(), "fake-diagnostic-secret") {
				t.Fatalf("unexpected response: %d %s", w.Code, w.Body)
			}
			var wire struct {
				Error struct {
					Data struct {
						Code  string
						Build struct {
							Status  string
							LogTail string `json:"log_tail"`
							Checks  []BuildCheck
						}
					}
				}
			}
			if err := json.Unmarshal(w.Body.Bytes(), &wire); err != nil {
				t.Fatal(err)
			}
			d := wire.Error.Data
			if d.Code != state.code || d.Build.Status != state.status || !strings.Contains(d.Build.LogTail, "compilation failed") || len(d.Build.Checks) != 1 {
				t.Fatalf("missing diagnostics: %+v", d)
			}
		})
	}
}
