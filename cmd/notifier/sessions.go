package main

// sessions.go — 活跃自修会话登记表：notifier 侧匹配 webhook 四元组的唯一事实来源。
// 由 agent-engine 编排器在 proposal.submit 成功后登记、后续提交时推进 head_sha、
// 终局（合并/驳回/超预算）后关闭；跨进程持 flock + 原子写。

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	SessionStatusActive = "active"
	SessionStatusClosed = "closed"
)

var sessionIDRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)
var sha40Re = regexp.MustCompile(`^[0-9a-f]{40}$`)

// SessionState 活跃会话状态（agent/<session_id> 受管分支）。
type SessionState struct {
	SessionID     string   `json:"session_id"`
	RepoID        int64    `json:"repo_id"`
	RepoFullName  string   `json:"repo_full_name,omitempty"`
	PRNumber      int      `json:"pr_number"`
	HeadSHA       string   `json:"head_sha"`        // 最后一次提交的 head_sha（精确匹配目标）
	CIWorkflowIDs []int64  `json:"ci_workflow_ids"` // 受管 CI Workflow 白名单
	Status        string   `json:"status"`          // active | closed
	CreatedAt     string   `json:"created_at"`
	UpdatedAt     string   `json:"updated_at"`
	HeadHistory   []string `json:"head_history,omitempty"` // 历史 head（防回拨，留最近 32 个）
	WakeCount     int      `json:"wake_count"`
	LastWakeAt    string   `json:"last_wake_at,omitempty"`
}

// SessionRegUpsert /v1/sessions 与 session CLI 的入口 schema（严格解码）。
type SessionRegUpsert struct {
	SessionID     string  `json:"session_id"`
	RepoID        int64   `json:"repo_id"`
	RepoFullName  string  `json:"repo_full_name"`
	PRNumber      int     `json:"pr_number"`
	HeadSHA       string  `json:"head_sha"`
	CIWorkflowIDs []int64 `json:"ci_workflow_ids"`
}

// Validate 入口字段校验（Fail-Closed，无缺省猜测）。
func (u *SessionRegUpsert) Validate() error {
	if !sessionIDRe.MatchString(u.SessionID) {
		return fmt.Errorf("invalid session_id %q", u.SessionID)
	}
	if u.RepoID <= 0 {
		return fmt.Errorf("repo_id must be positive")
	}
	if u.PRNumber <= 0 {
		return fmt.Errorf("pr_number must be positive")
	}
	u.HeadSHA = strings.ToLower(strings.TrimSpace(u.HeadSHA))
	if !sha40Re.MatchString(u.HeadSHA) {
		return fmt.Errorf("head_sha must be 40 hex chars")
	}
	seen := map[int64]struct{}{}
	for _, id := range u.CIWorkflowIDs {
		if id <= 0 {
			return fmt.Errorf("ci_workflow_ids must be positive")
		}
		if _, dup := seen[id]; dup {
			return fmt.Errorf("duplicate ci_workflow_id %d", id)
		}
		seen[id] = struct{}{}
	}
	if len(seen) == 0 {
		return fmt.Errorf("ci_workflow_ids is required")
	}
	if len(u.RepoFullName) > 256 {
		return fmt.Errorf("repo_full_name too long")
	}
	return nil
}

// SessionStore 会话登记表存储（sessions.json + sessions.lock）。
type SessionStore struct {
	path     string
	lockPath string
	stateDir string
	timeout  time.Duration
	mu       sync.Mutex // 进程内串行化（减少 flock 竞争窗口）
}

func NewSessionStore(stateDir string) (*SessionStore, error) {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, err
	}
	return &SessionStore{
		path:     filepath.Join(stateDir, "sessions.json"),
		lockPath: filepath.Join(stateDir, "sessions.lock"),
		stateDir: stateDir,
		timeout:  10 * time.Second,
	}, nil
}

type sessionsFile struct {
	Sessions map[string]SessionState `json:"sessions"`
}

func (s *SessionStore) load() (sessionsFile, error) {
	out := sessionsFile{Sessions: map[string]SessionState{}}
	raw, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return out, nil
		}
		return out, err
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, fmt.Errorf("sessions.json corrupted: %w", err)
	}
	if out.Sessions == nil {
		out.Sessions = map[string]SessionState{}
	}
	return out, nil
}

// withLock 进程锁 + 文件锁双保险执行变更。
func (s *SessionStore) withLock(mutate func(state *sessionsFile) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	release, err := FlockExclusive(s.lockPath, s.timeout)
	if err != nil {
		return err
	}
	defer release()
	state, err := s.load()
	if err != nil {
		return err
	}
	if err := mutate(&state); err != nil {
		return err
	}
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return AtomicWriteFile(s.path, raw, 0o600)
}

// Snapshot 返回会话快照（用于 webhook 匹配与 CLI list）。
func (s *SessionStore) Snapshot() (map[string]SessionState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	release, err := FlockExclusive(s.lockPath, s.timeout)
	if err != nil {
		return nil, err
	}
	defer release()
	state, err := s.load()
	if err != nil {
		return nil, err
	}
	out := make(map[string]SessionState, len(state.Sessions))
	for k, v := range state.Sessions {
		v.CIWorkflowIDs = append([]int64(nil), v.CIWorkflowIDs...)
		out[k] = v
	}
	return out, nil
}

// Upsert 登记或推进会话：新会话登记为 active；已有 active 会话允许 head_sha 前向推进，
// 严禁回拨至历史值（防旧事件干扰，AGENTS.md §二.2）。幂等：同 head_sha 重放仅刷新展示字段。
func (s *SessionStore) Upsert(in SessionRegUpsert) (SessionState, string, error) {
	if err := in.Validate(); err != nil {
		return SessionState{}, "", err
	}
	var result SessionState
	var status string
	err := s.withLock(func(state *sessionsFile) error {
		cur, exists := state.Sessions[in.SessionID]
		if exists && cur.Status == SessionStatusClosed {
			return fmt.Errorf("%s: session %s already terminated, re-register rejected", ErrSessionClosed, in.SessionID)
		}
		in.CIWorkflowIDs = dedupInt64(in.CIWorkflowIDs)
		now := NowRFC3339()
		if exists {
			if in.HeadSHA != cur.HeadSHA {
				for _, h := range cur.HeadHistory {
					if h == in.HeadSHA {
						return fmt.Errorf("%s: head_sha %s is stale (historical)", ErrSessionHeadRewind, truncateBytes(in.HeadSHA, 12))
					}
				}
				cur.HeadHistory = append(cur.HeadHistory, cur.HeadSHA)
				if len(cur.HeadHistory) > 32 {
					cur.HeadHistory = append([]string(nil), cur.HeadHistory[len(cur.HeadHistory)-32:]...)
				}
				cur.HeadSHA = in.HeadSHA
				status = "advanced"
			} else {
				status = "updated"
			}
			cur.RepoID = in.RepoID
			cur.RepoFullName = in.RepoFullName
			cur.PRNumber = in.PRNumber
			cur.CIWorkflowIDs = in.CIWorkflowIDs
			cur.UpdatedAt = now
			state.Sessions[in.SessionID] = cur
			result = cur
			return nil
		}
		fresh := SessionState{
			SessionID:     in.SessionID,
			RepoID:        in.RepoID,
			RepoFullName:  in.RepoFullName,
			PRNumber:      in.PRNumber,
			HeadSHA:       in.HeadSHA,
			CIWorkflowIDs: in.CIWorkflowIDs,
			Status:        SessionStatusActive,
			CreatedAt:     now,
			UpdatedAt:     now,
		}
		state.Sessions[in.SessionID] = fresh
		result = fresh
		status = "registered"
		return nil
	})
	return result, status, err
}

// Close 终局会话（取消/超预算/合并完成）：幂等。
func (s *SessionStore) Close(sessionID string) error {
	return s.withLock(func(state *sessionsFile) error {
		cur, ok := state.Sessions[sessionID]
		if !ok {
			return fmt.Errorf("unknown session %s", sessionID)
		}
		if cur.Status == SessionStatusClosed {
			return nil
		}
		cur.Status = SessionStatusClosed
		cur.UpdatedAt = NowRFC3339()
		state.Sessions[sessionID] = cur
		return nil
	})
}

// MarkWoke 记录唤醒成功事实（计数与最近唤醒时间）。
func (s *SessionStore) MarkWoke(sessionID string) error {
	return s.withLock(func(state *sessionsFile) error {
		cur, ok := state.Sessions[sessionID]
		if !ok {
			return fmt.Errorf("unknown session %s", sessionID)
		}
		cur.WakeCount++
		cur.LastWakeAt = NowRFC3339()
		state.Sessions[sessionID] = cur
		return nil
	})
}

func dedupInt64(in []int64) []int64 {
	seen := map[int64]struct{}{}
	out := make([]int64, 0, len(in))
	for _, v := range in {
		if _, ok := seen[v]; !ok {
			seen[v] = struct{}{}
			out = append(out, v)
		}
	}
	return out
}
