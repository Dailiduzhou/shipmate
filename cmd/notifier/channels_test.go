package main

// channels_test.go — 飞书/钉钉/企微/SMTP 通道协议与签名正确性，以及 DEP07 语义
//（AgentEngine 全部端点不可达时，独立告警通道仍正常送达）。

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func sampleSentAlert(t *testing.T) *Alert {
	t.Helper()
	return sampleAlert(t)
}

func TestFeishuChannelSignsAndSends(t *testing.T) {
	var mu sync.Mutex
	var payload map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		payload = map[string]any{}
		_ = json.Unmarshal(raw, &payload)
		mu.Unlock()
		_, _ = w.Write([]byte(`{"StatusCode":0,"code":0,"msg":"ok"}`))
	}))
	defer srv.Close()

	cfg := &FeishuChannelConfig{Enabled: true, WebhookURL: srv.URL, Secret: "feishu-sign-secret"}
	ch := &feishuChannel{cfg: cfg, timeout: 2 * time.Second}
	if err := ch.Send(context.Background(), sampleSentAlert(t)); err != nil {
		t.Fatalf("send: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if payload["msg_type"] != "text" {
		t.Fatalf("msg_type = %v", payload["msg_type"])
	}
	content := payload["content"].(map[string]any)["text"].(string)
	if !strings.Contains(content, "ManualRequired") || !strings.Contains(content, "student-ops/runbooks/ManualRequired.md") {
		t.Fatalf("content missing err_code/runbook: %s", content)
	}
	// 验签：sign = base64(hmac_sha256("<ts>\n<secret>", ""))。
	ts := strconv.FormatInt(int64(payload["timestamp"].(float64)), 10)
	mac := hmac.New(sha256.New, []byte(ts+"\n"+cfg.Secret))
	want := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	if subtle.ConstantTimeCompare([]byte(payload["sign"].(string)), []byte(want)) != 1 {
		t.Fatalf("feishu sign mismatch: got %v want %s", payload["sign"], want)
	}
}

func TestFeishuChannelRejectsBusinessError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":19021,"msg":"sign match fail"}`))
	}))
	defer srv.Close()
	ch := &feishuChannel{cfg: &FeishuChannelConfig{Enabled: true, WebhookURL: srv.URL}, timeout: 2 * time.Second}
	if err := ch.Send(context.Background(), sampleSentAlert(t)); err == nil {
		t.Fatal("business code != 0 must fail delivery")
	}
}

func TestDingtalkChannelSignsQueryParams(t *testing.T) {
	var mu sync.Mutex
	var gotURL string
	var payload map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotURL = r.URL.String()
		payload = map[string]any{}
		_ = json.Unmarshal(raw, &payload)
		mu.Unlock()
		_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
	}))
	defer srv.Close()

	cfg := &DingtalkChannelConfig{Enabled: true, WebhookURL: srv.URL + "?access_token=tok", Secret: "SECsecret123", Keyword: "同舟"}
	ch := &dingtalkChannel{cfg: cfg, timeout: 2 * time.Second}
	if err := ch.Send(context.Background(), sampleSentAlert(t)); err != nil {
		t.Fatalf("send: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	u, err := url.Parse(gotURL)
	if err != nil {
		t.Fatal(err)
	}
	if u.Query().Get("access_token") != "tok" {
		t.Fatalf("access_token query dropped: %s", gotURL)
	}
	tsStr := u.Query().Get("timestamp")
	if ts, err := strconv.ParseInt(tsStr, 10, 64); err != nil || time.Now().UnixMilli()-ts > 60_000 {
		t.Fatalf("timestamp param invalid: %s", gotURL)
	}
	sign := u.Query().Get("sign")
	// 钉钉验签：base64(hmac_sha256(secret, "<ts>\n<secret>"))。
	mac := hmac.New(sha256.New, []byte(cfg.Secret))
	mac.Write([]byte(tsStr + "\n" + cfg.Secret))
	want := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	if sign != url.QueryEscape(want) && sign != want {
		t.Fatalf("dingtalk sign mismatch: got %q want %q", sign, want)
	}
	md := payload["markdown"].(map[string]any)
	title := md["title"].(string)
	text := md["text"].(string)
	if !strings.Contains(title, "ManualRequired") {
		t.Fatalf("title = %s", title)
	}
	if !strings.Contains(text, "runbook_path:") {
		t.Fatalf("text missing runbook: %s", text)
	}
}

func TestWecomChannelSendsMarkdown(t *testing.T) {
	var mu sync.Mutex
	var payload map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		payload = map[string]any{}
		_ = json.Unmarshal(raw, &payload)
		mu.Unlock()
		_, _ = w.Write([]byte(`{"errcode":0}`))
	}))
	defer srv.Close()

	ch := &wecomChannel{cfg: &WecomChannelConfig{Enabled: true, WebhookURL: srv.URL}, timeout: 2 * time.Second}
	if err := ch.Send(context.Background(), sampleSentAlert(t)); err != nil {
		t.Fatalf("send: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if payload["msgtype"] != "markdown" {
		t.Fatalf("msgtype = %v", payload["msgtype"])
	}
	content := payload["markdown"].(map[string]any)["content"].(string)
	if !strings.Contains(content, "P0_CRITICAL") || !strings.Contains(content, "runbook_path") {
		t.Fatalf("content: %s", content)
	}
}

func TestBuildChannelsOrderAndFilter(t *testing.T) {
	cfg := &ChannelsConfig{
		Feishu:   &FeishuChannelConfig{Enabled: true, WebhookURL: "http://x"},
		DingTalk: &DingtalkChannelConfig{Enabled: false},
		Wecom:    &WecomChannelConfig{Enabled: true, WebhookURL: "http://y"},
		SMTP:     &SMTPChannelConfig{Enabled: false},
	}
	chs := BuildChannels(cfg, time.Second)
	if len(chs) != 2 || chs[0].Name() != "feishu" || chs[1].Name() != "wecom" {
		t.Fatalf("channels = %v", chs)
	}
}

// fakeSMTPServer 脚本化 SMTP 服务（无 STARTTLS，明文 AUTH PLAIN）。
type fakeSMTPServer struct {
	ln       net.Listener
	mu       sync.Mutex
	lastMail string
	lastRCTP []string
	lastData string
	authSeen string
}

func newFakeSMTPServer(t *testing.T) *fakeSMTPServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &fakeSMTPServer{ln: ln}
	go s.serve()
	t.Cleanup(func() { ln.Close() })
	return s
}

func (s *fakeSMTPServer) addr() string { return s.ln.Addr().String() }

func (s *fakeSMTPServer) serve() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.handle(conn)
	}
}

func (s *fakeSMTPServer) handle(conn net.Conn) {
	defer conn.Close()
	r := bufio.NewReader(conn)
	write := func(line string) { _, _ = conn.Write([]byte(line + "\r\n")) }
	write("220 fake.test ESMTP")
	var mailFrom, data string
	var rcpts []string
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		upper := strings.ToUpper(line)
		switch {
		case strings.HasPrefix(upper, "EHLO"), strings.HasPrefix(upper, "HELO"):
			write("250-fake.test")
			write("250 AUTH PLAIN")
		case strings.HasPrefix(upper, "AUTH PLAIN"):
			s.mu.Lock()
			s.authSeen = line
			s.mu.Unlock()
			write("235 auth ok")
		case strings.HasPrefix(upper, "MAIL FROM:"):
			mailFrom = strings.TrimPrefix(upper, "MAIL FROM:")
			mailFrom = strings.Trim(mailFrom, " <>")
			write("250 ok")
		case strings.HasPrefix(upper, "RCPT TO:"):
			rcpt := strings.TrimPrefix(upper, "RCPT TO:")
			rcpt = strings.Trim(rcpt, " <>")
			rcpts = append(rcpts, rcpt)
			write("250 ok")
		case upper == "DATA":
			write("354 go ahead")
			var b bytes.Buffer
			for {
				dl, err := r.ReadString('\n')
				if err != nil {
					return
				}
				b.WriteString(dl)
				if strings.TrimRight(dl, "\r\n") == "." {
					break
				}
			}
			data = b.String()
			write("250 queued")
		case upper == "QUIT":
			write("221 bye")
			s.mu.Lock()
			s.lastMail = mailFrom
			s.lastRCTP = rcpts
			s.lastData = data
			s.mu.Unlock()
			return
		default:
			write("500 unknown")
		}
	}
}

func mustAtoi(t *testing.T, s string) int {
	t.Helper()
	n, err := strconv.Atoi(s)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestSMTPChannelDeliversMail(t *testing.T) {
	srv := newFakeSMTPServer(t)
	host, portStr, _ := strings.Cut(srv.addr(), ":")
	noTLS := false
	cfg := &SMTPChannelConfig{
		Enabled:  true,
		Host:     host,
		Port:     mustAtoi(t, portStr),
		Username: "alerts@example.com",
		Password: "mail-pass",
		From:     "shipmate-alerts@example.com",
		To:       []string{"maintainer@example.com", "oncall@example.com"},
		StartTLS: &noTLS,
	}
	ch := &smtpChannel{cfg: cfg, timeout: 5 * time.Second}
	if err := ch.Send(context.Background(), sampleSentAlert(t)); err != nil {
		t.Fatalf("smtp send: %v", err)
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if srv.lastMail != "SHIPMATE-ALERTS@EXAMPLE.COM" {
		t.Fatalf("mail from = %q", srv.lastMail)
	}
	if len(srv.lastRCTP) != 2 || srv.lastRCTP[0] != "MAINTAINER@EXAMPLE.COM" {
		t.Fatalf("rcpts = %v", srv.lastRCTP)
	}
	if !strings.Contains(srv.lastData, "Subject:") || !strings.Contains(srv.lastData, "ManualRequired") {
		t.Fatalf("mail body missing alert: %s", srv.lastData)
	}
	if !strings.Contains(srv.lastData, "runbook_path: student-ops/runbooks/ManualRequired.md") {
		t.Fatalf("mail missing runbook: %s", srv.lastData)
	}
	if !strings.Contains(srv.authSeen, "AUTH PLAIN") {
		t.Fatal("smtp auth not exercised")
	}
}

func TestAlertDeliveryIndependentOfAgentEngine(t *testing.T) {
	// DEP07 / F09 回归：AgentEngine 端点全部离线也不影响独立告警送达。
	chOK := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"errcode":0}`))
	}))
	defer chOK.Close()

	deadEngine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	deadEngine.Close() // 立即关闭：连接拒绝

	cfg := testConfig(t)
	cfg.AgentEngine.Endpoint = deadEngine.URL
	cfg.Channels.Wecom = &WecomChannelConfig{Enabled: true, WebhookURL: chOK.URL}
	if err := cfg.RequireChannels(); err != nil {
		t.Fatal(err)
	}
	alerter, err := NewAlerter(cfg, discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	wake := NewWakeClient(&cfg.AgentEngine)
	_ = wake.Wake(context.Background(), WakeRequest{SessionID: "x"}) // 必然失败，但仅影响唤醒而非告警
	status, err := alerter.Dispatch(context.Background(), sampleSentAlert(t))
	if err != nil || status != "sent" {
		t.Fatalf("alert delivery must work with agent engine down: status=%s err=%v", status, err)
	}
}
