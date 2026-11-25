package main

// sessions_test.go — 会话登记表语义：登记/幂等/前向推进/防回拨/终局关闭，
// 以及 /v1/sessions、/v1/sessions/close 控制面入口严格解码。

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSessionUpsertRegisteredAndIdempotent(t *testing.T) {
	store, err := NewSessionStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	in := SessionRegUpsert{
		SessionID:     "sess-100",
		RepoID:        751939740,
		RepoFullName:  "dailiduzhou/student-app",
		PRNumber:      7,
		HeadSHA:       "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		CIWorkflowIDs: []int64{2628005, 2628006},
	}
	sess, status, err := store.Upsert(in)
	if err != nil || status != "registered" {
		t.Fatalf("status=%s err=%v", status, err)
	}
	if sess.Status != SessionStatusActive || sess.CreatedAt == "" {
		t.Fatalf("sess = %+v", sess)
	}
	// 同 head_sha 重放：幂等刷新，不新增会话。
	sess2, status2, err := store.Upsert(in)
	if err != nil || status2 != "updated" || sess2.HeadSHA != in.HeadSHA {
		t.Fatalf("status=%s err=%v", status2, err)
	}
	snap, _ := store.Snapshot()
	if len(snap) != 1 {
		t.Fatalf("sessions = %d", len(snap))
	}
}

func TestSessionHeadForwardOnlyNoRewind(t *testing.T) {
	store, _ := NewSessionStore(t.TempDir())
	base := SessionRegUpsert{
		SessionID:     "sess-200",
		RepoID:        1,
		PRNumber:      7,
		HeadSHA:       "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		CIWorkflowIDs: []int64{5},
	}
	if _, _, err := store.Upsert(base); err != nil {
		t.Fatal(err)
	}
	// 前向推进 head → 旧 head 保留进历史。
	adv := base
	adv.HeadSHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	if _, status, err := store.Upsert(adv); err != nil || status != "advanced" {
		t.Fatalf("advance: status=%s err=%v", status, err)
	}
	// 回拨至历史 head → 必须拒绝（防旧事件干扰）。
	rewind := base
	if _, _, err := store.Upsert(rewind); err == nil || !strings.Contains(err.Error(), ErrSessionHeadRewind) {
		t.Fatalf("rewind must be rejected, got err=%v", err)
	}
	snap, _ := store.Snapshot()
	if len(snap["sess-200"].HeadHistory) != 1 {
		t.Fatalf("head history = %v", snap["sess-200"].HeadHistory)
	}
}

func TestSessionClosedIsTerminal(t *testing.T) {
	store, _ := NewSessionStore(t.TempDir())
	base := SessionRegUpsert{
		SessionID:     "sess-300",
		RepoID:        1,
		PRNumber:      3,
		HeadSHA:       "cccccccccccccccccccccccccccccccccccccccc",
		CIWorkflowIDs: []int64{5},
	}
	if _, _, err := store.Upsert(base); err != nil {
		t.Fatal(err)
	}
	if err := store.Close("sess-300"); err != nil {
		t.Fatal(err)
	}
	// 幂等关闭。
	if err := store.Close("sess-300"); err != nil {
		t.Fatal(err)
	}
	// 终局后拒绝复活（防已取消/超预算会话被旧通知复活）。
	if _, _, err := store.Upsert(base); err == nil || !strings.Contains(err.Error(), ErrSessionClosed) {
		t.Fatalf("reopen must be rejected, err=%v", err)
	}
	if err := store.Close("no-such"); err == nil {
		t.Fatal("closing unknown session must error")
	}
}

func TestSessionUpsertValidation(t *testing.T) {
	store, _ := NewSessionStore(t.TempDir())
	cases := []SessionRegUpsert{
		{SessionID: "bad id!", RepoID: 1, PRNumber: 1, HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", CIWorkflowIDs: []int64{1}},
		{SessionID: "ok", RepoID: 0, PRNumber: 1, HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", CIWorkflowIDs: []int64{1}},
		{SessionID: "ok", RepoID: 1, PRNumber: 0, HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", CIWorkflowIDs: []int64{1}},
		{SessionID: "ok", RepoID: 1, PRNumber: 1, HeadSHA: "short", CIWorkflowIDs: []int64{1}},
		{SessionID: "ok", RepoID: 1, PRNumber: 1, HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", CIWorkflowIDs: nil},
		{SessionID: "ok", RepoID: 1, PRNumber: 1, HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", CIWorkflowIDs: []int64{0}},
	}
	for i, c := range cases {
		if _, _, err := store.Upsert(c); err == nil {
			t.Fatalf("case %d must be rejected: %+v", i, c)
		}
	}
}

func TestSessionStoreCrossProcessVisibility(t *testing.T) {
	dir := t.TempDir()
	store1, _ := NewSessionStore(dir)
	base := SessionRegUpsert{
		SessionID:     "sess-400",
		RepoID:        9,
		PRNumber:      11,
		HeadSHA:       "dddddddddddddddddddddddddddddddddddddddd",
		CIWorkflowIDs: []int64{7},
	}
	if _, _, err := store1.Upsert(base); err != nil {
		t.Fatal(err)
	}
	// 第二个实例（模拟 CLI 与守护并存）经 flock + 原子文件看到一致状态。
	store2, _ := NewSessionStore(dir)
	snap, err := store2.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if snap["sess-400"].HeadSHA != base.HeadSHA {
		t.Fatalf("cross-instance view = %+v", snap["sess-400"])
	}
	if err := store2.Close("sess-400"); err != nil {
		t.Fatal(err)
	}
	snap1, _ := store1.Snapshot()
	if snap1["sess-400"].Status != SessionStatusClosed {
		t.Fatal("close must be visible across instances")
	}
}

func TestSessionStoreRejectsCorruptedJSON(t *testing.T) {
	dir := t.TempDir()
	store, _ := NewSessionStore(dir)
	if err := writeSessionsFile(dir, "not-json"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Snapshot(); err == nil {
		t.Fatal("corrupted sessions.json must error, no silent default")
	}
}

func TestControlPlaneSessionEndpoints(t *testing.T) {
	cfg := testConfig(t)
	store, err := NewSessionStore(cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	b := &serveBackend{cfg: cfg, log: discardLogger(), sessions: store}

	post := func(path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		rec := httptest.NewRecorder()
		switch path {
		case "/v1/sessions":
			b.handleSessionUpsert(rec, req)
		case "/v1/sessions/close":
			b.handleSessionClose(rec, req)
		}
		return rec
	}

	rec := post("/v1/sessions", `{
		"session_id": "sess-ctl-1",
		"repo_id": 751939740,
		"repo_full_name": "dailiduzhou/student-app",
		"pr_number": 7,
		"head_sha": "1111111111111111111111111111111111111111",
		"ci_workflow_ids": [2628005]
	}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("got %d body=%s", rec.Code, rec.Body.String())
	}
	var reply map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &reply)
	if reply["status"] != "registered" {
		t.Fatalf("reply = %v", reply)
	}

	// 未知字段拒绝。
	rec = post("/v1/sessions", `{"session_id":"x","repo_id":1,"pr_number":1,"head_sha":"1111111111111111111111111111111111111111","ci_workflow_ids":[1],"evil":true}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown field: %d", rec.Code)
	}
	// 重复键拒绝。
	rec = post("/v1/sessions", `{"session_id":"x","session_id":"x","repo_id":1,"pr_number":1,"head_sha":"1111111111111111111111111111111111111111","ci_workflow_ids":[1]}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("dup key: %d", rec.Code)
	}

	// 关闭。
	rec = post("/v1/sessions/close", `{"session_id":"sess-ctl-1"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("close: %d body=%s", rec.Code, rec.Body.String())
	}
	rec = post("/v1/sessions/close", `{"session_id":"nope"}`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("close unknown: %d", rec.Code)
	}

	// 列表（GET）不暴露 head_history。
	req := httptest.NewRequest(http.MethodGet, "/v1/sessions", nil)
	rec = httptest.NewRecorder()
	b.handleSessionList(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("list: %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "head_history") {
		t.Fatalf("list leaked head history: %s", rec.Body.String())
	}
}

func writeSessionsFile(dir, content string) error {
	return os.WriteFile(filepath.Join(dir, "sessions.json"), []byte(content), 0o600)
}
