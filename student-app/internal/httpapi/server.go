// Package httpapi 实现业务 HTTP 服务契约：
//
//   - GET  /livez            纯内存 200，绝不触碰数据库（防 DB 抖动引发重启风暴）；
//   - GET  /readyz           draining==false 且 db.PingContext(1s) 通过（1s 结果缓存）；
//   - GET  /version          返回编译期注入身份，不回显环境变量；
//   - GET/POST /api/v1/tasks 业务读写（Deployer 切流后经外部入口验证）；
//   - POST /internal/smoke   单事务 INSERT->SELECT->DELETE 探针闭环（公网由 Caddy 拦 403）。
//
// SIGTERM 契约：立即 draining=true → 保留 3s 摘流窗口 → Shutdown(22s) 排空 → 返回。
package httpapi

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/shipmate-demo/student-app/internal/version"
)

// Pinger 是服务对数据库的最小依赖（由 *pgxpool.Pool 实现于运行态，测试态可注入桩）。
type Pinger interface {
	Ping(ctx context.Context) error
}

// readinessCache 实现 /readyz 的 1s 结果缓存，防止高频探活打爆数据库。
type readinessCache struct {
	mu   sync.Mutex
	at   time.Time
	ok   bool
	text string
	ttl  time.Duration
}

func (c *readinessCache) get(now time.Time) (ok bool, text string, fresh bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if now.Sub(c.at) < c.ttl {
		return c.ok, c.text, true
	}
	return false, "", false
}

func (c *readinessCache) set(now time.Time, ok bool, text string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at, c.ok, c.text = now, ok, text
}

// Server 承载全部路由与运行态。
type Server struct {
	pinger   Pinger
	draining atomic.Bool
	ready    readinessCache
	readyTTL time.Duration
	pingTO   time.Duration
	log      *slog.Logger
	store    Store
	handler  http.Handler
}

// New 构造服务。
func New(pinger Pinger, store Store, log *slog.Logger) *Server {
	s := &Server{
		pinger:   pinger,
		store:    store,
		log:      log,
		readyTTL: 1 * time.Second,
		pingTO:   1 * time.Second,
	}
	s.ready.ttl = s.readyTTL // 结果缓存 TTL 与就绪探针 1s 契约一致
	mux := http.NewServeMux()

	mux.HandleFunc("GET /livez", s.handleLivez)
	mux.HandleFunc("GET /readyz", s.handleReadyz)
	mux.HandleFunc("GET /version", s.handleVersion)
	mux.HandleFunc("POST /internal/smoke", s.handleInternalSmoke)

	mux.HandleFunc("POST /api/v1/tasks", s.handleCreateTask)
	mux.HandleFunc("GET /api/v1/tasks", s.handleListTasks)
	mux.HandleFunc("GET /api/v1/tasks/{id}", s.handleGetTask)
	mux.HandleFunc("PATCH /api/v1/tasks/{id}", s.handleUpdateTask)
	mux.HandleFunc("DELETE /api/v1/tasks/{id}", s.handleDeleteTask)

	s.handler = mux
	return s
}

// Handler 返回根路由处理链。
func (s *Server) Handler() http.Handler { return s }

// ServeHTTP 供 Handler() 直接以 mux 语义路由（不追加任何全局中间件，保持契约可预测）。
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	s.handler.ServeHTTP(w, r)
}

// SetDraining 置入摘流态：/readyz 立即 503（幂等）。
func (s *Server) SetDraining() {
	if !s.draining.Swap(true) {
		s.log.Info("draining set", "readyz_status", 503)
	}
}

// Draining 报告当前摘流态。
func (s *Server) Draining() bool { return s.draining.Load() }

func (s *Server) handleLivez(w http.ResponseWriter, _ *http.Request) {
	// 纯内存响应：无论数据库状态如何一律 200。
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	if s.Draining() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "draining"})
		return
	}
	now := time.Now()
	if ok, text, fresh := s.ready.get(now); fresh {
		if ok {
			writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
		} else {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unavailable", "detail": text})
		}
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.pingTO)
	err := s.pinger.Ping(ctx)
	cancel()
	if err != nil {
		s.ready.set(now, false, errText(err))
		s.log.Warn("readyz ping failed", "error_text", errText(err))
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unavailable"})
		return
	}
	s.ready.set(now, true, "")
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleVersion(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, version.Current())
}

func (s *Server) handleInternalSmoke(w http.ResponseWriter, r *http.Request) {
	probeID, err := newProbeID()
	if err != nil {
		s.log.Error("probe id generation failed", "error_text", errText(err))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal"})
		return
	}
	if err := s.store.SmokeProbe(r.Context(), probeID); err != nil {
		s.log.Error("smoke probe failed", "error_text", errText(err))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "smoke_probe_failed"})
		return
	}
	s.log.Info("smoke probe ok", "probe_id", probeID)
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "probe_id": probeID})
}

// writeJSON 统一 JSON 输出；头部已发出后序列化/写入失败无补救意义，静默即可。
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	if len(msg) > 300 {
		msg = msg[:300] + "...(truncated)"
	}
	return msg
}

// GracefulShutdown 实现 SIGTERM 契约：
// draining=true（readyz 瞬变 503）→ 3s 摘流窗口 → Shutdown(22s) → 返回。
func (s *Server) GracefulShutdown(ctx context.Context, srv *http.Server, wait time.Duration) error {
	s.SetDraining()
	select {
	case <-ctx.Done():
		// 外部已取消（SIGKILL 前的强停），直接进入排空。
	case <-time.After(wait):
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 22*time.Second)
	defer cancel()
	return srv.Shutdown(shutdownCtx)
}
