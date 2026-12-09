package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Dailiduzhou/shipmate/internal/sandbox"
)

// 只读状态端点必须校验 bearer token，且返回的是计数快照（不是内部结构）。
func TestSandboxStatsEndpointRequiresTokenAndReturnsSnapshot(t *testing.T) {
	p := &sandboxPlane{tokens: map[string]string{"tok-a": "sess-1"}, reap: &reapStats{}}
	p.reap.recordCapacityRetry(sandbox.ReapReport{DestroyedInstanceIDs: []string{"sbx-1"}}, 600, false, true)

	mux := http.NewServeMux()
	p.routes(mux)

	// 负向：无 token 必须 401，且不泄露计数。
	req := httptest.NewRequest(http.MethodGet, "/v1/sandboxes/stats", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("no-token status = %d, want 401", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "triggered") {
		t.Fatalf("unauthorized response must not include stats: %s", rec.Body.String())
	}

	// 正向：合法 token 返回快照字段。
	req = httptest.NewRequest(http.MethodGet, "/v1/sandboxes/stats", nil)
	req.Header.Set("Authorization", "Bearer tok-a")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("authorized status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{`"triggered":1`, `"succeeded":1`, `"rejected":0`} {
		if !strings.Contains(body, want) {
			t.Fatalf("stats body missing %s: %s", want, body)
		}
	}
}
