package main

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Dailiduzhou/shipmate/internal/audit"
	"github.com/Dailiduzhou/shipmate/internal/auth"
	"github.com/Dailiduzhou/shipmate/internal/schema"
)

// 管理面（受限会话登记平面）契约：仅监听回环、强制 Bearer 令牌，
// 三个动作全部为服务端权威操作，MCP 工具面不可触达。
const (
	adminActionRegister = "admin.session.register"
	adminActionRevoke   = "admin.session.revoke"
	adminActionRenew    = "admin.session.renew_token"
	adminActionSnapshot = "admin.snapshot.register"

	// adminMaxBodyBytes 限制管理面请求体（仅 JSON 小对象）。
	adminMaxBodyBytes int64 = 64 << 10
	// adminMaxArchiveBytes 限制快照归档大小（与 buildexecd 上传上限一致）。
	adminMaxArchiveBytes int64 = 64 << 20
)

// adminPlane 是受限管理面的装配体。
type adminPlane struct {
	cfg      adminConfig
	registry *auth.Registry
	ledger   *audit.Ledger
}

type adminConfig struct {
	Addr            string // 例如 127.0.0.1:9101（必须回环）
	Path            string // 例如 /admin
	Token           string // 强制 Bearer 令牌（>=16 字符）
	DefaultIdentity string // 未显式给出 client_identity 时使用的受信 mTLS 身份
	RepoOwner       string // 允许注册的仓库 owner
	RepoFullName    string // 可选：owner/name 精确匹配
}

func (c adminConfig) validate() error {
	if c.Addr == "" {
		return errors.New("admin addr is required")
	}
	if c.Path == "" || !strings.HasPrefix(c.Path, "/") {
		return errors.New("admin path must start with /")
	}
	if len(c.Token) < 16 {
		return errors.New("admin token must be at least 16 characters")
	}
	if c.DefaultIdentity == "" {
		return errors.New("admin default client identity is required")
	}
	if c.RepoOwner == "" {
		return errors.New("admin repo owner is required")
	}
	return nil
}

// loopbackOnly 校验监听地址只解析到回环地址（拒绝 0.0.0.0/:: 与私网绑定）。
func loopbackOnly(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("admin addr %q: %w", addr, err)
	}
	if host == "" {
		return errors.New("admin addr must bind an explicit loopback address")
	}
	if strings.EqualFold(host, "localhost") {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return fmt.Errorf("admin addr host %q is not an IP literal", host)
	}
	if !ip.IsLoopback() {
		return fmt.Errorf("admin addr %s is not loopback: the session plane must never be exposed", addr)
	}
	return nil
}

func (a *adminPlane) routes() http.Handler {
	mux := http.NewServeMux()
	base := strings.TrimRight(a.cfg.Path, "/")
	mux.HandleFunc("POST "+base+"/sessions", a.handleRegister)
	mux.HandleFunc("POST "+base+"/sessions/{id}/revoke", a.handleRevoke)
	mux.HandleFunc("POST "+base+"/sessions/{id}/snapshots", a.handleSnapshot)
	mux.HandleFunc("POST "+base+"/sessions/{id}/token", a.handleRenewToken)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !a.authorized(r) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"code": "ERR_AUTH_INVALID"})
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		mux.ServeHTTP(w, r)
	})
}

// authorized 以常量时间比对 Bearer 令牌；缺失或错误一律 401（不泄露细节）。
func (a *adminPlane) authorized(r *http.Request) bool {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(token), []byte(a.cfg.Token)) == 1
}

type adminRegisterRequest struct {
	SessionID         string `json:"session_id"`
	Repo              string `json:"repo"`
	BaseSHA           string `json:"base_sha"`
	ClientIdentity    string `json:"client_identity"`
	SessionTTLSeconds int    `json:"session_ttl_seconds"` // 可选：会话有效期（秒），缺省用默认值
}

// adminMaxSessionTTL 为登记时可指定的会话有效期上限（覆盖 CI 等待与多轮自修）。
const adminMaxSessionTTL = 24 * time.Hour

type adminSnapshotRequest struct {
	WorkspaceArchivePath string `json:"workspace_archive_path"`
}

func (a *adminPlane) handleRegister(w http.ResponseWriter, r *http.Request) {
	req, err := schema.DecodeStrict[adminRegisterRequest](
		io.LimitReader(r.Body, adminMaxBodyBytes), adminMaxBodyBytes, "")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"code": schema.ErrCodeSchemaStrict})
		return
	}
	if err := a.repoAllowed(req.Repo); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"code": "ERR_REQUEST_INVALID", "detail": err.Error()})
		return
	}
	identity := req.ClientIdentity
	if identity == "" {
		identity = a.cfg.DefaultIdentity
	}
	if identity != a.cfg.DefaultIdentity {
		// 身份必须等于受信适配器证书身份，否则该会话永远无法通过 mTLS 绑定校验。
		writeJSON(w, http.StatusBadRequest, map[string]string{"code": "ERR_AUTH_INVALID",
			"detail": "client_identity must match the trusted adapter certificate identity"})
		return
	}
	if _, err := a.ledger.AppendIntent("admin", req.SessionID, adminActionRegister, nil); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"code": audit.ErrCodeAuditUnavailable})
		return
	}
	if req.SessionTTLSeconds < 0 || time.Duration(req.SessionTTLSeconds)*time.Second > adminMaxSessionTTL {
		writeJSON(w, http.StatusBadRequest, map[string]string{"code": "ERR_REQUEST_INVALID",
			"detail": "session_ttl_seconds must be between 0 and 86400"})
		return
	}
	session, token, err := a.registry.Register(auth.SessionSpec{
		SessionID:      req.SessionID,
		ClientIdentity: identity,
		BaseSHA:        req.BaseSHA,
		SessionTTL:     time.Duration(req.SessionTTLSeconds) * time.Second,
	})
	if err != nil {
		var authErr *auth.AuthError
		if errors.As(err, &authErr) {
			writeJSON(w, authErr.Status, map[string]string{"code": authErr.ErrCode, "detail": authErr.Detail})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"code": auth.ErrCodeAuthInvalid})
		return
	}
	if _, err := a.ledger.AppendResult("admin", req.SessionID, adminActionRegister, nil); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"code": audit.ErrCodeAuditUnavailable})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"session_id":     session.SessionID,
		"session_token":  token,
		"base_sha":       session.BaseSHA,
		"expires_at":     session.TokenExpires.UTC().Format("2006-01-02T15:04:05Z"),
		"managed_branch": session.ManagedBranch,
	})
}

func (a *adminPlane) handleRevoke(w http.ResponseWriter, r *http.Request) {
	sessionID := r.PathValue("id")
	if !a.sessionExists(sessionID) {
		writeJSON(w, http.StatusNotFound, map[string]string{"code": "ERR_SESSION_NOT_FOUND"})
		return
	}
	if _, err := a.ledger.AppendIntent("admin", sessionID, adminActionRevoke, nil); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"code": audit.ErrCodeAuditUnavailable})
		return
	}
	a.registry.Revoke(sessionID)
	if _, err := a.ledger.AppendResult("admin", sessionID, adminActionRevoke, nil); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"code": audit.ErrCodeAuditUnavailable})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"session_id": sessionID, "revoked": true})
}

// handleRenewToken 为未过期会话续签短期 session_token；已登记的快照与受管提案保持不变。
func (a *adminPlane) handleRenewToken(w http.ResponseWriter, r *http.Request) {
	sessionID := r.PathValue("id")
	if !a.sessionExists(sessionID) {
		writeJSON(w, http.StatusNotFound, map[string]string{"code": "ERR_SESSION_NOT_FOUND"})
		return
	}
	if _, err := a.ledger.AppendIntent("admin", sessionID, adminActionRenew, nil); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"code": audit.ErrCodeAuditUnavailable})
		return
	}
	session, token, err := a.registry.RenewToken(sessionID)
	if err != nil {
		var authErr *auth.AuthError
		if errors.As(err, &authErr) {
			writeJSON(w, authErr.Status, map[string]string{"code": authErr.ErrCode, "detail": authErr.Detail})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"code": auth.ErrCodeAuthInvalid})
		return
	}
	if _, err := a.ledger.AppendResult("admin", sessionID, adminActionRenew, nil); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"code": audit.ErrCodeAuditUnavailable})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"session_id":     session.SessionID,
		"session_token":  token,
		"base_sha":       session.BaseSHA,
		"expires_at":     session.TokenExpires.UTC().Format("2006-01-02T15:04:05Z"),
		"managed_branch": session.ManagedBranch,
	})
}

// handleSnapshot 把会话工作区归档按内容 SHA256 冻结登记为不可变快照。
// snapshot_id 即归档字节的 sha256，与 buildexecd 的快照库同一寻址方式
// （同一归档在两处得到同一 id），因此归属校验可由会话登记表贯穿。
func (a *adminPlane) handleSnapshot(w http.ResponseWriter, r *http.Request) {
	sessionID := r.PathValue("id")
	if !a.sessionExists(sessionID) {
		writeJSON(w, http.StatusNotFound, map[string]string{"code": "ERR_SESSION_NOT_FOUND"})
		return
	}
	req, err := schema.DecodeStrict[adminSnapshotRequest](
		io.LimitReader(r.Body, adminMaxBodyBytes), adminMaxBodyBytes, "")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"code": schema.ErrCodeSchemaStrict})
		return
	}
	digest, err := archiveDigest(req.WorkspaceArchivePath)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"code": "ERR_SNAPSHOT_INVALID", "detail": err.Error()})
		return
	}
	if _, err := a.ledger.AppendIntent("admin", sessionID, adminActionSnapshot, nil); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"code": audit.ErrCodeAuditUnavailable})
		return
	}
	if authErr := a.registry.RegisterSnapshot(sessionID, digest); authErr != nil {
		writeJSON(w, authErr.Status, map[string]string{"code": authErr.ErrCode, "detail": authErr.Detail})
		return
	}
	if _, err := a.ledger.AppendResult("admin", sessionID, adminActionSnapshot, nil); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"code": audit.ErrCodeAuditUnavailable})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"session_id": sessionID, "snapshot_id": digest})
}

func (a *adminPlane) sessionExists(id string) bool {
	_, ok := a.registry.Lookup(id)
	return ok
}

func (a *adminPlane) repoAllowed(repo string) error {
	if repo == "" {
		return errors.New("repo is required")
	}
	if a.cfg.RepoFullName != "" {
		if repo != a.cfg.RepoFullName {
			return fmt.Errorf("repo %q is not the managed repository", repo)
		}
		return nil
	}
	owner, _, ok := strings.Cut(repo, "/")
	if !ok || owner != a.cfg.RepoOwner {
		return fmt.Errorf("repo %q owner is not %q", repo, a.cfg.RepoOwner)
	}
	return nil
}

// archiveDigest 校验归档路径（绝对、普通文件、非符号链接、大小上限）并返回 sha256。
func archiveDigest(path string) (string, error) {
	if path == "" || !filepath.IsAbs(path) {
		return "", errors.New("workspace_archive_path must be an absolute path")
	}
	info, err := os.Lstat(path)
	if err != nil {
		return "", errors.New("workspace archive is not readable")
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return "", errors.New("workspace archive must be a regular file (no symlink)")
	}
	if info.Size() <= 0 || info.Size() > adminMaxArchiveBytes {
		return "", fmt.Errorf("workspace archive size %d out of range (1..%d)", info.Size(), adminMaxArchiveBytes)
	}
	f, err := os.Open(path)
	if err != nil {
		return "", errors.New("workspace archive is not readable")
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, io.LimitReader(f, adminMaxArchiveBytes+1)); err != nil {
		return "", errors.New("workspace archive read failed")
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
