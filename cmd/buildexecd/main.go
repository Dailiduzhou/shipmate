// Command buildexecd 是独立无特权构建守护端：在 unix 域套接字上提供
// 快照上传、sandbox.build 作业提交/查询/取消，并维护冻结快照库与孤儿回收。
//
// 信任面：套接字目录 0700、socket 0600；会话身份由受信调度器预置在
// sessions 文件（{session_id: token}）中，请求必须携带
// `Authorization: Bearer <token>`，请求体（mcp.sandbox.build）无任何可覆盖
// 会话的字段。审计先于副作用：账本不可用即 503，绝不降级放行。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Dailiduzhou/shipmate/internal/audit"
	"github.com/Dailiduzhou/shipmate/internal/builder"
	"github.com/Dailiduzhou/shipmate/internal/sandbox"
	"github.com/Dailiduzhou/shipmate/internal/schema"
)

const (
	actionBuild      = "sandbox.build"
	maxSnapshotBytes = 64 << 20
	maxRequestBytes  = 1 << 20
)

type config struct {
	socketPath             string
	socketGroup            int
	stateDir               string
	auditDir               string
	sessionsFile           string
	presetName             string
	presetMode             string
	smokePath              string
	preset                 builder.Preset
	jobDeadline            time.Duration
	reapInterval           time.Duration
	snapshotTTL            time.Duration
	buildkitBinary         string
	buildctlBinary         string
	dockerBinary           string
	sandbox                sandboxConfig
	egressListen           string
	egressAllowedHosts     hostListFlag
	egressMaxResponseBytes int64
	egressTimeout          time.Duration
	predownloads           predownloadFlag
	predownloadFiles       hostListFlag
	ociImageFiles          hostListFlag
	ociImages              []builder.OCIImageSpec
}

// fillDefaults 只补工程常量（二进制路径与超时），信任面字段一律不给默认值。
func (c *config) fillDefaults() {
	if c.presetMode == "" {
		c.presetMode = "postgres"
	}
	if c.buildkitBinary == "" {
		c.buildkitBinary = "buildkitd"
	}
	if c.buildctlBinary == "" {
		c.buildctlBinary = "buildctl"
	}
	if c.dockerBinary == "" {
		c.dockerBinary = "docker"
	}
	if c.jobDeadline <= 0 {
		c.jobDeadline = 30 * time.Minute
	}
	if c.snapshotTTL <= 0 {
		c.snapshotTTL = 24 * time.Hour
	}
	if c.preset.ReadyTimeout <= 0 {
		c.preset.ReadyTimeout = 90 * time.Second
	}
	if c.preset.GracePeriod <= 0 {
		c.preset.GracePeriod = 45 * time.Second
	}
	c.sandbox.fillDefaults()
	if c.egressMaxResponseBytes <= 0 {
		c.egressMaxResponseBytes = 64 << 20
	}
}

func (c config) validate() error {
	switch {
	case c.socketPath == "":
		return errors.New("socket path is required")
	case c.stateDir == "":
		return errors.New("state dir is required")
	case c.auditDir == "":
		return errors.New("audit dir is required")
	case c.sessionsFile == "":
		return errors.New("sessions file is required")
	case c.presetName == "":
		return errors.New("preset name is required")
	case c.presetMode != "postgres" && c.presetMode != "stateless":
		return errors.New("preset-mode must be postgres or stateless")
	case c.reapInterval <= 0:
		return errors.New("reap interval must be positive")
	}
	if err := c.sandbox.validate(); err != nil {
		return err
	}
	return c.validateEgress()
}

func loadConfig(args []string) (config, error) {
	var cfg config
	// Flag.Var 会在出现 -sandbox-template / -kci-template 时直接写入 map，必须先实体化。
	cfg.sandbox.Templates = sandboxTemplateFlag{}
	cfg.sandbox.KCITemplates = kciTemplateFlag{}
	fs := flag.NewFlagSet("buildexecd", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}
	fs.StringVar(&cfg.socketPath, "socket", "/run/shipmate/buildexecd.sock", "unix socket path")
	fs.IntVar(&cfg.socketGroup, "socket-group", 0, "gid granted access to the unix socket (0660); 0 keeps 0600")
	fs.StringVar(&cfg.stateDir, "state", "/var/lib/shipmate-buildexecd", "state dir (snapshots/jobs)")
	fs.StringVar(&cfg.auditDir, "audit", "/var/lib/shipmate-buildexecd/audit", "audit chain dir")
	fs.StringVar(&cfg.sessionsFile, "sessions", "", "JSON file {session_id: token} provisioned by the scheduler")
	fs.StringVar(&cfg.presetName, "preset", "student-app", "build preset name")
	fs.StringVar(&cfg.presetMode, "preset-mode", "postgres", "contract checks (postgres|stateless)")
	fs.StringVar(&cfg.smokePath, "smoke-path", "", "POST path (default /internal/smoke for postgres, skipped for stateless)")
	fs.StringVar(&cfg.preset.PostgresRef, "postgres-ref", "", "digest-pinned postgres image for the contract DB")
	fs.StringVar(&cfg.preset.MigrationsSHA256, "migrations-sha256", "", "migrations tree sha256 baked into the image")
	fs.IntVar(&cfg.preset.MigrationsTargetVersion, "migrations-target", 0, "migrations target version")
	fs.IntVar(&cfg.preset.AppPort, "app-port", 8080, "application listen port inside the container")
	fs.DurationVar(&cfg.jobDeadline, "job-deadline", 30*time.Minute, "per-job wall clock deadline")
	fs.DurationVar(&cfg.reapInterval, "reap-interval", time.Minute, "orphan reap interval")
	fs.DurationVar(&cfg.snapshotTTL, "snapshot-retention", 24*time.Hour, "snapshot store retention before reaping unreferenced archives")
	fs.StringVar(&cfg.buildkitBinary, "buildkitd", "buildkitd", "buildkitd binary")
	fs.StringVar(&cfg.buildctlBinary, "buildctl", "buildctl", "buildctl binary")
	fs.StringVar(&cfg.dockerBinary, "docker", "docker", "docker binary")
	fs.StringVar(&cfg.sandbox.Backend, "sandbox-backend", "local", "sandbox backend (local|kci)")
	fs.StringVar(&cfg.sandbox.RootDir, "sandbox-root", "", "sandbox provider root dir")
	fs.Var(&cfg.sandbox.Templates, "sandbox-template", "sandbox template name=src1,src2 (repeatable)")
	fs.IntVar(&cfg.sandbox.MaxInstances, "sandbox-max-instances", 8, "max concurrent sandbox instances")
	fs.DurationVar(&cfg.sandbox.DefaultTTL, "sandbox-ttl", 4*time.Hour, "idle sandbox instance TTL")
	fs.StringVar(&cfg.sandbox.KCIBaseURL, "kci-base-url", "", "KCI control-plane base URL (kci backend)")
	fs.StringVar(&cfg.sandbox.KCITokenFile, "kci-token-file", "", "0400 file holding the KCI API token (kci backend)")
	fs.Var(&cfg.sandbox.KCITemplates, "kci-template", "kci template name=allowed1,allowed2 (repeatable)")
	fs.StringVar(&cfg.sandbox.KCIEgressPolicy, "kci-egress-policy", sandbox.EgressDenied, "KCI egress policy (denied|allowed-by-design)")
	fs.StringVar(&cfg.sandbox.KCISandboxHome, "kci-sandbox-home", "/home/user", "remote workdir root inside kci sandbox (default /home/user)")
	fs.IntVar(&cfg.sandbox.KCISandboxUID, "kci-sandbox-uid", 1000, "remote execution uid inside kci sandbox (default 1000)")
	fs.IntVar(&cfg.sandbox.KCIPrewarm, "kci-prewarm", 0, "prewarm pool size at startup (kci backend)")
	fs.StringVar(&cfg.egressListen, "egress-listen", "", "loopback host:port for the restricted predownload proxy")
	fs.Var(&cfg.egressAllowedHosts, "egress-allow-host", "allowed package source hostname (repeatable)")
	// 宿主内存仅 ~1.9G，256MiB 单响应风险过大；64MiB 为受限内存宿主默认。
	fs.Int64Var(&cfg.egressMaxResponseBytes, "egress-max-response-bytes", 64<<20, "maximum proxied response size")
	fs.DurationVar(&cfg.egressTimeout, "egress-timeout", 5*time.Minute, "timeout for each upstream predownload request")
	fs.Var(&cfg.predownloadFiles, "predownload-file", "predownload JSON spec path (repeatable)")
	fs.Var(&cfg.ociImageFiles, "oci-image", "OCI image JSON spec path (repeatable)")
	if err := fs.Parse(args); err != nil {
		return config{}, errors.New("invalid command line arguments")
	}
	if len(cfg.egressAllowedHosts) > 0 {
		cfg.sandbox.EgressAllowHosts = append([]string(nil), cfg.egressAllowedHosts...)
		cfg.sandbox.EgressMaxResponseBytes = cfg.egressMaxResponseBytes
	}
	cfg.preset.Name = cfg.presetName
	cfg.preset.Platform = "linux/amd64"
	cfg.preset.SmokePath = cfg.smokePath
	cfg.preset.Stateless = cfg.presetMode == "stateless"
	if cfg.preset.Stateless {
		if cfg.preset.PostgresRef != "" || cfg.preset.MigrationsSHA256 != "" || cfg.preset.MigrationsTargetVersion != 0 {
			return config{}, errors.New("stateless preset does not accept postgres or migration flags")
		}
	} else {
		cfg.preset.ServeArgs = []string{"/app/app", "serve"}
		cfg.preset.MigrateArgs = []string{
			"/app/app", "migrate",
			"--migrations-dir=/app/migrations",
			"--target-version={{TARGET_VERSION}}",
			"--expected-tree-sha256={{TREE_SHA256}}",
			"--release-id={{RELEASE_ID}}",
		}
		cfg.preset.ConfigYAML = `db:
  host: {{PG_HOST}}
  port: 5432
  name: {{DB_NAME}}
  sslmode: disable
  serve_user: app_rw
  migrate_user: app_migrator
`
	}
	cfg.preset.VersionFields = []string{"app_id", "source_sha", "build_id"}
	cfg.preset.ReadyTimeout = 90 * time.Second
	cfg.preset.GracePeriod = 45 * time.Second
	for _, path := range cfg.ociImageFiles {
		spec, err := loadOCIImageSpec(path)
		if err != nil {
			return config{}, err
		}
		cfg.ociImages = append(cfg.ociImages, spec)
	}
	for _, path := range cfg.predownloadFiles {
		artifacts, err := loadPredownloadFile(path)
		if err != nil {
			return config{}, err
		}
		cfg.predownloads = append(cfg.predownloads, artifacts...)
	}
	return cfg, nil
}

func main() {
	// 本地隔离后端以 os.Executable() 复跑 `self __sbx-child <cfg|__probe__>`
	// 进入命名空间/chroot 进程体；必须在 flag 解析之前分发，否则 Linux 上
	// 平台探测与每次 Exec 都会因未知子命令失败。
	if len(os.Args) > 2 && os.Args[1] == "__sbx-child" {
		os.Exit(sandbox.RunChildMode(os.Args[2]))
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	cfg, err := loadConfig(os.Args[1:])
	if err != nil {
		fmt.Fprintf(os.Stderr, "buildexecd: %v\n", err)
		os.Exit(2)
	}
	if err := cfg.validate(); err != nil {
		fmt.Fprintf(os.Stderr, "buildexecd: missing configuration: %v\n", err)
		os.Exit(2)
	}
	srv, err := newServer(cfg, logger)
	if err != nil {
		logger.Error("buildexecd start failed", "error", err)
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := srv.Serve(ctx); err != nil {
		logger.Error("buildexecd terminated", "error", err)
		os.Exit(1)
	}
}

type server struct {
	cfg             config
	log             *slog.Logger
	store           *sandbox.SnapshotStore
	ex              builder.BuildExecutor
	sb              *sandboxPlane
	ledger          *audit.Ledger
	tokens          map[string]string // token -> session_id
	snapshotLimits  sandbox.ArchiveLimits
	egressAddr      string
	egressTransport http.RoundTripper
	egressAllowHTTP bool
}

func newServer(cfg config, log *slog.Logger) (*server, error) {
	cfg.fillDefaults()
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	tokens, err := loadSessions(cfg.sessionsFile)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cfg.stateDir, 0o700); err != nil {
		return nil, err
	}
	snapLimits := sandbox.DefaultArchiveLimits()
	store, err := sandbox.NewSnapshotStore(filepath.Join(cfg.stateDir, "snapshots"), snapLimits)
	if err != nil {
		return nil, err
	}
	payload := audit.PayloadSchema{
		actionBuild: {
			"snapshot_id": {Kind: audit.FieldDigest},
			"preset":      {Kind: audit.FieldEnum, Values: []string{cfg.presetName}},
		},
		// 沙箱面只记录动作名与对象标识；argv/stdout/文件路径与内容绝不入链。
		actionSandboxCreate:   {},
		actionSandboxRead:     {},
		actionSandboxWrite:    {},
		actionSandboxExec:     {},
		actionSandboxSnapshot: {},
		actionSandboxDestroy:  {},
	}
	ledger, err := audit.Open(audit.Options{
		ChainPath:     filepath.Join(cfg.auditDir, "audit.jsonl"),
		PayloadSchema: payload,
	})
	if err != nil {
		return nil, err
	}
	exCfg, err := builderExecutorConfig(cfg, store)
	if err != nil {
		ledger.Close()
		return nil, err
	}
	ex, err := builder.NewExecutor(exCfg)
	if err != nil {
		ledger.Close()
		return nil, err
	}
	sb, err := newSandboxPlane(cfg.sandbox, store, ledger, tokens)
	if err != nil {
		ledger.Close()
		return nil, err
	}
	if cfg.sandbox.Backend == "kci" {
		log.Info("sandbox backend kci: no local idle reap; instance recycling is owned by the platform TTL")
	}
	return &server{cfg: cfg, log: log, store: store, ex: ex, sb: sb, ledger: ledger, tokens: tokens, snapshotLimits: snapLimits}, nil
}

// loadSessions 读取受信调度器预置的 {session_id: token} 映射。
// applySocketAccess 设置套接字访问权限：默认仅 buildexecd 自身（0600）；给出大于 0 的属组时为 0660，
// 使以该组运行的其他受信进程（Agent 运行时容器）也能连接。
func applySocketAccess(path string, gid int) error {
	mode := os.FileMode(0o600)
	if gid > 0 {
		mode = os.FileMode(0o660)
	}
	if err := os.Chmod(path, mode); err != nil {
		return fmt.Errorf("chmod socket: %w", err)
	}
	if gid > 0 {
		if err := os.Chown(path, -1, gid); err != nil {
			return fmt.Errorf("chown socket group: %w", err)
		}
	}
	return nil
}

func loadSessions(path string) (map[string]string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read sessions file: %w", err)
	}
	var pairs map[string]string
	if err := json.Unmarshal(raw, &pairs); err != nil {
		return nil, fmt.Errorf("parse sessions file: %w", err)
	}
	out := make(map[string]string, len(pairs))
	for sessionID, token := range pairs {
		if sessionID == "" || token == "" {
			return nil, errors.New("sessions file must not contain empty session id or token")
		}
		if len(token) < 16 {
			return nil, errors.New("session token must be at least 16 characters")
		}
		out[token] = sessionID
	}
	if len(out) == 0 {
		return nil, errors.New("sessions file is empty: no session may be served")
	}
	return out, nil
}

func (s *server) Serve(ctx context.Context) error {
	dir := filepath.Dir(s.cfg.socketPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create socket dir: %w", err)
	}
	_ = os.Remove(s.cfg.socketPath)
	ln, err := net.Listen("unix", s.cfg.socketPath)
	if err != nil {
		return fmt.Errorf("listen unix: %w", err)
	}
	if err := applySocketAccess(s.cfg.socketPath, s.cfg.socketGroup); err != nil {
		ln.Close()
		return err
	}
	stopEgress, err := s.startEgress(ctx)
	if err != nil {
		_ = ln.Close()
		return err
	}
	defer stopEgress()
	srv := &http.Server{
		Handler:           s.routes(),
		ReadHeaderTimeout: 10 * time.Second,
		ErrorLog:          slog.NewLogLogger(s.log.Handler(), slog.LevelWarn),
	}
	reapCtx, stopReap := context.WithCancel(ctx)
	defer stopReap()
	go s.reapLoop(reapCtx)

	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()
	select {
	case err := <-serveErr:
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
	_ = os.Remove(s.cfg.socketPath)
	if err := s.ledger.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
		return err
	}
	return nil
}

func (s *server) reapLoop(ctx context.Context) {
	// 启动孤儿回收：先于任何周期 tick 清理沙箱与构建面的崩溃遗留。
	s.sandboxReap(ctx)
	s.builderReap(ctx)
	s.snapshotReap()
	ticker := time.NewTicker(s.cfg.reapInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.sandboxReap(ctx)
			s.builderReap(ctx)
			s.snapshotReap()
		}
	}
}

// snapshotReap 回收超过保留期且不被有效会话引用的冻结快照。
func (s *server) snapshotReap() {
	if s.cfg.snapshotTTL <= 0 {
		return
	}
	reaped, err := s.store.ReapOlderThan(time.Now().Add(-s.cfg.snapshotTTL))
	if err != nil {
		s.log.Warn("snapshot retention reap failed", "error", err)
		return
	}
	if len(reaped) > 0 {
		s.log.Info("snapshot retention reap", "reaped", len(reaped))
	}
}

func (s *server) builderReap(ctx context.Context) {
	out, err := s.ex.Reconcile(ctx)
	if err != nil {
		s.log.Warn("builder reconcile failed", "error", err)
		return
	}
	if len(out.RemovedJobDirs)+len(out.RemovedContainers)+len(out.RemovedNetworks) > 0 || len(out.Failures) > 0 {
		s.log.Info("builder reap", "dirs", len(out.RemovedJobDirs),
			"containers", len(out.RemovedContainers), "networks", len(out.RemovedNetworks),
			"failures", len(out.Failures))
	}
}

func (s *server) sandboxReap(ctx context.Context) {
	rep, err := s.sb.reconcile(ctx)
	if err != nil {
		s.log.Warn("sandbox reconcile failed", "error", err)
		return
	}
	idle, ierr := s.sb.reapIdle(time.Now())
	if ierr != nil {
		s.log.Warn("sandbox idle reap failed", "error", ierr)
	}
	destroyed := append(append([]string{}, rep.DestroyedInstanceIDs...), idle.DestroyedInstanceIDs...)
	failures := append(append([]string{}, rep.Failures...), idle.Failures...)
	if len(destroyed) > 0 || len(failures) > 0 {
		s.log.Info("sandbox reap", "destroyed", len(destroyed), "failures", len(failures))
	}
}

func (s *server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /livez", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "live"})
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
	})
	mux.HandleFunc("GET /version", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"name": "shipmate-buildexecd", "preset": s.cfg.presetName})
	})
	mux.HandleFunc("POST /v1/snapshots", s.handleSnapshot)
	mux.HandleFunc("POST /v1/builds", s.handleSubmit)
	mux.HandleFunc("GET /v1/builds/{id}", s.handleStatus)
	mux.HandleFunc("POST /v1/builds/{id}/cancel", s.handleCancel)
	s.sb.routes(mux)
	return mux
}

// session 从受信 token 解析会话；缺失/未知一律拒绝。
func (s *server) session(r *http.Request) (string, bool, int) {
	header := r.Header.Get("Authorization")
	token, ok := strings.CutPrefix(header, "Bearer ")
	if !ok || token == "" {
		return "", false, http.StatusUnauthorized
	}
	sessionID, ok := s.tokens[token]
	if !ok {
		return "", false, http.StatusForbidden
	}
	return sessionID, true, 0
}

func (s *server) handleSnapshot(w http.ResponseWriter, r *http.Request) {
	sessionID, ok, status := s.session(r)
	if !ok {
		writeJSON(w, status, map[string]string{"code": "ERR_AUTH_INVALID"})
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxSnapshotBytes+1))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"code": schema.ErrCodeSchemaStrict})
		return
	}
	if int64(len(raw)) > maxSnapshotBytes {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"code": "ERR_SNAPSHOT_TOO_LARGE"})
		return
	}
	stats, err := verifyArchive(raw, s.snapshotLimits)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"code": "ERR_SNAPSHOT_INVALID"})
		return
	}
	ref, err := s.store.Mint(sessionID, func(out io.Writer) (sandbox.ArchiveStats, error) {
		_, werr := out.Write(raw)
		return stats, werr
	})
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"code": "ERR_SNAPSHOT_INVALID"})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"snapshot_id": ref.ID, "session_id": sessionID})
}

// verifyArchive 在落库前解包一次校验结构（路径逃逸/symlink/设备/超限一律拒绝），
// 并返回解包统计供快照库登记（快照库要求归档至少含一个普通文件）。
func verifyArchive(raw []byte, limits sandbox.ArchiveLimits) (sandbox.ArchiveStats, error) {
	dir, err := os.MkdirTemp("", "buildexecd-verify-")
	if err != nil {
		return sandbox.ArchiveStats{}, err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "s.tar")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		return sandbox.ArchiveStats{}, err
	}
	return sandbox.ExtractSanitizedArchive(filepath.Join(dir, "x"), path, limits)
}

func (s *server) handleSubmit(w http.ResponseWriter, r *http.Request) {
	sessionID, ok, status := s.session(r)
	if !ok {
		writeJSON(w, status, map[string]string{"code": "ERR_AUTH_INVALID"})
		return
	}
	input, err := schema.DecodeStrict[schema.MCPSandboxBuildInput](
		io.LimitReader(r.Body, maxRequestBytes), maxRequestBytes, schema.NameMCPSandboxBuild)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"code": schema.ErrCodeSchemaStrict})
		return
	}
	// 先审计后副作用：账本不可用即拒绝（Fail-Closed）。
	if _, err := s.ledger.AppendIntent("buildexecd", sessionID, actionBuild, map[string]any{
		"snapshot_id": input.SnapshotID, "preset": input.Preset,
	}); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"code": "ERR_AUDIT_UNAVAILABLE"})
		return
	}
	id, err := s.ex.Submit(r.Context(), builder.BuildSpec{
		SessionID: sessionID, SnapshotID: input.SnapshotID, Preset: input.Preset,
		IdempotencyKey: input.IdempotencyKey,
	})
	if err != nil {
		code := http.StatusBadRequest
		switch {
		case errors.Is(err, sandbox.ErrOwnership):
			code = http.StatusForbidden
		case errors.Is(err, sandbox.ErrNotFound):
			code = http.StatusNotFound
		case errors.Is(err, builder.ErrInvalidSpec):
			code = http.StatusBadRequest
		}
		if _, aerr := s.ledger.AppendRejected("buildexecd", sessionID, actionBuild, map[string]any{
			"snapshot_id": input.SnapshotID, "preset": input.Preset,
		}); aerr != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"code": "ERR_AUDIT_UNAVAILABLE"})
			return
		}
		writeJSON(w, code, map[string]string{"code": "ERR_BUILD_REJECTED", "detail": err.Error()})
		return
	}
	if _, err := s.ledger.AppendResult("buildexecd", sessionID, actionBuild, map[string]any{
		"snapshot_id": input.SnapshotID, "preset": input.Preset,
	}); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"code": "ERR_AUDIT_UNAVAILABLE"})
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"job_id": string(id)})
}

func (s *server) handleStatus(w http.ResponseWriter, r *http.Request) {
	sessionID, ok, status := s.session(r)
	if !ok {
		writeJSON(w, status, map[string]string{"code": "ERR_AUTH_INVALID"})
		return
	}
	id := builder.JobID(r.PathValue("id"))
	state, err := s.ex.Status(r.Context(), id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"code": "ERR_JOB_NOT_FOUND"})
		return
	}
	if state.SessionID != sessionID {
		// 跨会话不可见（与 snapshot 归属校验同一条边界）。
		writeJSON(w, http.StatusForbidden, map[string]string{"code": "ERR_AUTH_INVALID"})
		return
	}
	payload := map[string]any{"job": state}
	if state.Status == builder.JobSucceeded || state.Status == builder.JobFailed || state.Status == builder.JobCanceled {
		if result, rerr := s.ex.Result(r.Context(), id); rerr == nil {
			payload["result"] = result
		}
	}
	writeJSON(w, http.StatusOK, payload)
}

func (s *server) handleCancel(w http.ResponseWriter, r *http.Request) {
	sessionID, ok, status := s.session(r)
	if !ok {
		writeJSON(w, status, map[string]string{"code": "ERR_AUTH_INVALID"})
		return
	}
	id := builder.JobID(r.PathValue("id"))
	state, err := s.ex.Status(r.Context(), id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"code": "ERR_JOB_NOT_FOUND"})
		return
	}
	if state.SessionID != sessionID {
		writeJSON(w, http.StatusForbidden, map[string]string{"code": "ERR_AUTH_INVALID"})
		return
	}
	if err := s.ex.Cancel(r.Context(), id); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"code": "ERR_BUILD_CANCEL_FAILED"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"job_id": string(id), "status": "canceled"})
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
