package main

// testutil_test.go — 测试共享夹具：配置对象构造、伪造 AgentEngine、录制通道、签名请求构造。

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// testConfig 构造指向临时目录的最小可用配置。
func testConfig(t *testing.T) *Config {
	t.Helper()
	cfg := &Config{}
	cfg.applyDefaults()
	cfg.Webhook.Secret = "test-webhook-secret"
	cfg.Webhook.Listen = "127.0.0.1:0"
	cfg.Control.Listen = "127.0.0.1:0"
	cfg.StateDir = t.TempDir()
	cfg.AgentEngine.Endpoint = "http://127.0.0.1:1"
	cfg.Delivery.Attempts = 1
	cfg.Delivery.TimeoutSeconds = 2
	cfg.Channels.Wecom = &WecomChannelConfig{Enabled: true, WebhookURL: "http://127.0.0.1:1/hook"}
	return cfg
}

// writeConfigFile 落盘 0600 配置文件（供 LoadConfig 路径测试）。
func writeConfigFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "notifier.json")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// discardLogger 静默日志。
func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError + 1}))
}

// captureLogger 捕获日志文本（断言结构化丢弃原因）。
type captureLogger struct {
	mu  sync.Mutex
	buf bytes.Buffer
	log *slog.Logger
}

func newCaptureLogger() *captureLogger {
	c := &captureLogger{}
	c.log = slog.New(slog.NewTextHandler(&c.buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return c
}

func (c *captureLogger) contains(substr string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.Contains(c.buf.String(), substr)
}

// recordingChannel 记录投递内容的伪通道。
type recordingChannel struct {
	mu   sync.Mutex
	got  []*Alert
	fail bool
}

func (c *recordingChannel) Name() string { return "recorder" }

func (c *recordingChannel) Send(_ context.Context, a *Alert) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.fail {
		return fmt.Errorf("channel down")
	}
	c.got = append(c.got, a)
	return nil
}

func (c *recordingChannel) deliveries() []*Alert {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]*Alert, len(c.got))
	copy(out, c.got)
	return out
}

func (c *recordingChannel) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.got)
}

// fakeEngine 伪造星源 AgentEngine：记录唤醒请求并侦测并发重叠。
type fakeEngine struct {
	mu      sync.Mutex
	reqs    []map[string]any
	bodies  []string
	delay   time.Duration
	status  int
	cur     int
	overlap int
}

func (e *fakeEngine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	e.cur++
	if e.cur > e.overlap {
		e.overlap = e.cur
	}
	d := e.delay
	e.mu.Unlock()
	if d > 0 {
		time.Sleep(d)
	}
	var req map[string]any
	body := new(bytes.Buffer)
	_, _ = body.ReadFrom(r.Body)
	_ = json.Unmarshal(body.Bytes(), &req)
	e.mu.Lock()
	e.cur--
	e.reqs = append(e.reqs, req)
	e.bodies = append(e.bodies, body.String())
	status := e.status
	e.mu.Unlock()
	if status == 0 {
		status = http.StatusOK
	}
	w.WriteHeader(status)
}

func (e *fakeEngine) requestCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.reqs)
}

func (e *fakeEngine) maxOverlap() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.overlap
}

func (e *fakeEngine) lastBody() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.bodies) == 0 {
		return ""
	}
	return e.bodies[len(e.bodies)-1]
}

// signBody 计算 GitHub X-Hub-Signature-256。
func signBody(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// workflowRunPayload 构造 workflow_run 事件载荷。
func workflowRunPayload(opts map[string]any) []byte {
	payload := map[string]any{
		"action": "completed",
		"repository": map[string]any{
			"id":        int64(751939740),
			"full_name": "dailiduzhou/student-app",
			"name":      "student-app",
		},
		"workflow_run": map[string]any{
			"id":            int64(8829294801),
			"workflow_id":   int64(2628005),
			"path":          ".github/workflows/pr-ci.yml",
			"name":          "pr-ci",
			"head_sha":      "1111111111111111111111111111111111111111",
			"head_branch":   "agent/sess-0001",
			"conclusion":    "failure",
			"pull_requests": []map[string]any{{"number": 7}},
		},
	}
	for k, v := range opts {
		switch k {
		case "action", "repository", "workflow_run":
			payload[k] = v
		default:
			payload[k] = v
		}
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	return raw
}

// webhookRequest 构造带签名的 Webhook 请求。
func webhookRequest(t *testing.T, path string, body []byte, secret, delivery, event string) *http.Request {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	if delivery != "" {
		req.Header.Set(delivHeader, delivery)
	}
	if event != "" {
		req.Header.Set(eventHeader, event)
	}
	if secret != "" {
		req.Header.Set(sigHeader, signBody(secret, body))
	}
	return req
}

// harness Webhook 处理器测试夹具。
type harness struct {
	t         *testing.T
	cfg       *Config
	handler   *WebhookHandler
	engine    *fakeEngine
	engineSrv *httptest.Server
	noEngine  bool
	sessions  *SessionStore
	queue     *WakeQueue
	alerter   *Alerter
	locks     *SessionLocks
	dedup     *DedupStore
	logcap    *captureLogger
	recorder  *recordingChannel
	backend   *serveBackend
}

type harnessOpt func(*harness)

func withEngineDelay(d time.Duration) harnessOpt {
	return func(h *harness) {
		h.engine.delay = d
	}
}

func withNoEngine() harnessOpt { // 引擎不可达：不启动伪造服务
	return func(h *harness) {
		h.noEngine = true
		h.cfg.AgentEngine.Endpoint = "http://127.0.0.1:1" // 保留端口，必然连接拒绝
	}
}

func newHarness(t *testing.T, opts ...harnessOpt) *harness {
	t.Helper()
	h := &harness{t: t, engine: &fakeEngine{}}
	h.cfg = testConfig(t)
	h.cfg.AgentEngine.TimeoutSeconds = 2
	h.cfg.AgentEngine.MaxWakeRetries = 2
	h.cfg.AgentEngine.RetryIntervalSec = 1
	for _, o := range opts {
		o(h)
	}
	var err error
	h.sessions, err = NewSessionStore(h.cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	h.dedup, err = NewDedupStore(h.cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	h.queue, err = NewWakeQueue(h.cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	h.logcap = newCaptureLogger()
	h.recorder = &recordingChannel{}
	h.alerter = &Alerter{
		channels:  []Channel{h.recorder},
		spool:     &AlertSpool{dir: filepath.Join(h.cfg.StateDir, defaultSpoolSubdir, "alerts"), deadDir: filepath.Join(h.cfg.StateDir, defaultSpoolSubdir, "dead")},
		log:       h.logcap.log,
		attempts:  1,
		timeout:   2 * time.Second,
		maxAgeSec: 24 * 3600,
	}
	if err := os.MkdirAll(h.alerter.spool.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(h.alerter.spool.deadDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if !h.noEngine {
		h.engineSrv = httptest.NewServer(h.engine)
		h.cfg.AgentEngine.Endpoint = h.engineSrv.URL
	}
	h.locks = NewSessionLocks()
	h.handler = &WebhookHandler{
		secret:    []byte(h.cfg.Webhook.Secret),
		maxBody:   h.cfg.Webhook.MaxBodyBytes,
		dedup:     h.dedup,
		sessions:  h.sessions,
		wake:      NewWakeClient(&h.cfg.AgentEngine),
		queue:     h.queue,
		locks:     h.locks,
		alerter:   h.alerter,
		probeCfg:  &h.cfg.Probe,
		log:       h.logcap.log,
		inlineCap: time.Duration(defaultInlineWakeCap) * time.Second,
	}
	h.backend = &serveBackend{
		cfg:      h.cfg,
		log:      h.logcap.log,
		dedup:    h.dedup,
		sessions: h.sessions,
		wake:     h.handler.wake,
		queue:    h.queue,
		locks:    h.locks,
		alerter:  h.alerter,
	}
	t.Cleanup(func() {
		if h.engineSrv != nil {
			h.engineSrv.Close()
		}
	})
	return h
}

// registerSession 登记默认测试会话（与 workflowRunPayload 缺省值匹配）。
func (h *harness) registerSession() SessionState {
	sess, status, err := h.sessions.Upsert(SessionRegUpsert{
		SessionID:     "sess-0001",
		RepoID:        751939740,
		RepoFullName:  "dailiduzhou/student-app",
		PRNumber:      7,
		HeadSHA:       "1111111111111111111111111111111111111111",
		CIWorkflowIDs: []int64{2628005},
	})
	if err != nil || status != "registered" {
		h.t.Fatalf("registerSession: status=%s err=%v", status, err)
	}
	return sess
}

// serve 执行一次请求并返回响应记录。
func (h *harness) serve(body []byte, delivery, event, secret string) *httptest.ResponseRecorder {
	req := webhookRequest(h.t, h.cfg.Webhook.Path, body, secret, delivery, event)
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	return rec
}

// serveDefault 以正确签名与默认 delivery/event 执行请求。
func (h *harness) serveDefault(body []byte, delivery string) *httptest.ResponseRecorder {
	return h.serve(body, delivery, "workflow_run", h.cfg.Webhook.Secret)
}

func decodeBody(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("response not json: %q", rec.Body.String())
	}
	return out
}
