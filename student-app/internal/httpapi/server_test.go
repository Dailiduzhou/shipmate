package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shipmate-demo/student-app/internal/version"
)

// stubPinger 可注错并统计调用次（验证 /readyz 的 1s 结果缓存）。
type stubPinger struct {
	mu     sync.Mutex
	fail   bool
	called int
}

func (p *stubPinger) Ping(context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.called++
	if p.fail {
		return errors.New("db down")
	}
	return nil
}

func (p *stubPinger) stats() (bool, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.fail, p.called
}

// stubStore 记录调用供业务路由断言。
type stubStore struct {
	mu        sync.Mutex
	created   []Task
	deleted   []int64
	updated   []int64
	lists     int
	probes    []string
	probeFail error
}

func (s *stubStore) CreateTask(_ context.Context, title string, priority int) (Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := Task{ID: int64(len(s.created)) + 1, Title: title, Priority: priority,
		CreatedAt: time.Unix(0, 0).UTC(), UpdatedAt: time.Unix(0, 0).UTC()}
	s.created = append(s.created, t)
	return t, nil
}

func (s *stubStore) ListTasks(_ context.Context, _ int, _ *int) ([]Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lists++
	out := []Task{}
	out = append(out, s.created...)
	return out, nil
}

func (s *stubStore) GetTask(_ context.Context, id int64) (Task, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.created {
		if t.ID == id {
			return t, true, nil
		}
	}
	return Task{}, false, nil
}

func (s *stubStore) UpdateTask(_ context.Context, id int64, _ *bool, _ *int) (Task, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.updated = append(s.updated, id)
	for _, t := range s.created {
		if t.ID == id {
			return t, true, nil
		}
	}
	return Task{}, false, nil
}

func (s *stubStore) DeleteTask(_ context.Context, id int64) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.created {
		if t.ID == id {
			s.deleted = append(s.deleted, id)
			return true, nil
		}
	}
	return false, nil
}

func (s *stubStore) SmokeProbe(_ context.Context, probeID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.probeFail != nil {
		return s.probeFail
	}
	s.probes = append(s.probes, probeID)
	return nil
}

func newTestServer(p Pinger) (*Server, *stubStore) {
	store := &stubStore{}
	return New(p, store, testLogger()), store
}

func testLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func doReq(t *testing.T, h http.Handler, method, target string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var rd io.Reader
	if body != nil {
		buf, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rd = bytes.NewReader(buf)
	}
	req := httptest.NewRequest(method, target, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func decodeBody(t *testing.T, rec *httptest.ResponseRecorder, v any) {
	t.Helper()
	if err := json.NewDecoder(rec.Body).Decode(v); err != nil {
		t.Fatalf("decode response body %q: %v", rec.Body.String(), err)
	}
}

func TestLivezAlwaysOKEvenWhenDBDown(t *testing.T) {
	p := &stubPinger{fail: true}
	s, _ := newTestServer(p)
	rec := doReq(t, s, http.MethodGet, "/livez", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("livez = %d, want 200 (even if db down)", rec.Code)
	}
	var body map[string]string
	decodeBody(t, rec, &body)
	if body["status"] != "ok" {
		t.Fatalf("livez body = %v", body)
	}
}

func TestReadyzHealthyAndCached(t *testing.T) {
	p := &stubPinger{}
	s, _ := newTestServer(p)
	for i := 0; i < 5; i++ {
		rec := doReq(t, s, http.MethodGet, "/readyz", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("readyz #%d = %d, want 200", i, rec.Code)
		}
	}
	if _, called := p.stats(); called != 1 {
		t.Fatalf("readerz ping called %d times within 1s ttl, want 1 (cached)", called)
	}
}

func TestReadyzDrainingBeatsEverything(t *testing.T) {
	p := &stubPinger{}
	s, _ := newTestServer(p)
	// 先造一次健康成功，使缓存命中后再置 draining——draining 必须压过缓存。
	if rec := doReq(t, s, http.MethodGet, "/readyz", nil); rec.Code != 200 {
		t.Fatalf("prewarm readyz = %d", rec.Code)
	}
	s.SetDraining()
	rec := doReq(t, s, http.MethodGet, "/readyz", nil)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("readyz during draining = %d, want 503", rec.Code)
	}
}

func TestReadyzDBDown503(t *testing.T) {
	p := &stubPinger{fail: true}
	var logs bytes.Buffer
	s := New(p, &stubStore{}, slog.New(slog.NewJSONHandler(&logs, nil)))
	for i := 0; i < 2; i++ {
		rec := doReq(t, s, http.MethodGet, "/readyz", nil)
		if rec.Code != http.StatusServiceUnavailable || rec.Body.String() != "{\"status\":\"unavailable\"}\n" {
			t.Fatalf("readyz #%d = %d %q", i, rec.Code, rec.Body.String())
		}
	}
	if _, calls := p.stats(); calls != 1 {
		t.Fatalf("ping calls = %d, want 1", calls)
	}
	if strings.Contains(logs.String(), "db down") || !strings.Contains(logs.String(), "db_ping_failed") {
		t.Fatal("readiness log must include the event without the database error")
	}
}

func TestVersionReturnsBuildIdentity(t *testing.T) {
	s, _ := newTestServer(&stubPinger{})
	rec := doReq(t, s, http.MethodGet, "/version", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("version = %d", rec.Code)
	}
	var got version.Info
	decodeBody(t, rec, &got)
	if got.AppID == "" || got.SourceSHA == "" || got.BuildID == "" {
		t.Fatalf("version missing fields: %+v", got)
	}
}

func TestRootPathIsNotReadyz(t *testing.T) {
	s, _ := newTestServer(&stubPinger{})
	rec := doReq(t, s, http.MethodGet, "/", nil)
	// 契约：严禁用 / 返回 200 代替就绪检查；/ 不注册路由 -> 404。
	if rec.Code == http.StatusOK {
		t.Fatalf("GET / must not act as readiness endpoint, got 200")
	}
}

func TestCreateTaskValidation(t *testing.T) {
	cases := []struct {
		name string
		body string
		code int
	}{
		{"empty title", `{"title":""}`, 400},
		{"title too long", `{"title":"` + strings.Repeat("a", 201) + `"}`, 400},
		{"priority too big", `{"title":"ok","priority":4}`, 400},
		{"priority negative", `{"title":"ok","priority":-1}`, 400},
		{"unknown field", `{"title":"ok","owner":"x"}`, 400},
		{"not json", `not-json`, 400},
		{"trailing junk", `{"title":"a"} {"x":1}`, 400},
	}
	for _, c := range cases {
		s, _ := newTestServer(&stubPinger{})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/tasks", strings.NewReader(c.body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != c.code {
			t.Errorf("%s: got %d, want %d", c.name, rec.Code, c.code)
		}
	}
}

func TestCreateAndFetchTaskFlow(t *testing.T) {
	s, store := newTestServer(&stubPinger{})
	rec := doReq(t, s, http.MethodPost, "/api/v1/tasks", map[string]any{"title": "write essay", "priority": 2})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d, want 201", rec.Code)
	}
	var task Task
	decodeBody(t, rec, &task)
	if task.ID == 0 || task.Title != "write essay" || task.Priority != 2 {
		t.Fatalf("created task = %+v", task)
	}

	rec = doReq(t, s, http.MethodGet, "/api/v1/tasks/1", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get = %d", rec.Code)
	}
	rec = doReq(t, s, http.MethodGet, "/api/v1/tasks/999", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("get missing = %d, want 404", rec.Code)
	}
	rec = doReq(t, s, http.MethodGet, "/api/v1/tasks", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list = %d", rec.Code)
	}
	if store.lists == 0 {
		t.Fatal("list must hit store")
	}
}

func TestUpdateTaskCOALESCESemantics(t *testing.T) {
	s, _ := newTestServer(&stubPinger{})
	// 先建任务再 PATCH。
	if rec := doReq(t, s, http.MethodPost, "/api/v1/tasks", map[string]any{"title": "setup"}); rec.Code != http.StatusCreated {
		t.Fatalf("setup create = %d, want 201", rec.Code)
	}
	// 空 PATCH（无字段） -> 400
	rec := doReq(t, s, http.MethodPatch, "/api/v1/tasks/1", map[string]any{})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("empty patch = %d, want 400", rec.Code)
	}
	rec = doReq(t, s, http.MethodPatch, "/api/v1/tasks/1", map[string]any{"done": true})
	if rec.Code != http.StatusOK {
		t.Fatalf("patch done = %d, body=%s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, s, http.MethodPatch, "/api/v1/tasks/999", map[string]any{"done": true})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("patch missing = %d, want 404", rec.Code)
	}
}

func TestDeleteTaskFlow(t *testing.T) {
	s, _ := newTestServer(&stubPinger{})
	doReq(t, s, http.MethodPost, "/api/v1/tasks", map[string]any{"title": "sweep"})
	rec := doReq(t, s, http.MethodDelete, "/api/v1/tasks/1", nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete = %d, want 204", rec.Code)
	}
	rec = doReq(t, s, http.MethodDelete, "/api/v1/tasks/999", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("delete missing = %d, want 404", rec.Code)
	}
}

func TestInvalidIDAndQueryParams(t *testing.T) {
	s, _ := newTestServer(&stubPinger{})
	if rec := doReq(t, s, http.MethodGet, "/api/v1/tasks/abc", nil); rec.Code != 400 {
		t.Fatalf("bad id = %d, want 400", rec.Code)
	}
	if rec := doReq(t, s, http.MethodGet, "/api/v1/tasks?limit=0", nil); rec.Code != 400 {
		t.Fatalf("limit 0 = %d, want 400", rec.Code)
	}
	if rec := doReq(t, s, http.MethodGet, "/api/v1/tasks?limit=101", nil); rec.Code != 400 {
		t.Fatalf("limit 101 = %d, want 400", rec.Code)
	}
	if rec := doReq(t, s, http.MethodGet, "/api/v1/tasks?priority=9", nil); rec.Code != 400 {
		t.Fatalf("priority 9 = %d, want 400", rec.Code)
	}
	if rec := doReq(t, s, http.MethodGet, "/api/v1/tasks?limit=50", nil); rec.Code != 200 {
		t.Fatalf("limit 50 = %d, want 200", rec.Code)
	}
}

func TestInternalSmokeProbe(t *testing.T) {
	s, store := newTestServer(&stubPinger{})
	rec := doReq(t, s, http.MethodPost, "/internal/smoke", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("smoke = %d, want 200", rec.Code)
	}
	var body map[string]any
	decodeBody(t, rec, &body)
	probe, _ := body["probe_id"].(string)
	if !strings.Contains(probe, "-") || len(store.probes) != 1 {
		t.Fatalf("probe_id = %q, probes = %v", probe, store.probes)
	}
	// 每次调用得到不同 probe_id（唯一键保证 DELETE 后可重放）。
	rec2 := doReq(t, s, http.MethodPost, "/internal/smoke", nil)
	var body2 map[string]any
	decodeBody(t, rec2, &body2)
	if probe2, _ := body2["probe_id"].(string); probe2 == probe {
		t.Fatal("probe_id must be unique per request")
	}
	// 失败路径 -> 500 + 明确错误体
	store.probeFail = errors.New("boom")
	rec3 := doReq(t, s, http.MethodPost, "/internal/smoke", nil)
	if rec3.Code != http.StatusInternalServerError {
		t.Fatalf("smoke failure = %d, want 500", rec3.Code)
	}
}

func TestMethodNotAllowedMuxBehavior(t *testing.T) {
	s, _ := newTestServer(&stubPinger{})
	if rec := doReq(t, s, http.MethodPut, "/livez", nil); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("PUT /livez = %d, want 405", rec.Code)
	}
	if rec := doReq(t, s, http.MethodGet, "/internal/smoke", nil); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /internal/smoke = %d, want 405", rec.Code)
	}
}
