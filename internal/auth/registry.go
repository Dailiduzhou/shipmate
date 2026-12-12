package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

// SessionSpec 由内部登记接口（受限管理端口）调用，用于注册一个
// Agent 会话。全部字段均为服务端权威数据，MCP 工具面不可指定或覆盖。
type SessionSpec struct {
	SessionID      string        // 必须兼容 git 分支名 agent/<SessionID>
	ClientIdentity string        // 必须与 mTLS 证书身份键（CN/首个DNS SAN）完全一致
	BaseSHA        string        // 基准 commit，40 位小写 hex
	Snapshots      []string      // 会话名下已冻结登记的不可变快照 ID
	MaxBuilds      int           // 单会话构建次数上限，<=0 使用默认 6
	SessionTTL     time.Duration // 会话有效期，<=0 使用默认
	TokenTTL       time.Duration // session_token 有效期，<=0 使用默认（须短于会话有效期）
}

// Session 为只读快照视图；内部状态修改一律经 Registry 方法原子完成。
type Session struct {
	SessionID       string
	ClientIdentity  string
	BaseSHA         string
	MaxBuilds       int
	BuildsUsed      int
	SessionExpires  time.Time
	TokenExpires    time.Time
	Snapshots       map[string]bool
	ManagedBranch   string
	ManagedPRNumber int64
	ManagedPRURL    string
	ManagedHeadSHA  string
}

// OwnsSnapshot 判断 snapshot_id 是否登记在当前会话名下。
func (s *Session) OwnsSnapshot(id string) bool {
	return s.Snapshots[id]
}

// Defaults 为未显式配置时使用的会话默认参数。
type Defaults struct {
	MaxBuilds     int           // 默认 6（单会话 sandbox.build 次数上限）
	SessionTTL    time.Duration // 默认 20m（对齐任务级墙钟预算）
	TokenTTL      time.Duration // 默认 10m（短期 session_token）
	RateBurst     int           // 默认 8
	RatePerSecond float64       // 默认 2
}

func (d Defaults) withFallbacks() Defaults {
	if d.MaxBuilds <= 0 {
		d.MaxBuilds = 6
	}
	if d.SessionTTL <= 0 {
		d.SessionTTL = 20 * time.Minute
	}
	if d.TokenTTL <= 0 {
		d.TokenTTL = 10 * time.Minute
	}
	if d.RateBurst <= 0 {
		d.RateBurst = 8
	}
	if d.RatePerSecond <= 0 {
		d.RatePerSecond = 2
	}
	return d
}

var sessionIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

var sha40Re = regexp.MustCompile(`^[0-9a-f]{40}$`)

type sessionState struct {
	session       Session
	tokenHash     string // sha256(session_token) 的 hex
	sessionExpiry time.Time
	tokenExpiry   time.Time
	revoked       bool
	rateTokens    float64
	rateLast      time.Time
}

// Registry 为进程内会话登记表。会话不跨进程持久化：Broker 重启后旧
// token 全部失效，由受信调度方重新登记（Fail-Closed）。
type Registry struct {
	mu       sync.Mutex
	sessions map[string]*sessionState
	def      Defaults
	now      func() time.Time
}

// NewRegistry 创建会话登记表。
func NewRegistry(defs Defaults) *Registry {
	return &Registry{
		sessions: make(map[string]*sessionState),
		def:      defs.withFallbacks(),
		now:      time.Now,
	}
}

// SetClock 仅供测试注入时钟。
func (r *Registry) SetClock(now func() time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.now = now
}

// Register 登记新会话并签发短期 session_token。重复 session_id、非法
// 格式（含不兼容 git 分支名的字符）、非法 base_sha 直接拒绝。
func (r *Registry) Register(spec SessionSpec) (*Session, string, error) {
	if !sessionIDRe.MatchString(spec.SessionID) || strings.Contains(spec.SessionID, "..") {
		return nil, "", &AuthError{ErrCode: ErrCodeAuthInvalid, Status: 400,
			Detail: "session_id 非法：须匹配 ^[a-z0-9][a-z0-9._-]{0,63}$ 且不含 \"..\""}
	}
	if !sha40Re.MatchString(spec.BaseSHA) {
		return nil, "", &AuthError{ErrCode: ErrCodeAuthInvalid, Status: 400,
			Detail: "base_sha 非法：须为 40 位小写 hex"}
	}
	if spec.ClientIdentity == "" {
		return nil, "", &AuthError{ErrCode: ErrCodeAuthInvalid, Status: 400,
			Detail: "client_identity 不能为空（须为 mTLS 证书身份键）"}
	}
	now := r.now()
	sessionTTL := spec.SessionTTL
	if sessionTTL <= 0 {
		sessionTTL = r.def.SessionTTL
	}
	tokenTTL := spec.TokenTTL
	if tokenTTL <= 0 {
		tokenTTL = r.def.TokenTTL
	}
	if tokenTTL > sessionTTL {
		tokenTTL = sessionTTL
	}
	maxBuilds := spec.MaxBuilds
	if maxBuilds <= 0 {
		maxBuilds = r.def.MaxBuilds
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.sessions[spec.SessionID]; exists {
		return nil, "", &AuthError{ErrCode: ErrCodeAuthInvalid, Status: 409,
			Detail: "session_id 已登记"}
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return nil, "", &AuthError{ErrCode: ErrCodeAuthInvalid, Status: 500,
			Detail: "session_token 随机源失败"}
	}
	token := base64.RawURLEncoding.EncodeToString(raw)
	sum := sha256.Sum256([]byte(token))
	st := &sessionState{
		session: Session{
			SessionID:      spec.SessionID,
			ClientIdentity: spec.ClientIdentity,
			BaseSHA:        spec.BaseSHA,
			MaxBuilds:      maxBuilds,
			BuildsUsed:     0,
			Snapshots:      make(map[string]bool, len(spec.Snapshots)),
			ManagedBranch:  "agent/" + spec.SessionID,
		},
		tokenHash:     hex.EncodeToString(sum[:]),
		sessionExpiry: now.Add(sessionTTL),
		tokenExpiry:   now.Add(tokenTTL),
		rateTokens:    float64(r.def.RateBurst),
		rateLast:      now,
	}
	for _, s := range spec.Snapshots {
		st.session.Snapshots[s] = true
	}
	r.sessions[spec.SessionID] = st
	view := st.session.clone()
	return &view, token, nil
}

// RenewToken 为未吊销、未过期的会话签发新的短期 session_token（旧令牌随即失效）。
// 会话本身保持不变：已登记的快照与受管提案继续有效，供 CI 等待后的续跑使用。
func (r *Registry) RenewToken(sessionID string) (*Session, string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	st, ok := r.sessions[sessionID]
	if !ok || st.revoked || !now.Before(st.sessionExpiry) {
		return nil, "", &AuthError{ErrCode: ErrCodeAuthInvalid, Status: http.StatusNotFound,
			Detail: "session 不存在、已吊销或已过期"}
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return nil, "", &AuthError{ErrCode: ErrCodeAuthInvalid, Status: 500,
			Detail: "session_token 随机源失败"}
	}
	token := base64.RawURLEncoding.EncodeToString(raw)
	sum := sha256.Sum256([]byte(token))
	st.tokenHash = hex.EncodeToString(sum[:])
	tokenTTL := r.def.TokenTTL
	if tokenTTL <= 0 || tokenTTL > st.sessionExpiry.Sub(now) {
		tokenTTL = st.sessionExpiry.Sub(now)
	}
	st.tokenExpiry = now.Add(tokenTTL)
	view := st.session.clone()
	return &view, token, nil
}

// Revoke 吊销会话；未登记的 session_id 视为已失效（幂等成功）。
// Lookup 返回会话只读快照（不存在、已吊销或已过期返回 false）。供受限管理面
// 做存在性校验与只读诊断，不暴露 token 哈希。
func (r *Registry) Lookup(sessionID string) (*Session, bool) {
	now := r.now()
	r.mu.Lock()
	defer r.mu.Unlock()
	st, ok := r.sessions[sessionID]
	if !ok || st.revoked || !now.Before(st.sessionExpiry) {
		return nil, false
	}
	snapshot := st.session
	snapshot.Snapshots = make(map[string]bool, len(st.session.Snapshots))
	for id := range st.session.Snapshots {
		snapshot.Snapshots[id] = true
	}
	return &snapshot, true
}

func (r *Registry) Revoke(sessionID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if st, ok := r.sessions[sessionID]; ok {
		st.revoked = true
	}
}

// RegisterSnapshot 向指定会话追加登记一个冻结快照 ID。
func (r *Registry) RegisterSnapshot(sessionID, snapshotID string) *AuthError {
	if snapshotID == "" {
		return invalidf("snapshot_id 不能为空")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	st, ok := r.sessions[sessionID]
	if !ok {
		return invalidf("会话 %s 未登记", sessionID)
	}
	if st.revoked {
		return invalidf("会话 %s 已吊销", sessionID)
	}
	st.session.Snapshots[snapshotID] = true
	return nil
}

// Authorize 核验 mTLS 身份与 session_token：token 未过期、未吊销、
// 且与登记的 mTLS 调用方身份强绑定。返回会话只读视图。
// 身份键以服务端登记表为准；token 解出哪条会话就是哪条会话，
// 请求体无任何字段可参与身份判定。
func (r *Registry) Authorize(identity Identity, token string) (*Session, *AuthError) {
	if token == "" {
		return nil, missingToken("缺少 session_token")
	}
	sum := sha256.Sum256([]byte(token))
	hash := hex.EncodeToString(sum[:])
	now := r.now()
	r.mu.Lock()
	defer r.mu.Unlock()
	st := hashToSession(hash, r.sessions)
	if st == nil {
		return nil, invalidf("session_token 无效")
	}
	if st.revoked {
		return nil, invalidf("会话 %s 已吊销", st.session.SessionID)
	}
	if now.After(st.sessionExpiry) {
		return nil, invalidf("会话 %s 已过期", st.session.SessionID)
	}
	if now.After(st.tokenExpiry) {
		return nil, invalidf("session_token 已过期")
	}
	if st.session.ClientIdentity != identity.Key() {
		return nil, invalidf("mTLS 身份 %q 与会话登记身份不匹配", identity.Key())
	}
	// 速率令牌桶（第 2 层）。
	elapsed := now.Sub(st.rateLast).Seconds()
	if elapsed > 0 {
		st.rateTokens = min(float64(r.def.RateBurst), st.rateTokens+elapsed*r.def.RatePerSecond)
		st.rateLast = now
	}
	if st.rateTokens < 1 {
		return nil, quotaf("会话 %s 请求速率超限（%.1f req/s，burst %d）", st.session.SessionID, r.def.RatePerSecond, r.def.RateBurst)
	}
	st.rateTokens--
	view := st.session.clone()
	return &view, nil
}

// ConsumeBuildBudget 原子扣减一次构建配额；返回剩余次数，超限报错。
func (r *Registry) ConsumeBuildBudget(sessionID string) (int, *AuthError) {
	r.mu.Lock()
	defer r.mu.Unlock()
	st, ok := r.sessions[sessionID]
	if !ok {
		return 0, invalidf("会话 %s 未登记", sessionID)
	}
	if st.revoked {
		return 0, invalidf("会话 %s 已吊销", sessionID)
	}
	if st.session.BuildsUsed >= st.session.MaxBuilds {
		return 0, quotaf("会话 %s 构建次数已达上限 %d", sessionID, st.session.MaxBuilds)
	}
	st.session.BuildsUsed++
	return st.session.MaxBuilds - st.session.BuildsUsed, nil
}

// RecordProposal 在受管分支/PR 建立或更新后记录会话关联状态。
func (r *Registry) RecordProposal(sessionID, branch, headSHA string, prNumber int64, prURL string) *AuthError {
	if !sha40Re.MatchString(headSHA) {
		return invalidf("head_sha 非法：须为 40 位小写 hex")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	st, ok := r.sessions[sessionID]
	if !ok {
		return invalidf("会话 %s 未登记", sessionID)
	}
	if st.revoked {
		return invalidf("会话 %s 已吊销", sessionID)
	}
	st.session.ManagedBranch = branch
	st.session.ManagedPRNumber = prNumber
	st.session.ManagedPRURL = prURL
	st.session.ManagedHeadSHA = headSHA
	return nil
}

// Count 返回当前活跃（未吊销未过期）会话数。
func (r *Registry) Count() int {
	now := r.now()
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, st := range r.sessions {
		if !st.revoked && now.Before(st.sessionExpiry) {
			n++
		}
	}
	return n
}

// hashToSession 通过 token 哈希定位会话。会话数在单 Broker 内为个位数到两位数，
// 全表扫描足够；免维护哈希->会话映射的同键一致性问题。
func hashToSession(hash string, sessions map[string]*sessionState) *sessionState {
	for _, st := range sessions {
		if st.tokenHash == hash {
			return st
		}
	}
	return nil
}

func (s Session) clone() Session {
	snapshots := make(map[string]bool, len(s.Snapshots))
	for k := range s.Snapshots {
		snapshots[k] = true
	}
	s.Snapshots = snapshots
	return s
}
