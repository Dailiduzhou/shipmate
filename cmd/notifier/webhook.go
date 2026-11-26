package main

// webhook.go — GitHub CI Webhook 入口管线（cmd/notifier/AGENTS.md §二）：
//   1MB 体积上限 → HMAC-SHA256 常量时间验签（401）→ delivery_id 持久化去重（幂等 200）
//   → 仅消费 workflow_run completed/failure → 四元组精确匹配活跃会话最新 head_sha
//   → 同会话串行 ksadk_resume 唤醒（仅 ci_self_heal 分支）。
// 不匹配事件一律静默丢弃并记录结构化日志（返回 200，避免 GitHub 无意义重投）。

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	sigHeader   = "X-Hub-Signature-256"
	sigPrefix   = "sha256="
	delivHeader = "X-GitHub-Delivery"
	eventHeader = "X-GitHub-Event"
)

var agentBranchRe = regexp.MustCompile(`^agent/[A-Za-z0-9._-]{1,120}$`)

// CIEvent 从 workflow_run 事件载荷提取的最小字段集（字段缺失视为畸形请求）。
type CIEvent struct {
	Action       string `json:"action"`
	RepoID       int64  `json:"repository_id"`
	RepoFullName string `json:"repository_full_name"`
	RunID        int64  `json:"run_id"`
	WorkflowID   int64  `json:"workflow_id"`
	WorkflowPath string `json:"workflow_path"`
	HeadSHA      string `json:"head_sha"`
	HeadBranch   string `json:"head_branch"`
	Conclusion   string `json:"conclusion"`
	PRNumbers    []int  `json:"pull_request_numbers"`
}

// WebhookHandler Webhook HTTP 处理器。
type WebhookHandler struct {
	secret    []byte
	maxBody   int64
	dedup     *DedupStore
	sessions  *SessionStore
	wake      *WakeClient
	queue     *WakeQueue
	locks     *SessionLocks
	alerter   *Alerter
	probeCfg  *ProbeConfig
	log       *slog.Logger
	inlineCap time.Duration // 内联唤醒硬上限（GitHub 10s 超时约束）
}

// SessionLocks 按 session_id 维度的串行锁（同会话唤醒互斥）。
type SessionLocks struct {
	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

func NewSessionLocks() *SessionLocks {
	return &SessionLocks{locks: map[string]*sync.Mutex{}}
}

func (l *SessionLocks) Lock(sessionID string) func() {
	l.mu.Lock()
	m, ok := l.locks[sessionID]
	if !ok {
		m = &sync.Mutex{}
		l.locks[sessionID] = m
	}
	l.mu.Unlock()
	m.Lock()
	return m.Unlock
}

func (h *WebhookHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONStatus(w, http.StatusMethodNotAllowed, map[string]string{"error": "method_not_allowed"})
		return
	}
	// 请求体大小硬上限（≤1MB）：MaxBytesReader 在读入超限时立即截断连接返回 413。
	r.Body = http.MaxBytesReader(w, r.Body, h.maxBody+1)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			h.log.Warn("webhook body over limit", "limit", maxErr.Limit)
			writeJSONStatus(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "body_too_large"})
			return
		}
		writeJSONStatus(w, http.StatusBadRequest, map[string]string{"error": "body_read_failed"})
		return
	}
	if int64(len(body)) > h.maxBody {
		writeJSONStatus(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "body_too_large"})
		return
	}
	deliveryID := strings.TrimSpace(r.Header.Get(delivHeader))
	eventType := strings.TrimSpace(r.Header.Get(eventHeader))
	if deliveryID == "" {
		h.log.Warn("webhook missing delivery id", "remote", r.RemoteAddr)
		writeJSONStatus(w, http.StatusBadRequest, map[string]string{"error": "missing_delivery_id"})
		return
	}
	// 验签：缺失或不匹配直接 401（常量时间比较 hmac.Equal）；任何日志不得输出密钥或签名期望值。
	if !h.verifySignature(body, r.Header.Get(sigHeader)) {
		h.log.Warn("webhook signature rejected", "delivery_id", deliveryID, "remote", r.RemoteAddr)
		writeJSONStatus(w, http.StatusUnauthorized, map[string]string{"error": "invalid_signature"})
		return
	}
	// 去重：验签通过后先行原子落盘再进入消费（重复投递幂等返回 200）。
	dup, err := h.dedup.Record(deliveryID, eventType)
	if err != nil {
		h.log.Error("dedup store failure", "delivery_id", deliveryID, "error", err.Error())
		writeJSONStatus(w, http.StatusServiceUnavailable, map[string]string{"error": "dedup_unavailable"})
		return
	}
	if dup {
		h.log.Info("duplicate delivery ignored", "delivery_id", deliveryID, "event", eventType)
		writeJSONStatus(w, http.StatusOK, map[string]string{"status": "duplicate"})
		return
	}
	if eventType != "workflow_run" {
		h.log.Info("event type ignored", "delivery_id", deliveryID, "event", eventType)
		writeJSONStatus(w, http.StatusOK, map[string]string{"status": "ignored", "reason": "non_workflow_run_event"})
		return
	}
	ev, errCode, err := parseCIEvent(body)
	if err != nil {
		h.log.Warn("malformed workflow_run payload", "delivery_id", deliveryID, "error", err.Error())
		writeJSONError(w, errCode)
		return
	}
	if ev.Action != "completed" || ev.Conclusion != "failure" {
		h.log.Info("workflow_run not a failure completion", "delivery_id", deliveryID, "action", ev.Action, "conclusion", ev.Conclusion)
		writeJSONStatus(w, http.StatusOK, map[string]string{"status": "ignored", "reason": "not_failure_completed"})
		return
	}
	if !agentBranchRe.MatchString(ev.HeadBranch) {
		h.log.Info("event on non-managed branch dropped", "delivery_id", deliveryID, "head_branch", RedactText(ev.HeadBranch))
		writeJSONStatus(w, http.StatusOK, map[string]string{"status": "ignored", "reason": "non_agent_branch"})
		return
	}
	snapshot, err := h.sessions.Snapshot()
	if err != nil {
		h.log.Error("session snapshot failure", "delivery_id", deliveryID, "error", err.Error())
		writeJSONStatus(w, http.StatusServiceUnavailable, map[string]string{"error": "sessions_unavailable"})
		return
	}
	sess, matchReason, ok := matchSession(snapshot, ev)
	if !ok {
		h.log.Info("ci failure event dropped", "delivery_id", deliveryID, "reason", matchReason,
			"event_head_sha", ev.HeadSHA, "event_workflow_id", ev.WorkflowID)
		writeJSONStatus(w, http.StatusOK, map[string]string{"status": "ignored", "reason": matchReason})
		return
	}
	h.log.Info("ci failure matched active session", "delivery_id", deliveryID, "session_id", sess.SessionID,
		"pr_number", sess.PRNumber, "head_sha", ev.HeadSHA, "run_id", ev.RunID)

	unlock := h.locks.Lock(sess.SessionID) // 同会话串行调度
	defer unlock()
	// 加锁后复核会话仍活跃（应对唤醒前被取消/关停）。
	fresh, err := h.sessions.Snapshot()
	if err != nil || fresh[sess.SessionID].Status != SessionStatusActive {
		h.log.Info("session closed before wake", "delivery_id", deliveryID, "session_id", sess.SessionID)
		writeJSONStatus(w, http.StatusOK, map[string]string{"status": "ignored", "reason": "session_closed"})
		return
	}
	req := newWakeRequest(fresh[sess.SessionID], ev, deliveryID)
	inlineCtx, cancel := context.WithTimeout(r.Context(), h.inlineCap)
	defer cancel()
	err = h.wake.Wake(inlineCtx, req)
	if err == nil {
		_ = h.sessions.MarkWoke(sess.SessionID)
		h.log.Info("wake dispatched", "delivery_id", deliveryID, "session_id", sess.SessionID, "run_id", ev.RunID)
		writeJSONStatus(w, http.StatusOK, map[string]string{"status": "wake_dispatched", "session_id": sess.SessionID})
		return
	}
	// 内联唤醒失败 → 落盘重试队列（必达补充通道），仍向 GitHub 返回 200 避免重复投递风暴。
	task := WakeTask{
		CreatedUnix:   time.Now().Unix(),
		NextRetryUnix: time.Now().Unix(),
		Attempts:      0,
		LastError:     RedactText(err.Error()),
		Request:       req,
	}
	if qErr := h.queue.Push(task); qErr != nil {
		h.log.Error("wake queue push failed", "delivery_id", deliveryID, "session_id", sess.SessionID, "error", qErr.Error())
		h.dispatchWakeDeadAlert(ev, deliveryID, sess, "queue_write_failed")
		writeJSONStatus(w, http.StatusInternalServerError, map[string]string{"error": "wake_queue_unavailable"})
		return
	}
	h.log.Warn("wake deferred to retry queue", "delivery_id", deliveryID, "session_id", sess.SessionID, "error", task.LastError)
	writeJSONStatus(w, http.StatusOK, map[string]string{"status": "wake_deferred", "session_id": sess.SessionID})
}

func (h *WebhookHandler) dispatchWakeDeadAlert(ev CIEvent, deliveryID string, sess SessionState, cause string) {
	alert, err := NewAlert(AlertIntake{
		AppID:       h.probeCfg.AppID,
		Environment: h.probeCfg.Environment,
		ErrCode:     ErrWakeDeliveryFailed,
		Summary: fmt.Sprintf("CI failure wake undeliverable: cause=%s session=%s run_id=%d head_sha=%s delivery=%s",
			cause, sess.SessionID, ev.RunID, ev.HeadSHA, deliveryID),
	})
	if err != nil {
		h.log.Error("wake-dead alert build failed", "error", err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := h.alerter.Dispatch(ctx, alert); err != nil {
		h.log.Error("wake-dead alert dispatch failed", "error", err.Error())
	}
}

// verifySignature 常量时间核验 X-Hub-Signature-256：sha256= 前缀 + 64 位小写 hex。
func (h *WebhookHandler) verifySignature(body []byte, header string) bool {
	if !strings.HasPrefix(header, sigPrefix) {
		return false
	}
	got, err := hex.DecodeString(strings.TrimPrefix(header, sigPrefix))
	if err != nil || len(got) != sha256.Size {
		return false
	}
	mac := hmac.New(sha256.New, h.secret)
	mac.Write(body)
	return hmac.Equal(mac.Sum(nil), got)
}

// parseCIEvent 从 workflow_run 载荷提取必需字段；字段随平台演进故不启用未知字段拒绝，
// 但重复键一律拒绝（歧义防御）。畸形载荷返回 400。
func parseCIEvent(body []byte) (CIEvent, string, error) {
	var ev CIEvent
	if err := ScanDuplicateKeys(body); err != nil {
		return ev, "malformed_payload", err
	}
	var raw struct {
		Action     string `json:"action"`
		Repository struct {
			ID       int64  `json:"id"`
			FullName string `json:"full_name"`
		} `json:"repository"`
		WorkflowRun struct {
			ID           int64  `json:"id"`
			WorkflowID   int64  `json:"workflow_id"`
			Path         string `json:"path"`
			Name         string `json:"name"`
			HeadSHA      string `json:"head_sha"`
			HeadBranch   string `json:"head_branch"`
			Conclusion   string `json:"conclusion"`
			PullRequests []struct {
				Number int `json:"number"`
			} `json:"pull_requests"`
		} `json:"workflow_run"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return ev, "malformed_payload", err
	}
	ev.Action = raw.Action
	ev.RepoID = raw.Repository.ID
	ev.RepoFullName = raw.Repository.FullName
	ev.RunID = raw.WorkflowRun.ID
	ev.WorkflowID = raw.WorkflowRun.WorkflowID
	ev.WorkflowPath = raw.WorkflowRun.Path
	ev.HeadSHA = strings.ToLower(strings.TrimSpace(raw.WorkflowRun.HeadSHA))
	ev.HeadBranch = raw.WorkflowRun.HeadBranch
	ev.Conclusion = raw.WorkflowRun.Conclusion
	for _, pr := range raw.WorkflowRun.PullRequests {
		ev.PRNumbers = append(ev.PRNumbers, pr.Number)
	}
	if ev.Action == "" || ev.RepoID == 0 || ev.RunID == 0 || ev.WorkflowID == 0 || ev.HeadSHA == "" || ev.HeadBranch == "" {
		return ev, "malformed_payload", fmt.Errorf("missing required workflow_run fields")
	}
	if !sha40Re.MatchString(ev.HeadSHA) {
		return ev, "malformed_payload", fmt.Errorf("head_sha must be 40 hex chars")
	}
	return ev, "", nil
}

// matchSession 四元组精确匹配（repository.id, pr_number, head_sha, workflow_id）：
// 仅活跃会话 + workflow 白名单 + 最新 head_sha 精确相等 + PR 号命中（或 head_branch 反查）。
// 同一事件可能同时精确命中多个重复登记的活跃会话（如同 repo+pr 双登记）：胜者按
// UpdatedAt 最新者确定（时间戳经 time.Parse 解析后比较，杜绝 RFC3339Nano 尾零裁剪
// 带来的字典序倒挂）；同刻或时间不可解析时按 session_id 字典序小者决胜 ——
// 两个维度均为全序，保证唤醒对象不随 map 哈希序漂移。拒因排序逻辑仅用于排障日志。
func matchSession(sessions map[string]SessionState, ev CIEvent) (SessionState, string, bool) {
	repoMatched := false
	activeMatched := false
	bestRank := 0
	bestReason := "repo_not_tracked"
	var winner SessionState
	haveWinner := false
	for _, s := range sessions {
		if s.RepoID != ev.RepoID {
			continue
		}
		repoMatched = true
		if s.Status != SessionStatusActive {
			continue
		}
		activeMatched = true
		var reason string
		rank := 1
		switch {
		case !int64In(s.CIWorkflowIDs, ev.WorkflowID):
			reason = "workflow_not_whitelisted"
		case s.HeadSHA != ev.HeadSHA:
			reason, rank = "stale_head_sha", 2
		case !prMatches(s, ev):
			reason, rank = "pr_mismatch", 3
		default:
			if !haveWinner || sessionFresher(s, winner) {
				winner, haveWinner = s, true
			}
			continue
		}
		if rank > bestRank {
			bestRank, bestReason = rank, reason
		}
	}
	if haveWinner {
		return winner, "", true
	}
	if !repoMatched {
		return SessionState{}, "repo_not_tracked", false
	}
	if !activeMatched {
		return SessionState{}, "session_closed", false
	}
	return SessionState{}, bestReason, false
}

// sessionFresher 判定候选 a 是否应胜过当前胜者 b：UpdatedAt 新者胜；
// 同刻（或时间戳不可解析的防御场景）按 session_id 字典序小者胜。
func sessionFresher(a, b SessionState) bool {
	ta, ea := time.Parse(time.RFC3339, a.UpdatedAt)
	tb, eb := time.Parse(time.RFC3339, b.UpdatedAt)
	if ea == nil && eb == nil && !ta.Equal(tb) {
		return ta.After(tb)
	}
	return a.SessionID < b.SessionID
}

// prMatches PR 号一致性：pull_requests 数组命中为首选；数组缺失（如 fork 场景）时以
// head_branch == agent/<session_id> 反查会话自身登记的 PR 号兜底。
func prMatches(s SessionState, ev CIEvent) bool {
	for _, n := range ev.PRNumbers {
		if n == s.PRNumber {
			return true
		}
	}
	return len(ev.PRNumbers) == 0 && ev.HeadBranch == "agent/"+s.SessionID
}

func int64In(list []int64, v int64) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func writeJSONStatus(w http.ResponseWriter, code int, body map[string]string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}

func writeJSONError(w http.ResponseWriter, errCode string) {
	writeJSONStatus(w, http.StatusBadRequest, map[string]string{"error": errCode})
}
