// Command broker 是 Shipmate 提案控制面（Proposal Broker）的生产入口：
// 以 internal/auth 的 mTLS 服务端配置暴露 MCP 工具面 /mcp 与 /livez、
// /readyz、/version。全部信任面配置来自环境变量，任一必需项缺失即
// Fail-Closed 非零退出并打印缺失项，绝不猜测默认值或回退匿名连接。
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/Dailiduzhou/shipmate/cmd/broker/mcp"
	"github.com/Dailiduzhou/shipmate/internal/audit"
	"github.com/Dailiduzhou/shipmate/internal/auth"
	"github.com/Dailiduzhou/shipmate/internal/gitops"
)

// brokerVersion 与服务端 MCP serverInfo.version 对齐。
const brokerVersion = "0.1.0"

// requiredEnv 为启动必需的环境变量；任一缺失即非零退出。
var requiredEnv = []string{
	"BROKER_LISTEN_ADDR",
	"BROKER_SERVER_CERT",
	"BROKER_SERVER_KEY",
	"BROKER_CLIENT_CA",
	"BROKER_AUDIT_DIR",
	"BROKER_REPO_OWNER",
	"BROKER_GITHUB_TOKEN",
	"BROKER_SESSION_ID",
	"BROKER_SESSION_CLIENT_IDENTITY",
	"BROKER_BASE_SHA",
	"BROKER_TOKEN_OUT",
}

type config struct {
	listenAddr      string // 监听地址，如 127.0.0.1:8443
	serverCertPath  string // Broker 服务端证书 PEM 路径
	serverKeyPath   string // Broker 服务端私钥 PEM 路径
	clientCAPath    string // 客户端受信 CA PEM 路径
	auditDir        string // 审计哈希链目录（链文件 audit.jsonl）
	repoOwner       string // 受管仓库 owner
	githubToken     string // 受管仓库受限安装令牌（不进日志/审计）
	sessionID       string // bootstrap 会话 ID
	sessionIdentity string // bootstrap 会话绑定的 mTLS 身份键（CN/首个 SAN）
	baseSHA         string // bootstrap 会话基准 commit（40 位小写 hex）
	tokenOutPath    string // 签发的 session_token 输出文件（0600）

	auditSinkURL  string // 可选：外部只读日志端 HTTPS 锚定端点
	githubAPIBase string // 可选：GitHub API https 基址（离线回环验收夹具专用）

	buildexecdAddr     string   // 可选：buildexecd unix socket 路径
	buildexecdSessions string   // 可选：与 buildexecd 共用的 {session_id: token} 文件
	ciWorkflows        []string // ci.read 允许的 workflow 文件名（默认 ci.yaml）

	adminAddr    string // 可选：受限会话登记平面监听地址（必须回环）
	adminPath    string // 管理面路径前缀，默认 /admin
	adminToken   string // 管理面 Bearer 令牌（配置管理面时必填，>=16 字符）
	repoFullName string // 可选：受管仓库 owner/name 精确匹配
}

func loadConfig() (config, []string) {
	var cfg config
	cfg.listenAddr = os.Getenv("BROKER_LISTEN_ADDR")
	cfg.serverCertPath = os.Getenv("BROKER_SERVER_CERT")
	cfg.serverKeyPath = os.Getenv("BROKER_SERVER_KEY")
	cfg.clientCAPath = os.Getenv("BROKER_CLIENT_CA")
	cfg.auditDir = os.Getenv("BROKER_AUDIT_DIR")
	cfg.repoOwner = os.Getenv("BROKER_REPO_OWNER")
	cfg.githubToken = os.Getenv("BROKER_GITHUB_TOKEN")
	cfg.sessionID = os.Getenv("BROKER_SESSION_ID")
	cfg.sessionIdentity = os.Getenv("BROKER_SESSION_CLIENT_IDENTITY")
	cfg.baseSHA = os.Getenv("BROKER_BASE_SHA")
	cfg.tokenOutPath = os.Getenv("BROKER_TOKEN_OUT")
	cfg.auditSinkURL = os.Getenv("BROKER_AUDIT_SINK")
	cfg.githubAPIBase = os.Getenv("BROKER_GITHUB_API_BASE")
	cfg.adminAddr = os.Getenv("BROKER_ADMIN_ADDR")
	cfg.adminPath = os.Getenv("BROKER_ADMIN_PATH")
	cfg.adminToken = os.Getenv("BROKER_ADMIN_TOKEN")
	cfg.repoFullName = os.Getenv("BROKER_REPO_FULL_NAME")
	cfg.buildexecdAddr = os.Getenv("BROKER_BUILDEXECD_ADDR")
	cfg.buildexecdSessions = os.Getenv("BROKER_BUILDEXECD_SESSIONS")
	cfg.ciWorkflows = splitWorkflows(os.Getenv("BROKER_CI_WORKFLOWS"))
	if cfg.adminPath == "" {
		cfg.adminPath = "/admin"
	}

	missing := make([]string, 0, len(requiredEnv))
	for _, key := range requiredEnv {
		if os.Getenv(key) == "" {
			missing = append(missing, key)
		}
	}
	return cfg, missing
}

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	cfg, missing := loadConfig()
	if len(missing) > 0 {
		fmt.Fprintf(os.Stderr, "shipmate-broker: missing required configuration: %s\n", strings.Join(missing, ", "))
		os.Exit(1)
	}
	if err := run(cfg, logger); err != nil {
		logger.Error("shipmate-broker terminated", "error", err)
		os.Exit(1)
	}
}

// 每个 Broker 只管理一个仓库。启动会话和管理面会话共用该仓库的登记表与客户端。
type managedRepository struct {
	fullName  string
	sessions  *auth.Registry
	reader    *gitops.GitHubReader
	submitter *gitops.Submitter
	ci        *gitops.CIReader
}

func newManagedRepository(cfg config, transport http.RoundTripper) (*managedRepository, error) {
	repoName := "student-app"
	if cfg.repoFullName != "" {
		owner, name, ok := strings.Cut(cfg.repoFullName, "/")
		if !ok || owner != cfg.repoOwner || name == "" || strings.Contains(name, "/") {
			return nil, fmt.Errorf("BROKER_REPO_FULL_NAME 必须为 BROKER_REPO_OWNER 对应的 owner/name")
		}
		repoName = name
	}

	repo := &managedRepository{fullName: cfg.repoOwner + "/" + repoName, sessions: auth.NewRegistry(auth.Defaults{})}
	var err error
	if cfg.githubAPIBase != "" {
		repo.reader, err = gitops.NewGitHubReaderForRepoWithBase(cfg.repoOwner, repoName, cfg.githubToken, cfg.githubAPIBase, transport)
		if err == nil {
			repo.submitter, err = gitops.NewSubmitterForRepoWithBase(cfg.repoOwner, repoName, cfg.githubToken, cfg.githubAPIBase, transport)
		}
		if err == nil {
			repo.ci, err = gitops.NewCIReaderForRepoWithBase(cfg.repoOwner, repoName, cfg.githubToken, cfg.githubAPIBase, transport)
		}
	} else {
		repo.reader, err = gitops.NewGitHubReaderForRepo(cfg.repoOwner, repoName, cfg.githubToken)
		if err == nil {
			repo.submitter, err = gitops.NewSubmitterForRepo(cfg.repoOwner, repoName, cfg.githubToken)
		}
		if err == nil {
			repo.ci, err = gitops.NewCIReaderForRepo(cfg.repoOwner, repoName, cfg.githubToken)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("构造 GitHub 适配器: %w", err)
	}
	return repo, nil
}

func run(cfg config, logger *slog.Logger) error {
	// buildexecd 接线是二选一：只配 ADDR 或只配 SESSIONS 属于半装配，
	// 启动即失败；两者都缺时 sandbox.build 以 503 Fail-Closed 拒绝。
	if (cfg.buildexecdAddr == "") != (cfg.buildexecdSessions == "") {
		missing := "BROKER_BUILDEXECD_SESSIONS"
		if cfg.buildexecdSessions == "" {
			missing = "BROKER_BUILDEXECD_ADDR"
		}
		return fmt.Errorf("buildexecd 接线不完整：缺少 %s（ADDR 与 SESSIONS 必须同时配置或同时缺省）", missing)
	}
	for _, wf := range cfg.ciWorkflows {
		if !ciWorkflowRe.MatchString(wf) {
			return fmt.Errorf("BROKER_CI_WORKFLOWS 含非法 workflow 文件名 %q", wf)
		}
	}
	serverCert, err := os.ReadFile(cfg.serverCertPath)
	if err != nil {
		return fmt.Errorf("读取服务端证书 %s: %w", cfg.serverCertPath, err)
	}
	serverKey, err := os.ReadFile(cfg.serverKeyPath)
	if err != nil {
		return fmt.Errorf("读取服务端私钥 %s: %w", cfg.serverKeyPath, err)
	}
	clientCA, err := os.ReadFile(cfg.clientCAPath)
	if err != nil {
		return fmt.Errorf("读取客户端 CA %s: %w", cfg.clientCAPath, err)
	}
	tlsCfg, err := auth.NewServerTLSConfig(serverCert, serverKey, clientCA)
	if err != nil {
		return fmt.Errorf("构造 mTLS 服务端配置: %w", err)
	}

	// 审计账本：先审计后副作用（Fail-Closed）。链不可用即启动失败。
	auditOpts := audit.Options{ChainPath: filepath.Join(cfg.auditDir, "audit.jsonl")}
	if cfg.auditSinkURL != "" {
		sink, err := audit.NewHTTPSink(cfg.auditSinkURL, nil)
		if err != nil {
			return fmt.Errorf("审计锚定端点配置非法: %w", err)
		}
		auditOpts.Sink = sink
	}
	ledger, err := audit.Open(auditOpts)
	if err != nil {
		return fmt.Errorf("打开审计账本: %w", err)
	}

	var fixtureTransport http.RoundTripper
	if cfg.githubAPIBase != "" {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(clientCA) {
			ledger.Close()
			return fmt.Errorf("客户端 CA 无可用证书，无法为离线 GitHub 基址建立信任锚")
		}
		fixtureTransport = &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout: 5 * time.Second,
			}).DialContext,
			TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS13},
		}
	}
	repo, err := newManagedRepository(cfg, fixtureTransport)
	if err != nil {
		ledger.Close()
		return err
	}

	var buildClient *BuildExecClient
	if cfg.buildexecdAddr != "" && cfg.buildexecdSessions != "" {
		buildClient, err = NewBuildExecClient(cfg.buildexecdAddr, cfg.buildexecdSessions)
		if err != nil {
			ledger.Close()
			return fmt.Errorf("构造 buildexecd 客户端: %w", err)
		}
	}
	// 会话登记表：登记受信 bootstrap 会话，签发的短期 session_token
	// 写入受信输出文件（0600），由调度方安全收取。
	if _, token, err := repo.sessions.Register(auth.SessionSpec{
		SessionID:      cfg.sessionID,
		ClientIdentity: cfg.sessionIdentity,
		BaseSHA:        cfg.baseSHA,
	}); err != nil {
		ledger.Close()
		return fmt.Errorf("登记 bootstrap 会话: %w", err)
	} else if err := writeTokenFile(cfg.tokenOutPath, cfg.sessionID, token); err != nil {
		ledger.Close()
		return fmt.Errorf("写入 session_token 输出文件: %w", err)
	}

	var builds mcp.BuildRequests
	if buildClient != nil {
		builds = buildRequests{client: buildClient}
	}
	handler := mcp.NewHandlerWithActions(repo.sessions, ledger, repo.reader, repo.submitter, builds, repo.ci, cfg.ciWorkflows)
	mux := http.NewServeMux()
	mux.Handle("/mcp", handler)
	mux.HandleFunc("/livez", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "live"})
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
	})
	mux.HandleFunc("/version", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"name": "shipmate-broker", "version": brokerVersion})
	})

	ln, err := net.Listen("tcp", cfg.listenAddr)
	if err != nil {
		ledger.Close()
		return fmt.Errorf("监听 %s: %w", cfg.listenAddr, err)
	}
	server := &http.Server{
		Handler:           mux,
		TLSConfig:         tlsCfg,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
		ReadHeaderTimeout: 10 * time.Second,
	}

	// 受限会话登记平面（可选）：仅回环、强制 Bearer 令牌；配置错误即启动失败。
	var adminSrv *http.Server
	var adminLn net.Listener
	if cfg.adminAddr != "" {
		if err := loopbackOnly(cfg.adminAddr); err != nil {
			ledger.Close()
			return err
		}
		plane := &adminPlane{
			cfg: adminConfig{
				Addr: cfg.adminAddr, Path: cfg.adminPath, Token: cfg.adminToken,
				DefaultIdentity: cfg.sessionIdentity, RepoOwner: cfg.repoOwner,
				RepoFullName: repo.fullName,
			},
			registry: repo.sessions,
			ledger:   ledger,
		}
		if err := plane.cfg.validate(); err != nil {
			ledger.Close()
			return fmt.Errorf("管理面配置非法: %w", err)
		}
		adminLn, err = net.Listen("tcp", cfg.adminAddr)
		if err != nil {
			ledger.Close()
			return fmt.Errorf("监听管理面 %s: %w", cfg.adminAddr, err)
		}
		adminSrv = &http.Server{
			Handler:           plane.routes(),
			ReadHeaderTimeout: 10 * time.Second,
			ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
		}
		fmt.Fprintf(os.Stdout, "shipmate-broker admin on http://%s%s\n", adminLn.Addr().String(), cfg.adminPath)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	fmt.Fprintf(os.Stdout, "shipmate-broker listening on %s\n", ln.Addr().String())
	serveErr := make(chan error, 2)
	go func() { serveErr <- server.ServeTLS(ln, "", "") }()
	if adminSrv != nil {
		go func() { serveErr <- adminSrv.Serve(adminLn) }()
	}

	select {
	case err := <-serveErr:
		ledger.Close()
		return fmt.Errorf("TLS 服务退出: %w", err)
	case <-ctx.Done():
	}
	logger.Info("shipmate-broker shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		logger.Warn("优雅退出未完成", "error", err)
	}
	if adminSrv != nil {
		if err := adminSrv.Shutdown(shutdownCtx); err != nil {
			logger.Warn("管理面优雅退出未完成", "error", err)
		}
	}
	if err := ledger.Close(); err != nil {
		logger.Warn("关闭审计账本失败", "error", err)
	}
	return nil
}

// writeTokenFile 原子写入 {session_id: token} JSON（临时文件 + fsync + rename
// + 父目录 Sync），文件权限 0600。
func writeTokenFile(path, sessionID, token string) error {
	payload, err := json.Marshal(map[string]string{sessionID: token})
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".token-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(payload); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// ciWorkflowRe 限定单段 workflow 文件名（无路径分隔符/上跳），
// 与 internal/gitops 的 allowlist 校验同形态。
var ciWorkflowRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}\.ya?ml$`)

// splitWorkflows 解析 BROKER_CI_WORKFLOWS（逗号分隔；缺省 ci.yaml）。
// 每项必须是单段 workflow 文件名，避免路径穿越与任意 workflow 读取。
func splitWorkflows(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return []string{"ci.yaml"}
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		name := strings.TrimSpace(part)
		if name == "" {
			continue
		}
		out = append(out, name)
	}
	if len(out) == 0 {
		return []string{"ci.yaml"}
	}
	return out
}
