package gitops

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
)

const ciHead = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func logZip(t *testing.T, entries map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type ciFixture struct {
	empty          bool
	queued         bool
	runPath        string
	headSHA        string
	jobConclusion  string
	stepConclusion string
	logLocation    string
	zip            []byte
}

func newCIFixture(t *testing.T, f ciFixture) (*CIReader, func()) {
	t.Helper()
	if f.runPath == "" {
		f.runPath = ".github/workflows/ci.yaml"
	}
	if f.headSHA == "" {
		f.headSHA = ciHead
	}
	if f.jobConclusion == "" {
		f.jobConclusion = "failure"
	}
	if f.stepConclusion == "" {
		f.stepConclusion = "failure"
	}
	mux := http.NewServeMux()
	var srv *httptest.Server
	mux.HandleFunc("/repos/o/student-app/actions/runs", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("head_sha") != f.headSHA {
			http.Error(w, "unknown head", http.StatusNotFound)
			return
		}
		if f.empty {
			_, _ = w.Write([]byte(`{"total_count":0,"workflow_runs":[]}`))
			return
		}
		if f.queued {
			_ = json.NewEncoder(w).Encode(map[string]any{"total_count": 1, "workflow_runs": []map[string]any{{"id": 123, "path": f.runPath, "head_sha": f.headSHA, "status": "queued"}}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"total_count": 1,
			"workflow_runs": []map[string]any{{
				"id": 123, "path": f.runPath, "head_sha": f.headSHA,
				"status": "completed", "conclusion": "failure", "created_at": "2026-11-26T00:00:00Z",
			}},
		})
	})
	mux.HandleFunc("/repos/o/student-app/actions/runs/123", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": 123, "path": f.runPath, "head_sha": f.headSHA,
			"status": "completed", "conclusion": "failure",
		})
	})
	mux.HandleFunc("/repos/o/student-app/actions/runs/123/jobs", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"total_count": 1,
			"jobs": []map[string]any{{
				"id": 9, "name": "build", "conclusion": f.jobConclusion,
				"steps": []map[string]any{{
					"number": 3, "name": "go test", "conclusion": f.stepConclusion,
				}},
			}},
		})
	})
	mux.HandleFunc("/repos/o/student-app/actions/runs/123/logs", func(w http.ResponseWriter, _ *http.Request) {
		location := f.logLocation
		if location == "" {
			location = srv.URL + "/logs/123.zip"
		}
		w.Header().Set("Location", location)
		w.WriteHeader(http.StatusFound)
	})
	mux.HandleFunc("/logs/123.zip", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(f.zip)
	})
	srv = httptest.NewTLSServer(mux)
	reader, err := NewCIReaderWithBase("o", "token-0123456789abcdef", srv.URL, srv.Client().Transport)
	if err != nil {
		t.Fatal(err)
	}
	return reader, srv.Close
}

func TestCIWaitingBeforeLogsAreAvailable(t *testing.T) {
	for _, f := range []ciFixture{{empty: true}, {queued: true}} {
		reader, closeFn := newCIFixture(t, f)
		result, err := reader.ReadRun(context.Background(), CIQuery{HeadSHA: ciHead, AllowedWorkflows: []string{"ci.yaml"}})
		closeFn()
		if err != nil || result.Status != "queued" || result.HeadSHA != ciHead || result.RawLog != "" {
			t.Fatalf("%+v %v", result, err)
		}
	}
}

func TestCIReaderReadsRunAndRedactsNothing(t *testing.T) {
	reader, closeFn := newCIFixture(t, ciFixture{zip: logZip(t, map[string]string{"build/1_test.txt": "FAIL: TestFoo\n"})})
	defer closeFn()
	res, err := reader.ReadRun(context.Background(), CIQuery{HeadSHA: ciHead, AllowedWorkflows: []string{"ci.yaml"}})
	if err != nil {
		t.Fatalf("ReadRun: %v", err)
	}
	if res.RunID != 123 || res.Workflow != "ci.yaml" || res.Conclusion != "failure" {
		t.Fatalf("unexpected result: %+v", res)
	}
	if len(res.FailedSteps) != 1 || res.FailedSteps[0].StepName != "go test" {
		t.Fatalf("failed steps wrong: %+v", res.FailedSteps)
	}
	if !strings.Contains(res.RawLog, "FAIL: TestFoo") {
		t.Fatalf("log not extracted: %q", res.RawLog)
	}
}

func TestCIReaderRejectsUnboundWorkflow(t *testing.T) {
	reader, closeFn := newCIFixture(t, ciFixture{runPath: ".github/workflows/other.yaml", zip: logZip(t, map[string]string{"a.txt": "x"})})
	defer closeFn()
	_, err := reader.ReadRun(context.Background(), CIQuery{HeadSHA: ciHead, AllowedWorkflows: []string{"ci.yaml"}})
	var ge *Error
	if !errors.As(err, &ge) || ge.Status != http.StatusBadRequest || ge.ErrCode != "ERR_REQUEST_INVALID" {
		t.Fatalf("workflow outside allowlist must be 400 request-invalid, got %v", err)
	}
}

func TestCIReaderRejectsHeadMismatch(t *testing.T) {
	reader, closeFn := newCIFixture(t, ciFixture{zip: logZip(t, map[string]string{"a.txt": "x"})})
	defer closeFn()
	other := strings.Repeat("b", 40)
	_, err := reader.ReadRun(context.Background(), CIQuery{HeadSHA: other, AllowedWorkflows: []string{"ci.yaml"}})
	var ge *Error
	if !errors.As(err, &ge) || ge.Status != http.StatusBadRequest {
		t.Fatalf("head mismatch must be rejected, got %v", err)
	}
}

func TestCIReaderRejectsNonHTTPSLogLocation(t *testing.T) {
	reader, closeFn := newCIFixture(t, ciFixture{logLocation: "http://example.com/logs.zip", zip: logZip(t, map[string]string{"a.txt": "x"})})
	defer closeFn()
	_, err := reader.ReadRun(context.Background(), CIQuery{HeadSHA: ciHead, AllowedWorkflows: []string{"ci.yaml"}})
	var ge *Error
	if !errors.As(err, &ge) || ge.Status != http.StatusBadGateway {
		t.Fatalf("http log location must be rejected, got %v", err)
	}
}

func TestCIReaderRejectsOversizedLogEntry(t *testing.T) {
	big := strings.Repeat("x", maxCIZipEntry+1)
	reader, closeFn := newCIFixture(t, ciFixture{zip: logZip(t, map[string]string{"big.txt": big})})
	defer closeFn()
	_, err := reader.ReadRun(context.Background(), CIQuery{HeadSHA: ciHead, AllowedWorkflows: []string{"ci.yaml"}})
	if err == nil {
		t.Fatal("oversized zip entry must be rejected")
	}
}

func TestCIReaderTransportWhitelist(t *testing.T) {
	reader, closeFn := newCIFixture(t, ciFixture{zip: logZip(t, map[string]string{"a.txt": "x"})})
	defer closeFn()
	req, _ := http.NewRequest(http.MethodGet, reader.client.BaseURL.String()+"repos/o/student-app/contents/secret", nil)
	if _, err := reader.client.Client().Do(req); err == nil {
		t.Fatal("non-actions path must be refused by transport")
	}
	req2, _ := http.NewRequest(http.MethodPost, reader.client.BaseURL.String()+"repos/o/student-app/actions/runs", nil)
	if _, err := reader.client.Client().Do(req2); err == nil {
		t.Fatal("non-GET method must be refused by transport")
	}
}

func netipParse(t *testing.T, s string) netip.Addr {
	t.Helper()
	addr, err := netip.ParseAddr(s)
	if err != nil {
		t.Fatalf("parse %s: %v", s, err)
	}
	return addr
}

func TestBlockedEgressAddr(t *testing.T) {
	for _, s := range []string{"127.0.0.1", "10.1.2.3", "172.16.0.1", "192.168.1.1", "169.254.169.254", "100.64.0.1", "::1", "fc00::1", "fe80::1", "::ffff:10.0.0.1"} {
		addr := netipParse(t, s)
		if !blockedEgressAddr(addr) {
			t.Fatalf("%s must be blocked", s)
		}
	}
	for _, s := range []string{"1.1.1.1", "140.82.112.6", "2606:4700:4700::1111"} {
		if blockedEgressAddr(netipParse(t, s)) {
			t.Fatalf("%s must not be blocked", s)
		}
	}
}
