package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Dailiduzhou/shipmate/cmd/broker/mcp"
)

const testJobID = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// newBuildExecFixture 启动 unix socket 桩并返回客户端。
func newBuildExecFixture(t *testing.T, handler http.HandlerFunc) (*BuildExecClient, string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "buildexec")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "buildexecd.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: handler}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	sessions := filepath.Join(dir, "sessions.json")
	if err := os.WriteFile(sessions, []byte(`{"sess-1":"token-0123456789abcdef"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	client, err := NewBuildExecClient(socket, sessions)
	if err != nil {
		t.Fatal(err)
	}
	return client, dir
}

func TestBuildExecClientSubmitAndWait(t *testing.T) {
	polls := 0
	client, _ := newBuildExecFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer token-0123456789abcdef" {
			t.Fatalf("authorization header wrong: %q", got)
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/builds":
			var body map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			if body["snapshot_id"] != "snap-1" || body["preset"] != "student-app" {
				t.Fatalf("unexpected submit body: %v", body)
			}
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"job_id":"` + testJobID + `"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/builds/"+testJobID:
			polls++
			if polls == 1 {
				_, _ = w.Write([]byte(`{"job":{"id":"` + testJobID + `","session_id":"sess-1","snapshot_id":"snap-1","preset":"student-app","status":"running","stage":"build","exit_code":0,"started_at":"2026-11-26T00:00:00Z","finished_at":"0001-01-01T00:00:00Z","err_code":"","message":""}}`))
				return
			}
			_, _ = w.Write([]byte(`{"job":{"id":"` + testJobID + `","session_id":"sess-1","snapshot_id":"snap-1","preset":"student-app","status":"succeeded","stage":"done","exit_code":0,"started_at":"2026-11-26T00:00:00Z","finished_at":"2026-11-26T00:01:00Z","err_code":"","message":"ok"},` +
				`"result":{"job_id":"` + testJobID + `","status":"succeeded","checks":[{"check":"livez","passed":true,"expected":"200","actual":"200","duration_ms":3}],"log_tail":"Y2hlY2tzIG9r","snapshot_id":"snap-1","preset":"student-app","exit_code":0,"err_code":"","message":"ok"}}`))
		default:
			http.NotFound(w, r)
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	jobID, err := client.Submit(ctx, "sess-1", "snap-1", "student-app", "idem-1")
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	view, err := client.Wait(ctx, "sess-1", jobID)
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if view.Status != "succeeded" || len(view.Checks) != 1 || view.Checks[0].Check != "livez" {
		t.Fatalf("unexpected view: %+v", view)
	}
	if view.LogTail != "checks ok" { // base64 of "checks ok"
		t.Fatalf("log tail not decoded from base64: %q", view.LogTail)
	}
	if polls < 2 {
		t.Fatalf("expected polling until terminal, polls=%d", polls)
	}
}

func TestBuildExecClientMapsFailures(t *testing.T) {
	client, _ := newBuildExecFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/builds":
			w.WriteHeader(http.StatusUnauthorized)
		case "/v1/builds/" + testJobID:
			_, _ = w.Write([]byte(`{"job":{"id":"` + testJobID + `","status":"succeeded","unexpected":true}}`))
		default:
			http.NotFound(w, r)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := client.Submit(ctx, "sess-1", "snap-1", "student-app", "idem-1"); !errors.Is(err, ErrBuildExecAuth) {
		t.Fatalf("401 must map to auth error, got %v", err)
	}
	if _, err := client.Wait(ctx, "sess-1", testJobID); !errors.Is(err, ErrBuildExecProtocol) {
		t.Fatalf("unknown field must map to protocol error, got %v", err)
	}
	if _, err := client.Submit(ctx, "sess-other", "snap-1", "student-app", "idem-1"); !errors.Is(err, ErrBuildExecAuth) {
		t.Fatalf("unknown session must map to auth error, got %v", err)
	}
	if _, err := client.Submit(ctx, "sess-1", "snap-1", "student-app", "bad key with spaces"); !errors.Is(err, ErrBuildExecRejected) {
		t.Fatalf("invalid idempotency key must be rejected locally, got %v", err)
	}
}

func TestBuildExecClientUnavailable(t *testing.T) {
	dir := t.TempDir()
	sessions := filepath.Join(dir, "sessions.json")
	if err := os.WriteFile(sessions, []byte(`{"sess-1":"token-0123456789abcdef"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	client, err := NewBuildExecClient(filepath.Join(dir, "missing.sock"), sessions)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := client.Submit(ctx, "sess-1", "snap-1", "student-app", "idem-1"); !errors.Is(err, ErrBuildExecUnavailable) {
		t.Fatalf("missing socket must map to unavailable, got %v", err)
	}
	if _, err := NewBuildExecClient("", sessions); err == nil || !strings.Contains(err.Error(), "requires") {
		t.Fatalf("empty socket must be rejected, got %v", err)
	}
}

func TestSplitWorkflowsDefaultAndValidation(t *testing.T) {
	if got := splitWorkflows(""); len(got) != 1 || got[0] != "ci.yaml" {
		t.Fatalf("default allowlist wrong: %v", got)
	}
	if got := splitWorkflows("ci.yaml, image-publish.yaml"); len(got) != 2 || got[1] != "image-publish.yaml" {
		t.Fatalf("allowlist parse wrong: %v", got)
	}
	if !ciWorkflowRe.MatchString("ci.yaml") || ciWorkflowRe.MatchString("../evil.yaml") || ciWorkflowRe.MatchString("a/b.yaml") {
		t.Fatal("workflow name guard must reject path-bearing names")
	}
}

func TestMapBuildError(t *testing.T) {
	cases := []struct {
		err    error
		status int
		code   string
	}{
		{ErrBuildExecAuth, 403, "ERR_AUTH_INVALID"},
		{ErrBuildExecRejected, 400, "ERR_SCHEMA_STRICT"},
		{ErrBuildExecUnavailable, 503, "ERR_BUILDEXECD_UNAVAILABLE"},
		{ErrBuildExecProtocol, 503, "ERR_BUILDEXECD_UNAVAILABLE"},
	}
	for _, c := range cases {
		var rej *mcp.BuildRejection
		if !errors.As(mapBuildError(c.err), &rej) || rej.Status != c.status || rej.Code != c.code {
			t.Fatalf("%v must map to %d/%s, got %#v", c.err, c.status, c.code, mapBuildError(c.err))
		}
	}
}
