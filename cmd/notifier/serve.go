package main

// serve.go — notifier 守护模式：
//   公网 Webhook 监听（验签/去重/匹配/串行唤醒）+ 本地受限控制面监听（POST /v1/alerts、
//   会话登记）+ 唤醒重试与告警补投循环。控制面仅绑定 127.0.0.1 或 Unix Socket，
//   绝不与公网 Webhook 监听复用端口。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

type serveBackend struct {
	cfg      *Config
	log      *slog.Logger
	dedup    *DedupStore
	sessions *SessionStore
	wake     *WakeClient
	queue    *WakeQueue
	locks    *SessionLocks
	alerter  *Alerter
}

// RunServe 启动守护进程，阻塞至父 ctx 取消（SIGINT/SIGTERM 由 main 层注入）。
func RunServe(parent context.Context, cfg *Config, log *slog.Logger) error {
	if err := cfg.RequireServe(); err != nil {
		return err
	}
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		return fmt.Errorf("create state dir: %w", err)
	}
	dedup, err := NewDedupStore(cfg.StateDir)
	if err != nil {
		return fmt.Errorf("dedup store: %w", err)
	}
	sessions, err := NewSessionStore(cfg.StateDir)
	if err != nil {
		return fmt.Errorf("session store: %w", err)
	}
	queue, err := NewWakeQueue(cfg.StateDir)
	if err != nil {
		return fmt.Errorf("wake queue: %w", err)
	}
	alerter, err := NewAlerter(cfg, log)
	if err != nil {
		return fmt.Errorf("alerter: %w", err)
	}
	b := &serveBackend{
		cfg:      cfg,
		log:      log,
		dedup:    dedup,
		sessions: sessions,
		wake:     NewWakeClient(&cfg.AgentEngine),
		queue:    queue,
		locks:    NewSessionLocks(),
		alerter:  alerter,
	}

	// 公网 Webhook 监听。
	whmux := http.NewServeMux()
	whmux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	hook := &WebhookHandler{
		secret:    []byte(cfg.Webhook.Secret),
		maxBody:   cfg.Webhook.MaxBodyBytes,
		dedup:     dedup,
		sessions:  sessions,
		wake:      b.wake,
		queue:     queue,
		locks:     b.locks,
		alerter:   alerter,
		engineCfg: &cfg.AgentEngine,
		probeCfg:  &cfg.Probe,
		log:       log,
		inlineCap: time.Duration(minInt(defaultInlineWakeCap, cfg.AgentEngine.TimeoutSeconds)) * time.Second,
	}
	whmux.Handle(cfg.Webhook.Path, hook)
	webhookSrv := &http.Server{
		Addr:              cfg.Webhook.Listen,
		Handler:           whmux,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
	}

	// 本地控制面监听（HTTP + 可选 Unix Socket，二者同 mux）。
	ctrlMux := http.NewServeMux()
	newAlertHandler := func(w http.ResponseWriter, r *http.Request) { b.handleAlertIntake(w, r) }
	ctrlMux.HandleFunc("POST /v1/alerts", newAlertHandler)
	ctrlMux.HandleFunc("POST /v1/sessions", b.handleSessionUpsert)
	ctrlMux.HandleFunc("POST /v1/sessions/close", b.handleSessionClose)
	ctrlMux.HandleFunc("GET /v1/sessions", b.handleSessionList)
	ctrlMux.HandleFunc("GET /v1/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	})
	ctrlSrv := &http.Server{
		Handler:           ctrlMux,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      120 * time.Second, // 告警同步派发可能吃满多通道重试预算
	}

	ctx := parent

	errCh := make(chan error, 3)
	go func() { errCh <- webhookSrv.ListenAndServe() }()
	log.Info("notifier serving webhook", "listen", cfg.Webhook.Listen, "path", cfg.Webhook.Path)

	ln, err := net.Listen("tcp", cfg.Control.Listen)
	if err != nil {
		webhookSrv.Close()
		return fmt.Errorf("control listen: %w", err)
	}
	go func() { errCh <- ctrlSrv.Serve(ln) }()
	log.Info("notifier serving control plane", "listen", cfg.Control.Listen)

	var unixLn net.Listener
	if cfg.Control.UnixSocket != "" {
		_ = os.Remove(cfg.Control.UnixSocket)
		uln, err := net.Listen("unix", cfg.Control.UnixSocket)
		if err != nil {
			webhookSrv.Close()
			ctrlSrv.Close()
			return fmt.Errorf("unix socket listen: %w", err)
		}
		if err := os.Chmod(cfg.Control.UnixSocket, 0o660); err != nil {
			uln.Close()
			return fmt.Errorf("unix socket chmod: %w", err)
		}
		unixLn = uln
		unixSrv := &http.Server{Handler: ctrlMux, ReadHeaderTimeout: 10 * time.Second}
		go func() { errCh <- unixSrv.Serve(uln) }()
		log.Info("notifier serving control plane", "unix_socket", cfg.Control.UnixSocket)
	}

	// 周期循环：唤醒补投、告警补投与常驻主机巡检（OPS02）。
	wakeTick := time.Duration(cfg.AgentEngine.RetryIntervalSec) * time.Second
	spoolTick := time.Duration(cfg.Delivery.SpoolIntervalSec) * time.Second
	go loopWith(ctx, wakeTick, log, "wake-queue", func() { processWakeQueue(ctx, b) })
	go loopWith(ctx, spoolTick, log, "spool-drain", func() {
		dctx, dcancel := context.WithTimeout(ctx, 5*time.Minute)
		defer dcancel()
		_, _, _ = b.alerter.DrainSpool(dctx)
	})
	if cfg.Probe.ProbeIntervalSec > 0 {
		probeTick := time.Duration(cfg.Probe.ProbeIntervalSec) * time.Second
		go loopWith(ctx, probeTick, log, "host-probe", func() {
			pctx, pcancel := context.WithTimeout(ctx, 2*time.Minute)
			defer pcancel()
			_, _ = ProbeOnce(pctx, cfg, b.alerter, Statfs)
		})
		log.Info("resident host probe enabled", "interval_seconds", cfg.Probe.ProbeIntervalSec)
	}

	// 启动即补投一次存量（崩溃恢复语义）。
	go func() {
		dctx, dcancel := context.WithTimeout(ctx, 5*time.Minute)
		defer dcancel()
		_, _, _ = b.alerter.DrainSpool(dctx)
		processWakeQueue(ctx, b)
	}()

	// 等待退出信号或任一监听异常退出。
	select {
	case <-ctx.Done():
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			_ = webhookSrv.Close()
			_ = ctrlSrv.Close()
			if unixLn != nil {
				_ = unixLn.Close()
			}
			return fmt.Errorf("listener failed: %w", err)
		}
	}
	log.Info("notifier shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = webhookSrv.Shutdown(shutdownCtx)
	_ = ctrlSrv.Shutdown(shutdownCtx)
	if unixLn != nil {
		_ = unixLn.Close()
		_ = os.Remove(cfg.Control.UnixSocket)
	}
	return nil
}

func loopWith(ctx context.Context, every time.Duration, log *slog.Logger, name string, fn func()) {
	if every <= 0 {
		every = 30 * time.Second
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			func() {
				defer func() {
					if r := recover(); r != nil {
						log.Error("loop panic recovered", "loop", name, "panic", fmt.Sprint(r))
					}
				}()
				fn()
			}()
		}
	}
}

// processWakeQueue 处理唤醒重试队列：按会话串行补投，预算耗尽转 dead 并发独立告警。
func processWakeQueue(ctx context.Context, b *serveBackend) (delivered, dropped, kept, dead int) {
	now := time.Now().Unix()
	var remain []WakeTask
	for _, t := range b.queue.Snapshot() {
		task := t
		if task.NextRetryUnix > now {
			remain = append(remain, task)
			kept++
			continue
		}
		sessMap, err := b.sessions.Snapshot()
		if err != nil {
			b.log.Error("wake queue: session snapshot failed", "error", err.Error())
			remain = append(remain, task)
			kept++
			continue
		}
		sess, ok := sessMap[task.Request.SessionID]
		if !ok || sess.Status != SessionStatusActive {
			b.log.Info("wake task dropped: session closed or missing", "session_id", task.Request.SessionID, "run_id", task.Request.Event.RunID)
			dropped++
			continue
		}
		unlock := b.locks.Lock(sess.SessionID)
		wctx, wcancel := context.WithTimeout(ctx, time.Duration(b.cfg.AgentEngine.TimeoutSeconds)*time.Second)
		err = b.wake.Wake(wctx, task.Request)
		wcancel()
		unlock()
		if err == nil {
			_ = b.sessions.MarkWoke(sess.SessionID)
			b.log.Info("deferred wake delivered", "session_id", sess.SessionID, "run_id", task.Request.Event.RunID, "attempts", task.Attempts+1)
			delivered++
			continue
		}
		task.Attempts++
		task.LastError = RedactText(err.Error())
		if task.Attempts >= b.cfg.AgentEngine.MaxWakeRetries {
			b.log.Error("wake retry budget exhausted", "session_id", sess.SessionID, "run_id", task.Request.Event.RunID, "attempts", task.Attempts, "error", task.LastError)
			if dErr := b.queue.AppendDead(task, "max_wake_retries_exceeded"); dErr != nil {
				b.log.Error("wake dead-letter append failed", "error", dErr.Error())
			}
			b.dispatchWakeExhausted(sess, task)
			dead++
			continue
		}
		task.NextRetryUnix = now + int64(b.cfg.AgentEngine.RetryIntervalSec)
		remain = append(remain, task)
		kept++
	}
	if err := b.queue.Set(remain); err != nil {
		b.log.Error("wake queue persist failed", "error", err.Error())
	}
	return delivered, dropped, kept, dead
}

func (s *serveBackend) dispatchWakeExhausted(sess SessionState, t WakeTask) {
	alert, err := NewAlert(AlertIntake{
		AppID:       s.cfg.Probe.AppID,
		Environment: s.cfg.Probe.Environment,
		ErrCode:     ErrWakeDeliveryFailed,
		Summary: fmt.Sprintf("CI failure wake undeliverable: cause=max_wake_retries_exceeded session=%s run_id=%d head_sha=%s attempts=%d",
			sess.SessionID, t.Request.Event.RunID, t.Request.Event.HeadSHA, t.Attempts),
	})
	if err != nil {
		s.log.Error("wake-exhausted alert build failed", "error", err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := s.alerter.Dispatch(ctx, alert); err != nil {
		s.log.Error("wake-exhausted alert dispatch failed", "error", err.Error())
	}
}

// ---- 本地控制面处理器 ----

func writeControlJSON(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}

// handleAlertIntake POST /v1/alerts：严格解码 → 标准化告警 → 同步 failover 派发（超限落盘）。
func (b *serveBackend) handleAlertIntake(w http.ResponseWriter, r *http.Request) {
	var in AlertIntake
	if err := DecodeStrictLimited(r.Body, maxAlertBodyBytes, &in); err != nil {
		if errors.Is(err, ErrPayloadTooLarge) {
			writeControlJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "body_too_large"})
			return
		}
		b.log.Warn("alert intake rejected", "remote", r.RemoteAddr, "error", RedactText(err.Error()))
		writeControlJSON(w, http.StatusBadRequest, map[string]string{"error": "ERR_SCHEMA_STRICT"})
		return
	}
	alert, err := NewAlert(in)
	if err != nil {
		b.log.Warn("alert intake invalid", "remote", r.RemoteAddr, "error", RedactText(err.Error()))
		writeControlJSON(w, http.StatusBadRequest, map[string]string{"error": "ERR_ALERT_SCHEMA"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	status, err := b.alerter.Dispatch(ctx, alert)
	if err != nil {
		b.log.Error("alert dispatch failed", "alert_id", alert.ID(), "error", err.Error())
		writeControlJSON(w, http.StatusServiceUnavailable, map[string]string{"error": ErrAlertSpoolFailed})
		return
	}
	b.log.Info("alert accepted", "alert_id", alert.ID(), "err_code", alert.ErrCode, "delivery", status)
	writeControlJSON(w, http.StatusOK, map[string]string{"status": status, "alert_id": alert.ID(), "err_code": alert.ErrCode})
}

// handleSessionUpsert POST /v1/sessions：agent-engine 编排器在 proposal.submit 后登记/推进会话。
func (b *serveBackend) handleSessionUpsert(w http.ResponseWriter, r *http.Request) {
	var in SessionRegUpsert
	if err := DecodeStrictLimited(r.Body, maxAlertBodyBytes, &in); err != nil {
		b.log.Warn("session upsert rejected", "error", RedactText(err.Error()))
		writeControlJSON(w, http.StatusBadRequest, map[string]string{"error": "ERR_SCHEMA_STRICT"})
		return
	}
	sess, status, err := b.sessions.Upsert(in)
	if err != nil {
		b.log.Warn("session upsert rejected", "session_id", in.SessionID, "error", RedactText(err.Error()))
		writeControlJSON(w, http.StatusBadRequest, map[string]string{"error": sessionErrToken(err.Error())})
		return
	}
	b.log.Info("session registered", "session_id", sess.SessionID, "status", status, "head_sha", sess.HeadSHA, "pr_number", sess.PRNumber)
	writeControlJSON(w, http.StatusOK, map[string]any{"status": status, "session_id": sess.SessionID, "head_sha": sess.HeadSHA})
}

func (b *serveBackend) handleSessionClose(w http.ResponseWriter, r *http.Request) {
	var in struct {
		SessionID string `json:"session_id"`
	}
	if err := DecodeStrictLimited(r.Body, 1<<16, &in); err != nil || in.SessionID == "" {
		writeControlJSON(w, http.StatusBadRequest, map[string]string{"error": "ERR_SCHEMA_STRICT"})
		return
	}
	if err := b.sessions.Close(in.SessionID); err != nil {
		b.log.Warn("session close failed", "session_id", in.SessionID, "error", err.Error())
		writeControlJSON(w, http.StatusNotFound, map[string]string{"error": "unknown_session"})
		return
	}
	b.log.Info("session closed", "session_id", in.SessionID)
	writeControlJSON(w, http.StatusOK, map[string]string{"status": "closed", "session_id": in.SessionID})
}

func (b *serveBackend) handleSessionList(w http.ResponseWriter, r *http.Request) {
	sessions, err := b.sessions.Snapshot()
	if err != nil {
		writeControlJSON(w, http.StatusInternalServerError, map[string]string{"error": "sessions_unavailable"})
		return
	}
	for id, s := range sessions {
		s.HeadHistory = nil // 历史仅供防回拨，不外泄
		sessions[id] = s
	}
	writeControlJSON(w, http.StatusOK, map[string]any{"sessions": sessions})
}

// sessionErrToken 将会话操作错误映射为稳定错误码（保留 Fail-Closed 明确性）。
func sessionErrToken(msg string) string {
	for _, token := range []string{ErrSessionClosed, ErrSessionHeadRewind} {
		if strings.Contains(msg, token) {
			return token
		}
	}
	return "invalid_session"
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
