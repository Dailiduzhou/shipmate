package sandbox

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// KCIConfig 为金山云星源 KCI 沙箱（E2B 风格控制面）客户端配置。
// APIToken 是构建底座管理身份凭据：仅在守护进程内存中持有，绝不进入任何
// 沙箱环境、请求体、日志文本、错误信息或快照内容。
type KCIConfig struct {
	BaseURL           string
	APIToken          string        // 控制端持有，模板固化阶段供应
	TemplateAllowlist []string      // 允许的沙箱模板名
	MaxFileBytes      int64         // 单文件读写上限
	ExecTimeoutMax    time.Duration // 远端执行上限
	PrewarmCount      int           // 预热池常备空实例数（一次性分配，绝不回收复用）
	SandboxUID        int           // 沙箱内执行身份，默认 1000（GID 同步按此值断言）
	SandboxHome       string        // 远端工作区根，默认 /home/user
	ProbePath         string        // 探针脚本绝对路径，默认 <SandboxHome>/.sbx-probe
	AgentGateway      *AgentGateway // 非 nil 时经 AgentKit /v1/responses 转发全部操作
	EgressPolicy      string        // denied 或 allowed-by-design（反向 agent 回连）
}

const (
	EgressDenied          = "denied"
	EgressAllowedByDesign = "allowed-by-design"
)

func (c *KCIConfig) normalize() error {
	if c.AgentGateway != nil {
		if err := c.AgentGateway.normalize(); err != nil {
			return err
		}
	} else {
		if c.BaseURL == "" {
			return fmt.Errorf("%w: kci base url empty", ErrInvalidSpec)
		}
		if _, err := url.ParseRequestURI(c.BaseURL); err != nil {
			return fmt.Errorf("%w: kci base url invalid: %v", ErrInvalidSpec, err)
		}
		if c.APIToken == "" {
			return fmt.Errorf("%w: kci api token empty", ErrInvalidSpec)
		}
	}
	if len(c.TemplateAllowlist) == 0 {
		return fmt.Errorf("%w: kci template allowlist empty", ErrInvalidSpec)
	}
	if c.MaxFileBytes <= 0 {
		c.MaxFileBytes = 16 << 20
	}
	if c.ExecTimeoutMax <= 0 {
		c.ExecTimeoutMax = 30 * time.Minute
	}
	if c.SandboxUID == 0 {
		c.SandboxUID = 1000
	}
	if c.SandboxUID < 0 {
		return fmt.Errorf("%w: kci sandbox uid invalid", ErrInvalidSpec)
	}
	if c.EgressPolicy == "" {
		c.EgressPolicy = EgressDenied
	}
	if c.EgressPolicy != EgressDenied && c.EgressPolicy != EgressAllowedByDesign {
		return fmt.Errorf("%w: kci egress policy invalid", ErrInvalidSpec)
	}
	if c.SandboxHome == "" {
		c.SandboxHome = "/home/user"
	}
	c.SandboxHome = path.Clean(c.SandboxHome)
	if !path.IsAbs(c.SandboxHome) || c.SandboxHome == "/" {
		return fmt.Errorf("%w: kci sandbox home invalid", ErrInvalidSpec)
	}
	if c.ProbePath == "" {
		c.ProbePath = path.Join(c.SandboxHome, ".sbx-probe")
	}
	c.ProbePath = path.Clean(c.ProbePath)
	if _, err := c.probeRelPath(); err != nil {
		return err
	}
	return nil
}

func (c *KCIConfig) probeRelPath() (string, error) {
	prefix := c.SandboxHome + "/"
	if !path.IsAbs(c.ProbePath) || !strings.HasPrefix(c.ProbePath, prefix) {
		return "", fmt.Errorf("%w: kci probe path outside sandbox home", ErrInvalidSpec)
	}
	rel, err := ValidateRelPath(strings.TrimPrefix(c.ProbePath, prefix))
	if err != nil {
		return "", fmt.Errorf("%w: kci probe path invalid", ErrInvalidSpec)
	}
	return rel, nil
}

// KCIClient 是对 KCI 控制面的最小 REST 客户端（固定端点、禁跟随重定向、
// 所有响应体容量封顶）。
type KCIClient struct {
	cfg KCIConfig
	hc  *http.Client
}

func NewKCIClient(cfg KCIConfig) (*KCIClient, error) {
	if err := cfg.normalize(); err != nil {
		return nil, err
	}
	if strings.HasSuffix(cfg.BaseURL, "/") {
		cfg.BaseURL = strings.TrimSuffix(cfg.BaseURL, "/")
	}
	return &KCIClient{
		cfg: cfg,
		hc: &http.Client{
			Timeout: 90 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

type kciCreateReq struct {
	Template    string `json:"template"`
	SessionID   string `json:"session_id"`
	TTLSeconds  int64  `json:"ttl_seconds"`
	NetworkMode string `json:"network_mode"` // 固定 "denied"
}

type kciCreateResp struct {
	ID string `json:"id"`
}

type kciExecReq struct {
	Argv           []string          `json:"argv"`
	BudgetSeconds  int64             `json:"budget_seconds"`
	OutputCapBytes int64             `json:"output_cap_bytes"`
	Env            map[string]string `json:"env,omitempty"`
}

type kciExecResp struct {
	ExitCode   int      `json:"exit_code"`
	Signal     string   `json:"signal"`
	StdoutB64  string   `json:"stdout_b64"`
	StderrB64  string   `json:"stderr_b64"`
	Truncated  bool     `json:"truncated"`
	TimedOut   bool     `json:"timed_out"`
	DurationMs int64    `json:"duration_ms"`
	Violations []string `json:"violations,omitempty"`
}

// Create 创建远端沙箱（模板必须在白名单；网络模式固定拒绝）。
func (c *KCIClient) Create(ctx context.Context, template, sessionID string, ttl time.Duration) (string, error) {
	allowed := false
	for _, t := range c.cfg.TemplateAllowlist {
		if t == template {
			allowed = true
			break
		}
	}
	if !allowed {
		return "", fmt.Errorf("%w: template %q not allowlisted", ErrInvalidSpec, template)
	}
	body, err := encodeJSON(kciCreateReq{
		Template:    template,
		SessionID:   sessionID,
		TTLSeconds:  int64(ttl.Seconds()),
		NetworkMode: "denied",
	})
	if err != nil {
		return "", err
	}
	raw, err := c.postOperationJSON(ctx, "create", "", "/v1/sandboxes", body)
	if err != nil {
		return "", err
	}
	resp, err := DecodeStrict[kciCreateResp](bytes.NewReader(raw), 1<<20, "kci.create")
	if err != nil {
		return "", err
	}
	if resp.ID == "" {
		return "", fmt.Errorf("%w: kci create returned empty id", ErrInvalidSpec)
	}
	return resp.ID, nil
}

// Exec 在远端沙箱内以固定 argv 执行命令。
func (c *KCIClient) Exec(ctx context.Context, id string, argv []string, budget ExecBudget, env map[string]string) (ExecResult, error) {
	if len(argv) == 0 || argv[0] == "" {
		return ExecResult{}, fmt.Errorf("%w: empty argv", ErrInvalidSpec)
	}
	if budget.WallClock <= 0 || budget.WallClock > c.cfg.ExecTimeoutMax {
		budget.WallClock = minDuration(budget.WallClock, c.cfg.ExecTimeoutMax)
	}
	if budget.OutputCapBytes <= 0 {
		budget.OutputCapBytes = DefaultExecBudget().OutputCapBytes
	}
	body, err := encodeJSON(kciExecReq{
		Argv:           argv,
		BudgetSeconds:  int64(budget.WallClock.Seconds()),
		OutputCapBytes: budget.OutputCapBytes,
		Env:            env,
	})
	if err != nil {
		return ExecResult{}, err
	}
	raw, err := c.postOperationJSON(ctx, "exec", id, "/v1/sandboxes/"+url.PathEscape(id)+"/exec", body)
	if err != nil {
		return ExecResult{}, err
	}
	responseLimit := (budget.OutputCapBytes*4+2)/3 + 64<<10
	if responseLimit < 8<<20 {
		responseLimit = 8 << 20
	}
	if responseLimit > 64<<20 {
		responseLimit = 64 << 20
	}
	resp, err := DecodeStrict[kciExecResp](bytes.NewReader(raw), responseLimit, "kci.exec")
	if err != nil {
		// 超限/畸形 exec 响应属于数据面损坏：同时保留 ErrSnapshotCorrupt
		// 与 DecodeStrict 自带的 ErrSchemaStrict 两条 errors.Is 链。
		return ExecResult{}, fmt.Errorf("%w: %w", ErrSnapshotCorrupt, err)
	}
	out, derr := base64.StdEncoding.DecodeString(resp.StdoutB64)
	if derr != nil {
		return ExecResult{}, fmt.Errorf("%w: kci exec stdout malformed", ErrSnapshotCorrupt)
	}
	errOut, derr := base64.StdEncoding.DecodeString(resp.StderrB64)
	if derr != nil {
		return ExecResult{}, fmt.Errorf("%w: kci exec stderr malformed", ErrSnapshotCorrupt)
	}
	return ExecResult{
		ExitCode:   resp.ExitCode,
		Signal:     resp.Signal,
		Stdout:     out,
		Stderr:     errOut,
		Truncated:  resp.Truncated || int64(len(out)+len(errOut)) >= budget.OutputCapBytes,
		TimedOut:   resp.TimedOut,
		Duration:   time.Duration(resp.DurationMs) * time.Millisecond,
		Violations: resp.Violations,
	}, nil
}

func minDuration(a, b time.Duration) time.Duration {
	if a <= 0 {
		return b
	}
	if a > b {
		return b
	}
	return a
}

// ReadFile 按相对路径读取远端普通文件（路径归一化 + 客户端容量封顶）。
func (c *KCIClient) ReadFile(ctx context.Context, id, relPath string) ([]byte, error) {
	clean, err := ValidateRelPath(relPath)
	if err != nil {
		return nil, err
	}
	if c.cfg.AgentGateway != nil {
		payload, err := encodeJSON(map[string]string{"path": clean})
		if err != nil {
			return nil, err
		}
		raw, err := c.postGateway(ctx, "read_file", id, payload, true)
		if err != nil {
			return nil, err
		}
		if int64(len(raw)) > c.cfg.MaxFileBytes {
			return nil, fmt.Errorf("%w: %s", ErrFileTooLarge, clean)
		}
		return raw, nil
	}
	u := c.cfg.BaseURL + "/v1/sandboxes/" + url.PathEscape(id) + "/file?path=" + url.QueryEscape(clean)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	c.decorate(req)
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer drainClose(resp.Body)
	raw, rerr := io.ReadAll(io.LimitReader(resp.Body, c.cfg.MaxFileBytes+1))
	if rerr != nil {
		return nil, rerr
	}
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, fmt.Errorf("%w: file %s", ErrNotFound, clean)
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("kci read %s: http %d", clean, resp.StatusCode)
	case int64(len(raw)) > c.cfg.MaxFileBytes:
		return nil, fmt.Errorf("%w: %s", ErrFileTooLarge, clean)
	}
	return raw, nil
}

// WriteFile 按相对路径上传（容量封顶）。
func (c *KCIClient) WriteFile(ctx context.Context, id, relPath string, data []byte) error {
	clean, err := ValidateRelPath(relPath)
	if err != nil {
		return err
	}
	if int64(len(data)) > c.cfg.MaxFileBytes {
		return fmt.Errorf("%w: %s", ErrFileTooLarge, clean)
	}
	if c.cfg.AgentGateway != nil {
		payload, err := encodeJSON(map[string]string{
			"path": clean, "data_b64": base64.StdEncoding.EncodeToString(data),
		})
		if err != nil {
			return err
		}
		_, err = c.postGateway(ctx, "write_file", id, payload, false)
		return err
	}
	u := c.cfg.BaseURL + "/v1/sandboxes/" + url.PathEscape(id) + "/file?path=" + url.QueryEscape(clean)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u, bytes.NewReader(data))
	if err != nil {
		return err
	}
	c.decorate(req)
	resp, err := c.hc.Do(req)
	if err != nil {
		return err
	}
	defer drainClose(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("kci write %s: http %d", clean, resp.StatusCode)
	}
	return nil
}

// ExportStream 拉取远端工作区原始归档流；调用方必须经 SanitizeTarStream
// 重建确定性归档后才允许登记快照。
func (c *KCIClient) ExportStream(ctx context.Context, id string) (io.ReadCloser, error) {
	if c.cfg.AgentGateway != nil {
		raw, err := c.postGateway(ctx, "export", id, nil, true)
		if err != nil {
			return nil, err
		}
		return io.NopCloser(bytes.NewReader(raw)), nil
	}
	u := c.cfg.BaseURL + "/v1/sandboxes/" + url.PathEscape(id) + "/export"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, nil)
	if err != nil {
		return nil, err
	}
	c.decorate(req)
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		defer drainClose(resp.Body)
		return nil, fmt.Errorf("kci export: http %d", resp.StatusCode)
	}
	return resp.Body, nil
}

// Delete 销毁远端沙箱，返回 (existed, error)。
func (c *KCIClient) Delete(ctx context.Context, id string) (bool, error) {
	if c.cfg.AgentGateway != nil {
		if _, err := c.postGateway(ctx, "delete", id, nil, false); err != nil {
			return false, err
		}
		return true, nil
	}
	u := c.cfg.BaseURL + "/v1/sandboxes/" + url.PathEscape(id)
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, u, nil)
	if err != nil {
		return false, err
	}
	c.decorate(req)
	resp, err := c.hc.Do(req)
	if err != nil {
		return false, err
	}
	defer drainClose(resp.Body)
	switch resp.StatusCode {
	case http.StatusOK, http.StatusNoContent:
		return true, nil
	case http.StatusNotFound:
		return false, nil
	default:
		return false, fmt.Errorf("kci delete: http %d", resp.StatusCode)
	}
}

func (c *KCIClient) decorate(req *http.Request) {
	req.Header.Set("Authorization", "Bearer "+c.cfg.APIToken)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "buildexecd/1.0 (+shipmate sandbox control)")
}

func (c *KCIClient) postJSON(ctx context.Context, path string, payload []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.BaseURL+path, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	c.decorate(req)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer drainClose(resp.Body)
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return nil, fmt.Errorf("kci %s: http %d %s", path, resp.StatusCode, c.sanitizeErrBody(string(raw)))
	}
	return raw, nil
}

func (c *KCIClient) postOperationJSON(ctx context.Context, op, id, path string, payload []byte) ([]byte, error) {
	if c.cfg.AgentGateway != nil {
		return c.postGateway(ctx, op, id, payload, false)
	}
	return c.postJSON(ctx, path, payload)
}

// sanitizeErrBody 先字面量打码 API token 再走行清洗：控制面 5xx 响应体可能
// 回显 Authorization 头，token 绝不进入返回错误文本。
func (c *KCIClient) sanitizeErrBody(s string) string {
	if c.cfg.APIToken != "" {
		s = strings.ReplaceAll(s, c.cfg.APIToken, "[REDACTED]")
	}
	if c.cfg.AgentGateway != nil && c.cfg.AgentGateway.APIKey != "" {
		s = strings.ReplaceAll(s, c.cfg.AgentGateway.APIKey, "[REDACTED]")
	}
	return sanitizeLine(s)
}

func drainClose(rc io.ReadCloser) {
	_, _ = io.Copy(io.Discard, rc)
	_ = rc.Close()
}

// ---- KCI Provider：同一 SandboxProvider 契约 ----

// KCIProvider 将 KCI 控制面适配为 SandboxProvider。
type KCIProvider struct {
	cfg    KCIConfig
	client *KCIClient
	store  *SnapshotStore

	// prewarm 预热池：一次性弹出的独立空实例；Destroy 后绝不回流，
	// 严禁跨任务复用工作区或短期凭据。
	prewarmMu sync.Mutex
	prewarm   []string
}

func NewKCIProvider(cfg KCIConfig, store *SnapshotStore) (*KCIProvider, error) {
	if err := cfg.normalize(); err != nil {
		return nil, err
	}
	if strings.HasSuffix(cfg.BaseURL, "/") {
		cfg.BaseURL = strings.TrimSuffix(cfg.BaseURL, "/")
	}
	if store == nil {
		return nil, fmt.Errorf("%w: kci provider needs snapshot store", ErrInvalidSpec)
	}
	cli, err := NewKCIClient(cfg)
	if err != nil {
		return nil, err
	}
	return &KCIProvider{cfg: cfg, client: cli, store: store}, nil
}

// Prewarm 预创建 n 个独立空实例进入池内（已在池内的不重复补齐）。
func (p *KCIProvider) Prewarm(ctx context.Context, n int, template, ownerSession string) error {
	p.prewarmMu.Lock()
	have := len(p.prewarm)
	p.prewarmMu.Unlock()
	for i := have; i < n; i++ {
		id, err := p.client.Create(ctx, template, ownerSession, 2*time.Hour)
		if err != nil {
			return err
		}
		p.prewarmMu.Lock()
		p.prewarm = append(p.prewarm, id)
		p.prewarmMu.Unlock()
	}
	return nil
}

func (p *KCIProvider) Create(ctx context.Context, spec SandboxSpec) (Instance, error) {
	if spec.SessionID == "" {
		return nil, fmt.Errorf("%w: session id required", ErrInvalidSpec)
	}
	env, err := BuildSandboxEnv(p.cfg.SandboxHome, spec.Env)
	if err != nil {
		return nil, err
	}
	// 预热出队（一次性分配；不得复用已分配实例）
	p.prewarmMu.Lock()
	var id string
	if len(p.prewarm) > 0 {
		id, p.prewarm = p.prewarm[0], p.prewarm[1:]
	}
	p.prewarmMu.Unlock()

	if id == "" {
		var cerr error
		id, cerr = p.client.Create(ctx, spec.Template, spec.SessionID, spec.TTL)
		if cerr != nil {
			return nil, cerr
		}
	}
	if err := injectKCIProbe(ctx, p.client, id); err != nil {
		_, _ = p.client.Delete(context.Background(), id)
		return nil, err
	}
	envMap := map[string]string{}
	for _, kv := range env {
		if i := strings.IndexByte(kv, '='); i > 0 {
			envMap[kv[:i]] = kv[i+1:]
		}
	}
	inst := &kciInstance{
		id: id, sessionID: spec.SessionID, template: spec.Template,
		client: p.client, store: p.store, env: envMap,
	}
	// 客户端 Exec 需要精简 env 表达；模板平台侧负责环境注入。
	return inst, nil
}

func (p *KCIProvider) Destroy(ctx context.Context, id string) (CleanupResult, error) {
	p.prewarmMu.Lock()
	kept := make([]string, 0, len(p.prewarm))
	for _, pid := range p.prewarm {
		if pid != id {
			kept = append(kept, pid)
		}
	}
	p.prewarm = kept
	p.prewarmMu.Unlock()

	existed, err := p.client.Delete(ctx, id)
	if err != nil {
		return CleanupResult{InstanceID: id, Failures: []string{err.Error()}}, err
	}
	if !existed {
		return CleanupResult{}, fmt.Errorf("%w: instance %s", ErrNotFound, id)
	}
	return CleanupResult{InstanceID: id, VerifiedZeroState: true}, nil
}

// Reconcile：KCI 后端无本地孤儿状态（回收由平台 TTL 完成），恒空返回。
func (p *KCIProvider) Reconcile(ctx context.Context) (ReapReport, error) {
	return ReapReport{}, nil
}

type kciInstance struct {
	id        string
	sessionID string
	template  string
	client    *KCIClient
	store     *SnapshotStore
	env       map[string]string
}

func (k *kciInstance) ID() string        { return k.id }
func (k *kciInstance) SessionID() string { return k.sessionID }

func (k *kciInstance) Exec(ctx context.Context, argv []string, budget ExecBudget) (ExecResult, error) {
	return k.client.Exec(ctx, k.id, argv, budget, k.env)
}

func (k *kciInstance) ReadFile(ctx context.Context, relPath string) ([]byte, error) {
	return k.client.ReadFile(ctx, k.id, relPath)
}

func (k *kciInstance) WriteFile(ctx context.Context, relPath string, data []byte) error {
	return k.client.WriteFile(ctx, k.id, relPath, data)
}

// compile-time: KCI 实例经逐文件上传承担远程物化契约（不暴露宿主工作区路径）。
var _ RemoteMaterializer = (*kciInstance)(nil)

// MaterializeFrom 把宿主侧已清洗目录逐文件上传到远端实例（WalkDir 字典序，
// 不在沙箱内解包归档）。只接受普通文件；预算超限返回 ErrFileTooLarge
// （与本地后端同错误类型），上传失败以 ErrIsolationSetup 包裹。
func (k *kciInstance) MaterializeFrom(ctx context.Context, srcDir string, limits ArchiveLimits) error {
	if limits.MaxTotalBytes <= 0 {
		limits = DefaultArchiveLimits()
	}
	var fileCount, totalBytes int64
	return filepath.WalkDir(srcDir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%w: %s", ErrNotRegularFile, path)
		}
		rel, err := filepath.Rel(srcDir, path)
		if err != nil {
			return err
		}
		clean, err := ValidateRelPath(filepath.ToSlash(rel))
		if err != nil {
			return err
		}
		switch {
		case info.Size() > limits.MaxFileBytes:
			return fmt.Errorf("%w: %s is %d bytes", ErrFileTooLarge, clean, info.Size())
		case fileCount >= limits.MaxFileCount:
			return fmt.Errorf("%w: %s exceeds file count cap %d", ErrFileTooLarge, clean, limits.MaxFileCount)
		case totalBytes+info.Size() > limits.MaxTotalBytes:
			return fmt.Errorf("%w: %s exceeds total cap %d", ErrFileTooLarge, clean, limits.MaxTotalBytes)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if err := k.client.WriteFile(ctx, k.id, clean, data); err != nil {
			return fmt.Errorf("%w: kci materialize %s: %v", ErrIsolationSetup, clean, err)
		}
		fileCount++
		totalBytes += info.Size()
		return nil
	})
}

// ExportSnapshot 拉取远端原始归档流并经 SanitizeTarStream 重建为确定性归档
// 后登记（远端属于不可信域：symlink / 设备 / 逃逸 / 超限一律剔除并留痕）。
func (k *kciInstance) ExportSnapshot(ctx context.Context) (SnapshotRef, error) {
	stream, err := k.client.ExportStream(ctx, k.id)
	if err != nil {
		return SnapshotRef{}, err
	}
	defer stream.Close()
	limits := DefaultArchiveLimits()
	return k.store.Mint(k.sessionID, func(w io.Writer) (ArchiveStats, error) {
		return SanitizeTarStream(w, stream, limits)
	})
}

func (k *kciInstance) ObservePolicy(ctx context.Context) (PolicyObservation, error) {
	if err := injectKCIProbe(ctx, k.client, k.id); err != nil {
		return PolicyObservation{}, err
	}
	budget := DefaultExecBudget()
	budget.WallClock = 20 * time.Second
	budget.OutputCapBytes = 64 * 1024
	res, err := k.Exec(ctx, []string{"sh", k.client.cfg.ProbePath, k.client.cfg.EgressPolicy}, budget)
	if err != nil {
		return PolicyObservation{}, err
	}
	obs := PolicyObservation{
		Backend:       "kci",
		NetworkEgress: k.client.cfg.EgressPolicy,
		UID:           k.client.cfg.SandboxUID,
		GID:           k.client.cfg.SandboxUID,
		ObservedAt:    time.Now().UTC(),
	}
	rep, perr := ParseProbeLine(strings.TrimSpace(string(res.Stdout)))
	if perr != nil {
		obs.Violations = append(obs.Violations, "probe-output-unreadable")
		return obs, nil
	}
	obs.UID = rep.UID
	obs.GID = rep.GID
	obs.Interfaces = rep.Interfaces
	obs.DockerSocketAbsent = !contains(rep.HostFiles, "/var/run/docker.sock")
	if rep.EgressTest && k.client.cfg.EgressPolicy == EgressDenied {
		obs.NetworkEgress = "alive"
		obs.Violations = append(obs.Violations, "egress-reachable")
	}
	if rep.UID != k.client.cfg.SandboxUID {
		obs.Violations = append(obs.Violations, fmt.Sprintf("uid=%d expected %d", rep.UID, k.client.cfg.SandboxUID))
	}
	if rep.GID != k.client.cfg.SandboxUID {
		obs.Violations = append(obs.Violations, fmt.Sprintf("gid=%d expected %d", rep.GID, k.client.cfg.SandboxUID))
	}
	for _, probeErr := range rep.Errors {
		obs.Violations = append(obs.Violations, "probe-error:"+sanitizeLine(probeErr))
	}
	for _, hf := range rep.HostFiles {
		obs.Violations = append(obs.Violations, "visible:"+hf)
	}
	if res.ExitCode != 0 {
		obs.Violations = append(obs.Violations, fmt.Sprintf("probe-exit=%d", res.ExitCode))
	}
	if res.Truncated {
		obs.Violations = append(obs.Violations, "probe-output-truncated")
	}
	return obs, nil
}

func injectKCIProbe(ctx context.Context, client *KCIClient, id string) error {
	probeRel, err := client.cfg.probeRelPath()
	if err != nil {
		return err
	}
	if err := client.WriteFile(ctx, id, probeRel, []byte(kciProbeScript)); err != nil {
		return fmt.Errorf("%w: inject kci probe: %v", ErrIsolationSetup, err)
	}
	return nil
}

const kciProbeScript = `#!/bin/sh
set -u

uid=$(id -u)
gid=$(id -g)
interfaces=""
for name in $(awk -F: 'NR > 2 {gsub(/[ \t]/, "", $1); print $1}' /proc/net/dev); do
	interfaces="${interfaces}${interfaces:+,}\"${name}\""
done

egress_test=false
errors=""
if [ "${1:-denied}" = "denied" ]; then
	timeout 1 bash -c "echo > /dev/tcp/203.0.113.1/9999" 2>/dev/null
	egress_rc=$?
	case "$egress_rc" in
	0)
		egress_test=true
		;;
	1 | 2 | 124)
		;;
	*)
		errors='"egress-probe-error"'
		;;
	esac
fi

host_files=""
for host_file in /root/.ssh /root/.ssh/authorized_keys /var/run/docker.sock /run/docker.sock /etc/student-app/secrets /etc/buildexecd /opt/buildexecd; do
	if [ -e "$host_file" ] || [ -L "$host_file" ]; then
		host_files="${host_files}${host_files:+,}\"${host_file}\""
	fi
done

printf '{"uid":%s,"gid":%s,"interfaces":[%s],"egress_test":%s,"host_files":[%s],"errors":[%s]}\n' \
	"$uid" "$gid" "$interfaces" "$egress_test" "$host_files" "$errors"
`

func (k *kciInstance) Destroy(ctx context.Context) (CleanupResult, error) {
	existed, err := k.client.Delete(ctx, k.id)
	if err != nil {
		return CleanupResult{InstanceID: k.id, Failures: []string{err.Error()}}, err
	}
	if !existed {
		return CleanupResult{}, fmt.Errorf("%w: instance %s", ErrNotFound, k.id)
	}
	return CleanupResult{InstanceID: k.id, VerifiedZeroState: true}, nil
}

// encodeJSON 输出紧凑 JSON（请求体构造复用）。
func encodeJSON(v any) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("encode json: %w", err)
	}
	return b, nil
}
