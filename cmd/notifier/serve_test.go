package main

// serve_test.go — 守护进程端到端集成（RunServe 全链路）：Webhook 验签唤醒、
// 控制面告警入口（TCP + Unix Socket）、会话登记与优雅停机。

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

type daemonFixture struct {
	engine           *fakeEngine
	engineSrv        *httptest.Server
	chSrv            *httptest.Server
	cfg              *Config
	cfgPath          string
	webhookURL       string
	webhookHealthURL string
	controlURL       string
	log              *captureLogger
	channelMu        *sync.Mutex
	channelAlerts    []string
}

func (f *daemonFixture) alerts() []string {
	f.channelMu.Lock()
	defer f.channelMu.Unlock()
	return append([]string(nil), f.channelAlerts...)
}

func startDaemon(t *testing.T) (*daemonFixture, func()) {
	t.Helper()
	f := &daemonFixture{engine: &fakeEngine{}}
	f.engineSrv = httptest.NewServer(f.engine)
	f.log = newCaptureLogger()

	// 伪造企微通道：记录送达告警并返回业务码 0。
	f.channelMu = &sync.Mutex{}
	f.chSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Markdown struct {
				Content string `json:"content"`
			} `json:"markdown"`
		}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		f.channelMu.Lock()
		f.channelAlerts = append(f.channelAlerts, payload.Markdown.Content)
		f.channelMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"errcode":0}`))
	}))
	webhookPort := freePort(t)
	controlPort := freePort(t)
	stateDir := t.TempDir()
	// darwin sun_path 上限 104 字节：使用短路径避免 listen unix bind 失败。
	sockPath := filepath.Join("/tmp", fmt.Sprintf("notifier-test-%d.sock", time.Now().UnixNano()))
	t.Cleanup(func() { _ = os.Remove(sockPath) })

	cfg := `{
		"webhook": {"listen": "127.0.0.1:%d", "secret": "it-secret"},
		"control": {"listen": "127.0.0.1:%d", "unix_socket": "%s"},
		"agent_engine": {"endpoint": "%s", "timeout_seconds": 2, "max_wake_retries": 2, "retry_interval_seconds": 1},
		"state_dir": "%s",
		"delivery": {"attempts": 1, "timeout_seconds": 2, "backoff_seconds": [0], "spool_interval_seconds": 1},
		"channels": {"wecom": {"enabled": true, "webhook_url": "%s"}},
		"probe": {"probe_interval_seconds": -1}
	}`
	f.cfgPath = writeConfigFile(t, fmt.Sprintf(cfg, webhookPort, controlPort, sockPath, f.engineSrv.URL, escapeJSONPath(stateDir), f.chSrv.URL))
	loaded, err := LoadConfig(f.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	f.cfg = loaded
	f.webhookURL = fmt.Sprintf("http://127.0.0.1:%d%s", webhookPort, loaded.Webhook.Path)
	f.controlURL = fmt.Sprintf("http://127.0.0.1:%d", controlPort)

	f.webhookHealthURL = fmt.Sprintf("http://127.0.0.1:%d/healthz", webhookPort)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- RunServe(ctx, loaded, f.log.log) }()

	// 等待双监听 + Unix Socket 就绪。
	deadline := time.Now().Add(10 * time.Second)
	for {
		if reachableHealth(t, f.webhookHealthURL) && reachableControl(t, f.controlURL) {
			break
		}
		if time.Now().After(deadline) {
			select {
			case err := <-done:
				t.Fatalf("daemon exited: %v", err)
			default:
			}
			t.Fatalf("daemon listeners not ready; log tail: %s", f.log.buf.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	waitForFile(t, sockPath)

	teardown := func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("daemon exited with error: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("daemon did not stop in time")
		}
		f.engineSrv.Close()
		f.chSrv.Close()
	}
	return f, teardown
}

func escapeJSONPath(p string) string { return strings.ReplaceAll(p, "\\", "\\\\") }

func reachableHealth(t *testing.T, url string) bool {
	resp, err := http.Get(url)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return true
}

func reachableControl(t *testing.T, url string) bool {
	resp, err := http.Get(url + "/v1/healthz")
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func waitForFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("unix socket %s not created", path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestDaemonEndToEndWebhookWakeAndAlerts(t *testing.T) {
	f, teardown := startDaemon(t)
	defer teardown()

	// 1) 登记活跃会话（模拟 agent-engine 提案成功后登记）。
	regPayload := `{"session_id":"sess-e2e","repo_id":751939740,"pr_number":7,"head_sha":"1111111111111111111111111111111111111111","ci_workflow_ids":[2628005]}`
	resp, err := http.Post(f.controlURL+"/v1/sessions", "application/json", strings.NewReader(regPayload))
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("session register: err=%v code=%d", err, resp.StatusCode)
	}
	resp.Body.Close()

	// 2) 投递签名的 CI 失败事件 → 串行唤醒（引擎收到 ci_self_heal 恢复请求）。
	body := workflowRunPayload(nil)
	req, _ := http.NewRequest(http.MethodPost, f.webhookURL, bytes.NewReader(body))
	req.Header.Set(sigHeader, signBody("it-secret", body))
	req.Header.Set(delivHeader, "e2e-delivery-1")
	req.Header.Set(eventHeader, "workflow_run")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var wakeReply map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&wakeReply)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || wakeReply["status"] != "wake_dispatched" {
		t.Fatalf("webhook status=%d reply=%v", resp.StatusCode, wakeReply)
	}
	if n := f.engine.requestCount(); n != 1 {
		t.Fatalf("engine wakes = %d", n)
	}
	if !strings.Contains(f.engine.lastBody(), `"branch":"ci_self_heal"`) {
		t.Fatalf("wake body = %s", f.engine.lastBody())
	}

	// 2b) 伪造签名在真实监听上同样被 401。
	bad, _ := http.NewRequest(http.MethodPost, f.webhookURL, bytes.NewReader(body))
	bad.Header.Set(sigHeader, "sha256=deadbeef")
	bad.Header.Set(delivHeader, "e2e-delivery-bad")
	bad.Header.Set(eventHeader, "workflow_run")
	resp, err = http.DefaultClient.Do(bad)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("forged sig over TCP: %d", resp.StatusCode)
	}

	// 3) 控制面告警入口 → 独立通道送达。
	alertPayload := `{"severity":"P0_CRITICAL","app_id":"student-app","environment":"production","err_code":"ManualRequired","summary":"both slots unhealthy"}`
	resp, err = http.Post(f.controlURL+"/v1/alerts", "application/json", strings.NewReader(alertPayload))
	if err != nil {
		t.Fatal(err)
	}
	var alertReply map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&alertReply)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || alertReply["status"] != "sent" {
		t.Fatalf("alert intake: code=%d reply=%v", resp.StatusCode, alertReply)
	}
}

func TestDaemonUnixSocketAlertIntake(t *testing.T) {
	f, teardown := startDaemon(t)
	defer teardown()

	sockPath := f.cfg.Control.UnixSocket
	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sockPath)
		},
	}}
	resp, err := client.Post("http://unix/v1/alerts", "application/json",
		strings.NewReader(`{"err_code":"ERR_BACKUP_FAILED","app_id":"scripts","environment":"production","summary":"backup failed"}`))
	if err != nil {
		t.Fatalf("unix socket intake: %v", err)
	}
	var reply map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&reply)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || reply["status"] != "sent" {
		t.Fatalf("unix intake: code=%d reply=%v", resp.StatusCode, reply)
	}

	// 会话列表路由也可走 Unix Socket。
	resp, err = client.Get("http://unix/v1/sessions")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("unix list: err=%v code=%d", err, resp.StatusCode)
	}
	resp.Body.Close()
}

func TestDaemonWakeRetryLoopRecovers(t *testing.T) {
	f, teardown := startDaemon(t)
	defer teardown()

	// 先关掉引擎使内联唤醒失败 → 任务进入队列；守护循环自动补投直至预算耗尽，
	// 死信 + 必达人类告警（该链路完全不依赖 AgentKit 在线）。
	f.engineSrv.Close()

	if resp, err := http.Post(f.controlURL+"/v1/sessions", "application/json",
		strings.NewReader(`{"session_id":"sess-retry","repo_id":751939740,"pr_number":7,"head_sha":"1111111111111111111111111111111111111111","ci_workflow_ids":[2628005]}`)); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("session register: err=%v code=%d", err, resp.StatusCode)
	} else {
		resp.Body.Close()
	}
	body := workflowRunPayload(nil)
	req, _ := http.NewRequest(http.MethodPost, f.webhookURL, bytes.NewReader(body))
	req.Header.Set(sigHeader, signBody("it-secret", body))
	req.Header.Set(delivHeader, "e2e-retry-1")
	req.Header.Set(eventHeader, "workflow_run")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var reply map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&reply)
	resp.Body.Close()
	if reply["status"] != "wake_deferred" {
		t.Fatalf("status = %v", reply)
	}

	// 守护循环（tick 1s × 2 轮预算）后：队列收敛清空 + 死信流水 + 人类告警送达。
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		alerts := f.alerts()
		for _, a := range alerts {
			if strings.Contains(a, ErrWakeDeliveryFailed) {
				return // 必达告警已直达维护者
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("wake-dead alert never arrived; channel alerts=%v queue=%s",
		f.alerts(), readQueue(t, f.cfg.StateDir))
}

func readQueue(t *testing.T, stateDir string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(stateDir, "wake-queue.json"))
	if err != nil {
		return "<missing>"
	}
	return string(raw)
}
