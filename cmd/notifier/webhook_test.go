package main

// webhook_test.go — Webhook 验签、去重幂等、四元组匹配、静默丢弃与串行唤醒验收单测
//（对应 cmd/notifier/AGENTS.md §四：伪造签名拒绝、重复 delivery_id 幂等、过期 head_sha 丢弃）。

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestWebhookRejectsForgedOrMissingSignature(t *testing.T) {
	h := newHarness(t)
	h.registerSession()
	body := workflowRunPayload(nil)

	// 缺失签名头 → 401。
	rec := h.serve(body, "d-1", "workflow_run", "")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing signature: got %d want 401", rec.Code)
	}

	// 伪造签名（错误密钥）→ 401。
	rec = h.serve(body, "d-2", "workflow_run", "wrong-secret")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("forged signature: got %d want 401", rec.Code)
	}
	if h.engine.requestCount() != 0 {
		t.Fatalf("no wake must happen on bad signature, got %d", h.engine.requestCount())
	}
	if !h.logcap.contains("webhook signature rejected") {
		t.Fatalf("expected structured rejection log")
	}
}

func TestWebhookSignatureMalformedPrefixRejected(t *testing.T) {
	h := newHarness(t)
	h.registerSession()
	body := workflowRunPayload(nil)
	req := httptest.NewRequest(http.MethodPost, h.cfg.Webhook.Path, strings.NewReader(string(body)))
	req.Header.Set(delivHeader, "d-malformed")
	req.Header.Set(eventHeader, "workflow_run")
	req.Header.Set(sigHeader, "sha256=not-hex")
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("got %d want 401", rec.Code)
	}
}

func TestWebhookMissingDeliveryIDRejected(t *testing.T) {
	h := newHarness(t)
	body := workflowRunPayload(nil)
	rec := h.serve(body, "", "workflow_run", h.cfg.Webhook.Secret)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("got %d want 400", rec.Code)
	}
}

func TestWebhookBodyOverLimitRejected(t *testing.T) {
	h := newHarness(t)
	h.handler.maxBody = 256
	body := workflowRunPayload(map[string]any{"padding": strings.Repeat("x", 2048)})
	rec := h.serveDefault(body, "d-limit")
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("got %d want 413", rec.Code)
	}
}

func TestWebhookDuplicateDeliveryIdempotent(t *testing.T) {
	h := newHarness(t)
	h.registerSession()
	body := workflowRunPayload(nil)

	rec1 := h.serveDefault(body, "d-dup-1")
	if rec1.Code != http.StatusOK {
		t.Fatalf("first: got %d want 200, body=%s", rec1.Code, rec1.Body.String())
	}
	rec2 := h.serveDefault(body, "d-dup-1")
	if rec2.Code != http.StatusOK {
		t.Fatalf("duplicate must be 200 (idempotent), got %d", rec2.Code)
	}
	if got := decodeBody(t, rec2)["status"]; got != "duplicate" {
		t.Fatalf("duplicate status = %v", got)
	}
	if n := h.engine.requestCount(); n != 1 {
		t.Fatalf("duplicate delivery must not re-enqueue wake, wake count = %d", n)
	}
}

func TestWebhookNonWorkflowRunEventIgnored(t *testing.T) {
	h := newHarness(t)
	h.registerSession()
	body := []byte(`{"zen":"ok"}`)
	rec := h.serve(body, "d-ping-1", "ping", h.cfg.Webhook.Secret)
	if rec.Code != http.StatusOK {
		t.Fatalf("got %d want 200", rec.Code)
	}
	if got := decodeBody(t, rec)["status"]; got != "ignored" {
		t.Fatalf("status = %v", got)
	}
	// tracked in dedup store so a duplicate ping is also idempotent
	rec2 := h.serve(body, "d-ping-1", "ping", h.cfg.Webhook.Secret)
	if got := decodeBody(t, rec2)["status"]; got != "duplicate" {
		t.Fatalf("second ping status = %v", got)
	}
}

func TestWebhookDropsStaleHeadSha(t *testing.T) {
	h := newHarness(t)
	h.registerSession()
	// 会话最新 head 为 111…，事件来自旧提交 999…（迟到失败通知）。
	body := workflowRunPayload(map[string]any{
		"workflow_run": map[string]any{
			"id":            int64(8829294801),
			"workflow_id":   int64(2628005),
			"head_sha":      "9999999999999999999999999999999999999999",
			"head_branch":   "agent/sess-0001",
			"conclusion":    "failure",
			"pull_requests": []map[string]any{{"number": 7}},
		},
	})
	rec := h.serveDefault(body, "d-stale-1")
	if rec.Code != http.StatusOK {
		t.Fatalf("silent drop must be 200, got %d", rec.Code)
	}
	if got := decodeBody(t, rec)["reason"]; got != "stale_head_sha" {
		t.Fatalf("reason = %v", got)
	}
	if h.engine.requestCount() != 0 {
		t.Fatalf("stale head_sha must not wake, got %d", h.engine.requestCount())
	}
}

func TestWebhookDropsNonWhitelistedWorkflow(t *testing.T) {
	h := newHarness(t)
	h.registerSession()
	body := workflowRunPayload(map[string]any{
		"workflow_run": map[string]any{
			"id":            int64(2),
			"workflow_id":   int64(999999),
			"head_sha":      "1111111111111111111111111111111111111111",
			"head_branch":   "agent/sess-0001",
			"conclusion":    "failure",
			"pull_requests": []map[string]any{{"number": 7}},
		},
	})
	rec := h.serveDefault(body, "d-wf-1")
	if got := decodeBody(t, rec)["reason"]; got != "workflow_not_whitelisted" {
		t.Fatalf("reason = %v body=%s", got, rec.Body.String())
	}
	if h.engine.requestCount() != 0 {
		t.Fatal("non-whitelisted workflow must not wake")
	}
}

func TestWebhookDropsPRMismatch(t *testing.T) {
	h := newHarness(t)
	h.registerSession()
	body := workflowRunPayload(map[string]any{
		"workflow_run": map[string]any{
			"id":            int64(3),
			"workflow_id":   int64(2628005),
			"head_sha":      "1111111111111111111111111111111111111111",
			"head_branch":   "agent/sess-0001",
			"conclusion":    "failure",
			"pull_requests": []map[string]any{{"number": 999}},
		},
	})
	rec := h.serveDefault(body, "d-pr-1")
	if got := decodeBody(t, rec)["reason"]; got != "pr_mismatch" {
		t.Fatalf("reason = %v", got)
	}
	if h.engine.requestCount() != 0 {
		t.Fatal("pr mismatch must not wake")
	}
}

func TestWebhookDropsRepoNotTracked(t *testing.T) {
	h := newHarness(t)
	h.registerSession()
	body := workflowRunPayload(map[string]any{
		"repository": map[string]any{"id": int64(111111), "full_name": "someone/other"},
	})
	rec := h.serveDefault(body, "d-repo-1")
	if got := decodeBody(t, rec)["reason"]; got != "repo_not_tracked" {
		t.Fatalf("reason = %v", got)
	}
	if h.engine.requestCount() != 0 {
		t.Fatal("untracked repo must not wake")
	}
}

func TestWebhookDropsNonFailureConclusions(t *testing.T) {
	h := newHarness(t)
	h.registerSession()
	for _, conclus := range []string{"success", "cancelled", "startup_failure", "skipped"} {
		body := workflowRunPayload(map[string]any{
			"workflow_run": map[string]any{
				"id":            int64(4),
				"workflow_id":   int64(2628005),
				"head_sha":      "1111111111111111111111111111111111111111",
				"head_branch":   "agent/sess-0001",
				"conclusion":    conclus,
				"pull_requests": []map[string]any{{"number": 7}},
			},
		})
		rec := h.serveDefault(body, fmt.Sprintf("d-concl-%s", conclus))
		if got := decodeBody(t, rec)["reason"]; got != "not_failure_completed" {
			t.Fatalf("conclusion %s: reason = %v", conclus, got)
		}
	}
	// action=requested 同样忽略。
	body := workflowRunPayload(map[string]any{"action": "requested"})
	rec := h.serveDefault(body, "d-act-req")
	if got := decodeBody(t, rec)["reason"]; got != "not_failure_completed" {
		t.Fatalf("action=requested: reason = %v", got)
	}
	if h.engine.requestCount() != 0 {
		t.Fatal("non-failure conclusion must not wake")
	}
}

func TestWebhookDropsNonManagedBranch(t *testing.T) {
	h := newHarness(t)
	h.registerSession()
	body := workflowRunPayload(map[string]any{
		"workflow_run": map[string]any{
			"id":            int64(5),
			"workflow_id":   int64(2628005),
			"head_sha":      "1111111111111111111111111111111111111111",
			"head_branch":   "feature/user-branch",
			"conclusion":    "failure",
			"pull_requests": []map[string]any{{"number": 7}},
		},
	})
	rec := h.serveDefault(body, "d-branch-1")
	if got := decodeBody(t, rec)["reason"]; got != "non_agent_branch" {
		t.Fatalf("reason = %v", got)
	}
	if h.engine.requestCount() != 0 {
		t.Fatal("non agent/* branch must not wake")
	}
}

func TestWebhookDropsClosedOrOverBudgetSession(t *testing.T) {
	h := newHarness(t)
	h.registerSession()
	if err := h.sessions.Close("sess-0001"); err != nil {
		t.Fatal(err)
	}
	body := workflowRunPayload(nil)
	rec := h.serveDefault(body, "d-closed-1")
	if got := decodeBody(t, rec)["reason"]; got != "session_closed" {
		t.Fatalf("reason = %v", got)
	}
	if h.engine.requestCount() != 0 {
		t.Fatal("closed session must not wake")
	}
}

func TestWebhookRejectsDuplicateJSONKeysAndDupHead(t *testing.T) {
	h := newHarness(t)
	h.registerSession()
	tampered := []byte(`{"action":"completed","action":"completed","repository":{"id":1}}`)
	rec := h.serveDefault(tampered, "d-dup-key-1")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("duplicate json keys must be 400, got %d", rec.Code)
	}
}

func TestWebhookRejectsMalformedPayload(t *testing.T) {
	h := newHarness(t)
	h.registerSession()
	bad := []byte(`{"action":"completed","repository":{"id":1},"workflow_run":{"id":1,"head_sha":"xx"}}`)
	rec := h.serveDefault(bad, "d-malformed-1")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("got %d want 400", rec.Code)
	}
}

func TestWebhookMalformedHeadSHADropped(t *testing.T) {
	h := newHarness(t)
	h.registerSession()
	body := workflowRunPayload(map[string]any{
		"workflow_run": map[string]any{
			"id":          int64(6),
			"workflow_id": int64(2628005),
			"head_sha":    "_short_",
			"head_branch": "agent/sess-0001",
			"conclusion":  "failure",
		},
	})
	rec := h.serveDefault(body, "d-sha-1")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("got %d want 400", rec.Code)
	}
}

func TestWebhookMatchDispatchesWakeWithExactSemantics(t *testing.T) {
	h := newHarness(t)
	h.registerSession()
	body := workflowRunPayload(nil)
	rec := h.serveDefault(body, "d-match-1")
	if rec.Code != http.StatusOK {
		t.Fatalf("got %d want 200 body=%s", rec.Code, rec.Body.String())
	}
	if got := decodeBody(t, rec)["status"]; got != "wake_dispatched" {
		t.Fatalf("status = %v body=%s", got, rec.Body.String())
	}
	if h.engine.requestCount() != 1 {
		t.Fatalf("wake count = %d want 1", h.engine.requestCount())
	}
	snap, err := h.sessions.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if snap["sess-0001"].WakeCount != 1 {
		t.Fatalf("WakeCount = %d want 1", snap["sess-0001"].WakeCount)
	}

	reqBody := h.engine.lastBody()
	// 语义隔离硬断言：仅 ci_self_heal 分支，绝不携带任何人工审批语义。
	for _, forbidden := range []string{"approve", "approval", "authorized", "reviewed"} {
		if strings.Contains(reqBody, forbidden) {
			t.Fatalf("wake body contains forbidden approval semantics %q: %s", forbidden, reqBody)
		}
	}
	for _, want := range []string{
		`"branch":"ci_self_heal"`,
		`"session_id":"sess-0001"`,
		`"resume":"ksadk_resume"`,
		`"run_id":8829294801`,
		`"head_sha":"1111111111111111111111111111111111111111"`,
		`"pr_number":7`,
		`"repo_id":751939740`,
	} {
		if !strings.Contains(reqBody, want) {
			t.Fatalf("wake body missing %s: %s", want, reqBody)
		}
	}
}

func TestWebhookForkPRFallbackByBranchStillMatches(t *testing.T) {
	// fork 场景 pull_requests 为空数组：以 head_branch == agent/<session_id> 反查匹配。
	h := newHarness(t)
	h.registerSession()
	body := workflowRunPayload(map[string]any{
		"workflow_run": map[string]any{
			"id":            int64(7),
			"workflow_id":   int64(2628005),
			"head_sha":      "1111111111111111111111111111111111111111",
			"head_branch":   "agent/sess-0001",
			"conclusion":    "failure",
			"pull_requests": []map[string]any{},
		},
	})
	rec := h.serveDefault(body, "d-fork-1")
	if got := decodeBody(t, rec)["status"]; got != "wake_dispatched" {
		t.Fatalf("status = %v body=%s", got, rec.Body.String())
	}
}

func TestWebhookSameSessionWakesAreSerialized(t *testing.T) {
	h := newHarness(t, withEngineDelay(30*time.Millisecond))
	h.registerSession()
	body := workflowRunPayload(nil)

	const n = 5
	var wg sync.WaitGroup
	var mu sync.Mutex
	codes := make([]int, 0, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			rec := h.serveDefault(body, fmt.Sprintf("d-serial-%d", i))
			mu.Lock()
			codes = append(codes, rec.Code)
			mu.Unlock()
		}(i)
	}
	wg.Wait()
	for _, c := range codes {
		if c != http.StatusOK {
			t.Fatalf("concurrent wake got status %d", c)
		}
	}
	if got := h.engine.maxOverlap(); got != 1 {
		t.Fatalf("same-session wake must be serialized, max overlap = %d", got)
	}
	if got := h.engine.requestCount(); got != n {
		t.Fatalf("wake count = %d want %d", got, n)
	}
}

func TestWebhookDifferentSessionsWakeConcurrently(t *testing.T) {
	// 不同会话互不阻塞（仅同会话串行）。
	h := newHarness(t, withEngineDelay(30*time.Millisecond))
	for _, id := range []string{"sess-a", "sess-b", "sess-c"} {
		_, _, err := h.sessions.Upsert(SessionRegUpsert{
			SessionID:     id,
			RepoID:        751939740,
			PRNumber:      7,
			HeadSHA:       "1111111111111111111111111111111111111111",
			CIWorkflowIDs: []int64{2628005},
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	for _, id := range []string{"sess-a", "sess-b", "sess-c"} {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			body := workflowRunPayload(map[string]any{
				"workflow_run": map[string]any{
					"id":            int64(9),
					"workflow_id":   int64(2628005),
					"head_sha":      "1111111111111111111111111111111111111111",
					"head_branch":   "agent/" + id,
					"conclusion":    "failure",
					"pull_requests": []map[string]any{},
				},
			})
			h.serveDefault(body, "d-concurrent-"+id)
		}(id)
	}
	wg.Wait()
	if got := h.engine.requestCount(); got != 3 {
		t.Fatalf("wake count = %d want 3", got)
	}
}

func TestWebhookInlineFailureDefersToQueue(t *testing.T) {
	h := newHarness(t) // engine 正常
	h.registerSession()
	h.engineSrv.Close() // 之后引擎离线：连接拒绝

	body := workflowRunPayload(nil)
	rec := h.serveDefault(body, "d-defer-1")
	if rec.Code != http.StatusOK {
		t.Fatalf("got %d want 200 (deferred), body=%s", rec.Code, rec.Body.String())
	}
	if got := decodeBody(t, rec)["status"]; got != "wake_deferred" {
		t.Fatalf("status = %v body=%s", got, rec.Body.String())
	}
	tasks := h.queue.Snapshot()
	if len(tasks) != 1 {
		t.Fatalf("queue len = %d want 1", len(tasks))
	}
	if tasks[0].Request.SessionID != "sess-0001" || tasks[0].Request.Event.RunID != 8829294801 {
		t.Fatalf("unexpected task: %+v", tasks[0])
	}

	// 引擎恢复后补投成功。
	h.engine.status = http.StatusOK
	h2 := httptest.NewServer(h.engine)
	defer h2.Close()
	h.backend.wake = NewWakeClient(&AgentEngineConfig{Endpoint: h2.URL, TimeoutSeconds: 2})

	delivered, dropped, kept, dead := processWakeQueue(context.Background(), h.backend)
	if delivered != 1 || kept != 0 || dead != 0 || dropped != 0 {
		t.Fatalf("delivered=%d dropped=%d kept=%d dead=%d", delivered, dropped, kept, dead)
	}
	if len(h.queue.Snapshot()) != 0 {
		t.Fatalf("queue must be empty after delivery")
	}
	if n := h.engine.requestCount(); n != 1 {
		t.Fatalf("engine wake count after retry = %d", h.engine.requestCount())
	}
	snap, _ := h.sessions.Snapshot()
	if snap["sess-0001"].WakeCount != 1 {
		t.Fatal("MarkWoke missing")
	}
}

func TestWebhookWakeRetryBudgetExhaustedAlertsHuman(t *testing.T) {
	h := newHarness(t, withNoEngine())
	h.cfg.AgentEngine.MaxWakeRetries = 2
	h.cfg.AgentEngine.RetryIntervalSec = 0 // 测试确定性：立即可重试
	h.registerSession()

	body := workflowRunPayload(nil)
	rec := h.serveDefault(body, "d-budget-1")
	if got := decodeBody(t, rec)["status"]; got != "wake_deferred" {
		t.Fatalf("status = %v", got)
	}
	for round := 1; round <= 2; round++ {
		delivered, dropped, kept, dead := processWakeQueue(context.Background(), h.backend)
		_ = delivered
		_ = dropped
		if round < 2 {
			if kept != 1 || dead != 0 {
				t.Fatalf("round %d: kept=%d dead=%d", round, kept, dead)
			}
		} else if dead != 1 {
			t.Fatalf("final round: dead=%d want 1", dead)
		}
	}
	if len(h.queue.Snapshot()) != 0 {
		t.Fatal("queue must be empty after dead-letter")
	}
	// 必达人类告警：ERR_WAKE_DELIVERY_FAILED 已派发并带 runbook 索引。
	alerts := h.recorder.deliveries()
	if len(alerts) != 1 {
		t.Fatalf("wake-dead alert count = %d", len(alerts))
	}
	a := alerts[0]
	if a.ErrCode != ErrWakeDeliveryFailed {
		t.Fatalf("err_code = %s", a.ErrCode)
	}
	if a.RunbookPath != "student-ops/runbooks/ERR_WAKE_DELIVERY_FAILED.md" {
		t.Fatalf("runbook = %s", a.RunbookPath)
	}
	if !h.logcap.contains("wake retry budget exhausted") {
		t.Fatal("expected exhaustion log")
	}
}

func TestProcessWakeQueueDropsTaskForClosedSession(t *testing.T) {
	h := newHarness(t, withNoEngine())
	h.registerSession()
	task := WakeTask{
		CreatedUnix:   time.Now().Unix(),
		NextRetryUnix: time.Now().Unix(),
		Request: WakeRequest{
			SessionID: "sess-0001",
			Branch:    WakeBranchCiSelfHeal,
		},
	}
	if err := h.queue.Push(task); err != nil {
		t.Fatal(err)
	}
	if err := h.sessions.Close("sess-0001"); err != nil {
		t.Fatal(err)
	}
	_, dropped, kept, dead := processWakeQueue(context.Background(), h.backend)
	if dropped != 1 || kept != 0 || dead != 0 {
		t.Fatalf("dropped=%d kept=%d dead=%d", dropped, kept, dead)
	}
}

// TestMatchSessionDeterministicOnDuplicateExactMatch（DEF-02）：两个活跃会话四元组
// 完全相同（未禁止的重复登记场景）时，唤醒对象不得随 map 哈希序漂移 ——
// 胜者恒定为 UpdatedAt 最新者；同刻按 session_id 字典序小者决胜。
func TestMatchSessionDeterministicOnDuplicateExactMatch(t *testing.T) {
	ev := CIEvent{
		RepoID:     751939740,
		WorkflowID: 2628005,
		HeadSHA:    "1111111111111111111111111111111111111111",
		HeadBranch: "agent/sess-b",
		PRNumbers:  []int{7},
	}
	mk := func(id, updated string) SessionState {
		return SessionState{
			SessionID:     id,
			RepoID:        751939740,
			PRNumber:      7,
			HeadSHA:       "1111111111111111111111111111111111111111",
			CIWorkflowIDs: []int64{2628005},
			Status:        SessionStatusActive,
			UpdatedAt:     updated,
		}
	}

	// 场景 1：UpdatedAt 不同 → 最新者恒胜；跨 32 次调用（覆盖 map 随机遍历序）。
	older := mk("sess-b", "2024-05-01T00:00:00Z")
	newer := mk("sess-a", "2024-05-01T00:00:01Z")
	snapshot := map[string]SessionState{"sess-b": older, "sess-a": newer}
	for i := 0; i < 32; i++ {
		got, reason, ok := matchSession(snapshot, ev)
		if !ok || got.SessionID != "sess-a" {
			t.Fatalf("iteration %d: winner=%q ok=%v reason=%q, want sess-a (UpdatedAt 最新)",
				i, got.SessionID, ok, reason)
		}
	}

	// 场景 2：RFC3339Nano 尾零裁剪会令字典序倒挂（"...00Z" > "...00.5Z"），
	// 必须按 time.Parse 后的时间比较：00:00:00.5 秒晚于 00:00:00 → fractional 者胜。
	wholeSec := mk("sess-x", "2024-05-01T00:00:00Z")
	fracSec := mk("sess-y", "2024-05-01T00:00:00.5Z")
	snapshot = map[string]SessionState{"sess-x": wholeSec, "sess-y": fracSec}
	for i := 0; i < 32; i++ {
		got, _, ok := matchSession(snapshot, ev)
		if !ok || got.SessionID != "sess-y" {
			t.Fatalf("fraction-second iteration %d: winner=%q ok=%v, want sess-y", i, got.SessionID, ok)
		}
	}

	// 场景 3：同刻决胜 → session_id 字典序小者胜。
	zeta := mk("sess-zeta", "2024-05-01T00:00:00Z")
	alpha := mk("sess-alpha", "2024-05-01T00:00:00Z")
	snapshot = map[string]SessionState{"sess-zeta": zeta, "sess-alpha": alpha}
	for i := 0; i < 32; i++ {
		got, _, ok := matchSession(snapshot, ev)
		if !ok || got.SessionID != "sess-alpha" {
			t.Fatalf("tie iteration %d: winner=%q ok=%v, want sess-alpha", i, got.SessionID, ok)
		}
	}

	// 拒因逻辑回归：重复登记不影响拒因排序（workflow 白名单优先报出）。
	restricted := ev
	restricted.WorkflowID = 999999
	if _, reason, ok := matchSession(snapshot, restricted); ok || reason != "workflow_not_whitelisted" {
		t.Fatalf("reason=%q ok=%v, want workflow_not_whitelisted", reason, ok)
	}
}
