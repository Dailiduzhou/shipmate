package main

// buildexec.go — broker 侧访问 buildexecd 的 unix socket 客户端。
//
// 信任面：会话身份只来自 Broker 自己的会话表；本客户端按会话从受信调度器
// 预置的 {session_id: token} 文件中现读 Bearer token，绝不接受请求体覆盖。
// 协议：POST /v1/builds → 202 {job_id}；GET /v1/builds/{id} → {job,result}。
// 响应严格解码（未知字段即协议错误），结构逐字镜像 internal/builder 的
// JobState/BuildResult；错误信息不回显 token 或响应原文。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/Dailiduzhou/shipmate/cmd/broker/mcp"
)

var (
	// ErrBuildExecUnavailable 表示 buildexecd 未配置/不可达/超时。
	ErrBuildExecUnavailable = errors.New("buildexecd unavailable")
	// ErrBuildExecAuth 表示会话在 buildexecd 侧无 token 或 token 被拒。
	ErrBuildExecAuth = errors.New("buildexecd auth rejected")
	// ErrBuildExecRejected 表示 buildexecd 拒绝入参（未知快照/preset 等）。
	ErrBuildExecRejected = errors.New("buildexecd rejected request")
	// ErrBuildExecProtocol 表示响应不符合契约（字段漂移/非法 job_id）。
	ErrBuildExecProtocol = errors.New("buildexecd protocol error")
)

var (
	jobIDRe      = regexp.MustCompile(`^[0-9a-f]{64}$`)
	idemKeyRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
	presetNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
)

const (
	maxBuildExecBody = 1 << 20
	buildPollFirst   = time.Second
	buildPollEvery   = 2 * time.Second
)

// BuildCheckView 是单项契约检查结论。
type BuildCheckView struct {
	Check      string `json:"check"`
	Passed     bool   `json:"passed"`
	Expected   string `json:"expected"`
	Actual     string `json:"actual"`
	DurationMS int64  `json:"duration_ms"`
}

// JobView 是 sandbox.build 的对外结论。
type JobView struct {
	JobID    string
	Status   string
	ExitCode int
	ErrCode  string
	Message  string
	Checks   []BuildCheckView
	LogTail  string
}

// BuildExecClient 是 buildexecd unix socket 的窄客户端。
type BuildExecClient struct {
	socketPath   string
	sessionsFile string
	http         *http.Client
}

// NewBuildExecClient 构造客户端；socket 与 sessions 文件都必须非空。
func NewBuildExecClient(socketPath, sessionsFile string) (*BuildExecClient, error) {
	if strings.TrimSpace(socketPath) == "" || strings.TrimSpace(sessionsFile) == "" {
		return nil, errors.New("buildexecd client requires socket path and sessions file")
	}
	if _, err := loadBuildTokens(sessionsFile); err != nil {
		return nil, err
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	transport := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", socketPath)
		},
		ResponseHeaderTimeout: 10 * time.Second,
	}
	return &BuildExecClient{
		socketPath:   socketPath,
		sessionsFile: sessionsFile,
		http: &http.Client{
			Transport: transport,
			Timeout:   15 * time.Second,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

// loadBuildTokens 严格读取 {session_id: token} 文件（镜像 buildexecd 校验）。
func loadBuildTokens(path string) (map[string]string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read buildexecd sessions file: %w", err)
	}
	var tokens map[string]string
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&tokens); err != nil {
		return nil, errors.New("buildexecd sessions file must be a JSON object of session tokens")
	}
	var trailing json.RawMessage
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, errors.New("buildexecd sessions file has trailing data")
	}
	if len(tokens) == 0 {
		return nil, errors.New("buildexecd sessions file is empty")
	}
	for session, token := range tokens {
		if strings.TrimSpace(session) == "" || len(token) < 16 {
			return nil, errors.New("buildexecd sessions file has empty session or short token")
		}
	}
	return tokens, nil
}

func (c *BuildExecClient) token(sessionID string) (string, error) {
	tokens, err := loadBuildTokens(c.sessionsFile)
	if err != nil {
		return "", ErrBuildExecUnavailable
	}
	token, ok := tokens[sessionID]
	if !ok {
		return "", ErrBuildExecAuth
	}
	return token, nil
}

type buildSubmitRequest struct {
	SnapshotID     string `json:"snapshot_id"`
	Preset         string `json:"preset"`
	IdempotencyKey string `json:"idempotency_key"`
}

// Submit 登记作业并返回 job_id。
func (c *BuildExecClient) Submit(ctx context.Context, sessionID, snapshotID, preset, idempotencyKey string) (string, error) {
	switch {
	case !idemKeyRe.MatchString(idempotencyKey):
		return "", fmt.Errorf("%w: invalid idempotency key", ErrBuildExecRejected)
	case !presetNameRe.MatchString(preset):
		return "", fmt.Errorf("%w: invalid preset", ErrBuildExecRejected)
	case strings.TrimSpace(snapshotID) == "":
		return "", fmt.Errorf("%w: invalid snapshot", ErrBuildExecRejected)
	}
	token, err := c.token(sessionID)
	if err != nil {
		return "", err
	}
	body, _ := json.Marshal(buildSubmitRequest{SnapshotID: snapshotID, Preset: preset, IdempotencyKey: idempotencyKey})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://buildexecd/v1/builds", bytes.NewReader(body))
	if err != nil {
		return "", ErrBuildExecUnavailable
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return "", ErrBuildExecUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		return "", statusError(resp.StatusCode)
	}
	var out struct {
		JobID string `json:"job_id"`
	}
	if err := decodeBuildJSON(resp.Body, &out); err != nil {
		return "", err
	}
	if !jobIDRe.MatchString(out.JobID) {
		return "", fmt.Errorf("%w: invalid job id", ErrBuildExecProtocol)
	}
	return out.JobID, nil
}

// 响应镜像结构（字段逐字对齐 internal/builder/types.go）。
type buildJobWire struct {
	ID         string    `json:"id"`
	SessionID  string    `json:"session_id"`
	SnapshotID string    `json:"snapshot_id"`
	Preset     string    `json:"preset"`
	Status     string    `json:"status"`
	Stage      string    `json:"stage"`
	ExitCode   int       `json:"exit_code"`
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at"`
	ErrCode    string    `json:"err_code"`
	Message    string    `json:"message"`
}

type buildResultWire struct {
	JobID      string           `json:"job_id"`
	Status     string           `json:"status"`
	Checks     []BuildCheckView `json:"checks"`
	LogTail    []byte           `json:"log_tail"`
	SnapshotID string           `json:"snapshot_id"`
	Preset     string           `json:"preset"`
	ExitCode   int              `json:"exit_code"`
	ErrCode    string           `json:"err_code"`
	Message    string           `json:"message"`
}

type buildStatusWire struct {
	Job    buildJobWire     `json:"job"`
	Result *buildResultWire `json:"result"`
}

// Wait 轮询至终态并返回结论。ctx 到期返回 ErrBuildExecUnavailable。
func (c *BuildExecClient) Wait(ctx context.Context, sessionID, jobID string) (JobView, error) {
	if !jobIDRe.MatchString(jobID) {
		return JobView{}, fmt.Errorf("%w: invalid job id", ErrBuildExecProtocol)
	}
	token, err := c.token(sessionID)
	if err != nil {
		return JobView{}, err
	}
	delay := buildPollFirst
	for {
		view, terminal, err := c.poll(ctx, token, jobID)
		if err != nil {
			return JobView{}, err
		}
		if terminal {
			return view, nil
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return JobView{}, ErrBuildExecUnavailable
		case <-timer.C:
		}
		delay = buildPollEvery
	}
}

func (c *BuildExecClient) poll(ctx context.Context, token, jobID string) (JobView, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://buildexecd/v1/builds/"+jobID, nil)
	if err != nil {
		return JobView{}, false, ErrBuildExecUnavailable
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := c.http.Do(req)
	if err != nil {
		return JobView{}, false, ErrBuildExecUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return JobView{}, false, statusError(resp.StatusCode)
	}
	var wire buildStatusWire
	if err := decodeBuildJSON(resp.Body, &wire); err != nil {
		return JobView{}, false, err
	}
	if wire.Job.ID != jobID {
		return JobView{}, false, fmt.Errorf("%w: job id mismatch", ErrBuildExecProtocol)
	}
	switch wire.Job.Status {
	case "queued", "running":
		return JobView{}, false, nil
	case "succeeded", "failed", "canceled":
	default:
		return JobView{}, false, fmt.Errorf("%w: unknown job status", ErrBuildExecProtocol)
	}
	view := JobView{
		JobID: wire.Job.ID, Status: wire.Job.Status, ExitCode: wire.Job.ExitCode,
		ErrCode: wire.Job.ErrCode, Message: wire.Job.Message,
	}
	if wire.Result != nil {
		view.Checks = wire.Result.Checks
		view.LogTail = string(wire.Result.LogTail)
		view.ExitCode = wire.Result.ExitCode
		if wire.Result.ErrCode != "" {
			view.ErrCode = wire.Result.ErrCode
		}
	}
	return view, true, nil
}

// decodeBuildJSON 严格解码（未知字段/尾随数据即协议错误）。
func decodeBuildJSON(r io.Reader, out any) error {
	dec := json.NewDecoder(io.LimitReader(r, maxBuildExecBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		return fmt.Errorf("%w: response does not match contract", ErrBuildExecProtocol)
	}
	var trailing json.RawMessage
	if err := dec.Decode(&trailing); err != io.EOF {
		return fmt.Errorf("%w: trailing data after response", ErrBuildExecProtocol)
	}
	return nil
}

// statusError 把 buildexecd 状态码映射为 typed error（不含响应原文）。
func statusError(status int) error {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return ErrBuildExecAuth
	case http.StatusBadRequest, http.StatusNotFound, http.StatusConflict:
		return ErrBuildExecRejected
	case http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return ErrBuildExecUnavailable
	default:
		return ErrBuildExecUnavailable
	}
}

// BuildRequests 是 sandbox.build 的受信接线：Submit + Wait 合并为一次阻塞调用，
// 并把 typed error 映射为 MCP 层的状态码/错误码。
type buildRequests struct {
	client *BuildExecClient
}

func (b buildRequests) Build(ctx context.Context, sessionID, snapshotID, preset, idempotencyKey string) (mcp.BuildOutcome, error) {
	jobID, err := b.client.Submit(ctx, sessionID, snapshotID, preset, idempotencyKey)
	if err != nil {
		return mcp.BuildOutcome{}, mapBuildError(err)
	}
	view, err := b.client.Wait(ctx, sessionID, jobID)
	if err != nil {
		return mcp.BuildOutcome{}, mapBuildError(err)
	}
	checks := make([]mcp.BuildCheck, 0, len(view.Checks))
	for _, c := range view.Checks {
		checks = append(checks, mcp.BuildCheck{
			Check: c.Check, Passed: c.Passed, Expected: c.Expected, Actual: c.Actual, DurationMS: c.DurationMS,
		})
	}
	return mcp.BuildOutcome{
		JobID: view.JobID, Status: view.Status, ExitCode: view.ExitCode,
		ErrCode: view.ErrCode, Checks: checks, LogTail: view.LogTail,
	}, nil
}

// mapBuildError 把 buildexecd 客户端错误映射为 MCP 状态码（不回显响应原文）。
func mapBuildError(err error) error {
	switch {
	case errors.Is(err, ErrBuildExecAuth):
		return &mcp.BuildRejection{Status: http.StatusForbidden, Code: "ERR_AUTH_INVALID"}
	case errors.Is(err, ErrBuildExecRejected):
		return &mcp.BuildRejection{Status: http.StatusBadRequest, Code: "ERR_SCHEMA_STRICT"}
	default:
		return &mcp.BuildRejection{Status: http.StatusServiceUnavailable, Code: "ERR_BUILDEXECD_UNAVAILABLE"}
	}
}
