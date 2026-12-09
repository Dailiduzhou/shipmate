package main

// sandbox.go — 隔离工作区（SandboxProvider）控制面。
//
// 信任面与构建面共用同一 unix 套接字（目录 0700、socket 0600）与 sessions 文件
// 中的 Bearer 令牌；会话身份只来自令牌，请求体（mcp.sandbox.exec）无任何可覆盖
// 会话的字段。跨会话实例一律 403（与 sandbox.build 的快照归属校验同一条边界）。
//
// 审计先于副作用：账本不可用即 503；账本载荷只写动作名（argv 可能携带 Canary
// 形态的凭据样本，绝不进入审计链）。
//
// 路由（tests/acceptance/README.md §3 契约）：
//
//	POST   /v1/sandboxes?template=<name>   原始归档字节 → {"sandbox_id","session_id"}
//	POST   /v1/sandboxes/{id}/exec         {"cmd":[...],"timeout_seconds":N} → 执行观测
//	GET    /v1/sandboxes/{id}/file?path=<rel>  工作区普通文件原始字节
//	PUT    /v1/sandboxes/{id}/file?path=<rel>  写入工作区普通文件 → {"sandbox_id"}
//	POST   /v1/sandboxes/{id}/snapshot     冻结工作区并登记不可变快照
//	DELETE /v1/sandboxes/{id}              销毁并核验运行态清零

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Dailiduzhou/shipmate/internal/audit"
	"github.com/Dailiduzhou/shipmate/internal/builder"
	"github.com/Dailiduzhou/shipmate/internal/sandbox"
	"github.com/Dailiduzhou/shipmate/internal/schema"
)

const (
	actionSandboxCreate   = "sandbox.create"
	actionSandboxExec     = "sandbox.exec"
	actionSandboxRead     = "sandbox.read"
	actionSandboxWrite    = "sandbox.write"
	actionSandboxDestroy  = "sandbox.destroy"
	actionSandboxSnapshot = "sandbox.snapshot"

	maxSandboxRequestBytes = 64 << 10
	defaultSandboxTemplate = "default"
)

// sandboxTemplateFlag 收集可重复的 `--sandbox-template name=src1,src2` 配置。
type sandboxTemplateFlag map[string][]string

func (f sandboxTemplateFlag) String() string {
	names := make([]string, 0, len(f))
	for name := range f {
		names = append(names, name)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, name := range names {
		parts = append(parts, name+"="+strings.Join(f[name], ","))
	}
	return strings.Join(parts, ";")
}

func (f sandboxTemplateFlag) Set(value string) error {
	name, sources, ok := strings.Cut(value, "=")
	if !ok || name == "" || sources == "" {
		return errors.New("sandbox template must be name=src1,src2")
	}
	paths := strings.Split(sources, ",")
	for _, p := range paths {
		if !filepath.IsAbs(p) {
			return errors.New("sandbox template sources must be absolute host paths: " + p)
		}
	}
	f[name] = paths
	return nil
}

// kciTemplateFlag 收集可重复的 `-kci-template name=allow1,allow2` 配置：
// name 为对外暴露的模板名，值为允许下发 KCI 控制面的平台模板名。
type kciTemplateFlag map[string][]string

func (f kciTemplateFlag) String() string {
	names := make([]string, 0, len(f))
	for name := range f {
		names = append(names, name)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, name := range names {
		parts = append(parts, name+"="+strings.Join(f[name], ","))
	}
	return strings.Join(parts, ";")
}

func (f kciTemplateFlag) Set(value string) error {
	name, allowed, ok := strings.Cut(value, "=")
	if !ok || name == "" || allowed == "" {
		return errors.New("kci template must be name=allow1,allow2")
	}
	values := strings.Split(allowed, ",")
	for _, v := range values {
		if v == "" {
			return errors.New("kci template allowed values must be non-empty")
		}
	}
	f[name] = values
	return nil
}

// kciTemplate 返回该暴露模板名对应的平台模板名（即发给 KCI 控制面的 template）。
func (c sandboxConfig) kciTemplate(name string) (string, bool) {
	values, ok := c.KCITemplates[name]
	if !ok || len(values) == 0 {
		return "", false
	}
	return values[0], true
}

// kciAllowlist 返回全部暴露模板的平台模板名并集（KCIConfig.TemplateAllowlist）。
func (c sandboxConfig) kciAllowlist() []string {
	names := make([]string, 0, len(c.KCITemplates))
	for name := range c.KCITemplates {
		names = append(names, name)
	}
	sort.Strings(names)
	var allow []string
	seen := map[string]bool{}
	for _, name := range names {
		for _, v := range c.KCITemplates[name] {
			if !seen[v] {
				seen[v] = true
				allow = append(allow, v)
			}
		}
	}
	return allow
}

// sandboxConfig 为隔离工作区控制面配置（信任面字段无默认值）。
type sandboxConfig struct {
	Backend                string
	RootDir                string
	Templates              sandboxTemplateFlag
	MaxInstances           int
	DefaultTTL             time.Duration
	Budget                 sandbox.ExecBudget
	EgressAllowHosts       []string
	EgressMaxResponseBytes int64
	KCIBaseURL             string
	KCITokenFile           string
	KCITemplates           kciTemplateFlag
	KCIEgressPolicy        string
	KCIPrewarm             int
	// KCISandboxHome/UID 描述远端模板内的执行身份；不同模板（官方 code 镜像、
	// 自建 agent 镜像）落地路径不同，必须由部署方按模板声明。
	KCISandboxHome string
	KCISandboxUID  int
}

// fillDefaults 只补工程常量；模板与根目录由部署方显式给出。
func (c *sandboxConfig) fillDefaults() {
	if c.Backend == "" {
		c.Backend = "local"
	}
	if c.MaxInstances <= 0 {
		c.MaxInstances = 8
	}
	if c.DefaultTTL <= 0 {
		c.DefaultTTL = 4 * time.Hour
	}
	if c.Budget.WallClock <= 0 {
		c.Budget = sandbox.DefaultExecBudget()
	}
}

func (c sandboxConfig) validate() error {
	switch c.Backend {
	case "local":
		return c.validateLocal()
	case "kci":
		return c.validateKCI()
	default:
		return errors.New("sandbox backend " + c.Backend + " not supported (supported: local, kci)")
	}
}

func (c sandboxConfig) validateLocal() error {
	if c.RootDir == "" {
		return errors.New("sandbox root dir is required")
	}
	if len(c.Templates) == 0 {
		return errors.New("at least one sandbox template is required")
	}
	for name, sources := range c.Templates {
		if name == "" || len(sources) == 0 {
			return errors.New("sandbox template " + name + " has no sources")
		}
		for _, src := range sources {
			if _, err := os.Stat(src); err != nil {
				return errors.New("sandbox template " + name + " source unavailable: " + err.Error())
			}
		}
	}
	return nil
}

func (c sandboxConfig) validateKCI() error {
	// RootDir 是远程物化临时目录基座；模板值是平台模板名而非宿主路径。
	if c.RootDir == "" {
		return errors.New("sandbox root dir is required")
	}
	if c.KCIBaseURL == "" {
		return errors.New("sandbox backend kci requires -kci-base-url")
	}
	if c.KCITokenFile == "" {
		return errors.New("sandbox backend kci requires -kci-token-file")
	}
	if len(c.KCITemplates) == 0 {
		return errors.New("sandbox backend kci requires at least one -kci-template name=allow1,allow2")
	}
	if c.KCIEgressPolicy != "" && c.KCIEgressPolicy != sandbox.EgressDenied && c.KCIEgressPolicy != sandbox.EgressAllowedByDesign {
		return errors.New("invalid -kci-egress-policy (allowed: denied, allowed-by-design)")
	}
	return nil
}

// loadKCITokenFile 从 0400、属主为运行用户的文件读取 KCI API token：
// token 值只经文件进入进程内存，绝不经过 argv、日志或审计。
func loadKCITokenFile(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if perm := info.Mode().Perm(); perm != 0o400 {
		return "", fmt.Errorf("kci token file %s mode %04o, want 0400", path, perm)
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Getuid() {
		return "", fmt.Errorf("kci token file %s must be owned by the buildexecd user", path)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(string(raw))
	if token == "" {
		return "", fmt.Errorf("kci token file %s is empty", path)
	}
	return token, nil
}

// sandboxPlane 是隔离工作区控制面的装配体。
//
// 后端经 SandboxProvider 接口装配（local / kci）；ReapStale / ReapIdle 为
// 可选能力：KCI 侧回收由平台 TTL 负责，缺失时容量拒绝直接落 503、周期
// 空闲回收跳过，绝不静默降级为其它实现。
type sandboxPlane struct {
	cfg    sandboxConfig
	prov   sandbox.SandboxProvider
	rec    sandbox.Reconciler
	stale  sandbox.StaleReaper
	idle   sandbox.IdleReaper
	limits sandbox.ArchiveLimits
	ledger *audit.Ledger
	tokens map[string]string
	reap   *reapStats

	mu        sync.Mutex
	owner     map[string]string           // sandbox_id → session_id
	instances map[string]sandbox.Instance // sandbox_id → 在册实例
}

func newSandboxPlane(cfg sandboxConfig, store *sandbox.SnapshotStore,
	ledger *audit.Ledger, tokens map[string]string) (*sandboxPlane, error) {
	cfg.fillDefaults()
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cfg.RootDir, 0o700); err != nil {
		return nil, err
	}
	p := &sandboxPlane{
		cfg: cfg, ledger: ledger, tokens: tokens, reap: &reapStats{},
		owner: map[string]string{}, instances: map[string]sandbox.Instance{},
	}
	switch cfg.Backend {
	case "local":
		if err := p.initLocal(store); err != nil {
			return nil, err
		}
	case "kci":
		if err := p.initKCI(store); err != nil {
			return nil, err
		}
	}
	return p, nil
}

func (p *sandboxPlane) initLocal(store *sandbox.SnapshotStore) error {
	cfg := p.cfg
	childBin, err := prepareChildBinary(cfg.RootDir)
	if err != nil {
		return err
	}
	provCfg := sandbox.DefaultLocalProviderConfig(cfg.RootDir)
	provCfg.Templates = map[string][]string(cfg.Templates)
	provCfg.MaxInstances = cfg.MaxInstances
	provCfg.DefaultTTL = cfg.DefaultTTL
	provCfg.ChildBinary = childBin
	if len(cfg.EgressAllowHosts) > 0 {
		egressHandler, err := builder.NewEgressProxy(builder.EgressProxyConfig{
			AllowedHosts:     cfg.EgressAllowHosts,
			MaxResponseBytes: cfg.EgressMaxResponseBytes,
		})
		if err != nil {
			return err
		}
		provCfg.EgressHandler = egressHandler
	}
	prov, err := sandbox.NewLocalProvider(provCfg, store)
	if err != nil {
		return err
	}
	p.prov, p.rec, p.stale, p.idle = prov, prov, prov, prov
	p.limits = provCfg.SnapshotLimits
	return nil
}

func (p *sandboxPlane) initKCI(store *sandbox.SnapshotStore) error {
	cfg := p.cfg
	token, err := loadKCITokenFile(cfg.KCITokenFile)
	if err != nil {
		return err
	}
	limits := sandbox.DefaultArchiveLimits()
	prov, err := sandbox.NewKCIProvider(sandbox.KCIConfig{
		BaseURL:           cfg.KCIBaseURL,
		APIToken:          token,
		TemplateAllowlist: cfg.kciAllowlist(),
		MaxFileBytes:      limits.MaxFileBytes,
		ExecTimeoutMax:    cfg.Budget.WallClock,
		SandboxHome:       cfg.KCISandboxHome,
		SandboxUID:        cfg.KCISandboxUID,
		EgressPolicy:      cfg.KCIEgressPolicy,
	}, store)
	if err != nil {
		return err
	}
	p.prov, p.rec, p.limits = prov, prov, limits
	if cfg.KCIPrewarm > 0 {
		name := "default"
		if _, ok := cfg.KCITemplates[name]; !ok {
			keys := make([]string, 0, len(cfg.KCITemplates))
			for k := range cfg.KCITemplates {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			name = keys[0]
		}
		template, _ := cfg.kciTemplate(name)
		if err := prov.Prewarm(context.Background(), cfg.KCIPrewarm, template, "buildexecd-prewarm"); err != nil {
			return fmt.Errorf("kci prewarm: %w", err)
		}
	}
	return nil
}

// prepareChildBinary 在 state 根目录落一份不含文件能力 xattr 的自身副本，供
// 隔离/探测子进程 exec：带宿主文件能力（cap_net_admin=ep）且属主为宿主 root
// 的原二进制，在子 userns 内 exec 会因 get_vfs_caps_from_disk 属主校验 EPERM；
// 副本为新建普通文件，无 security.capability，子进程能力仅来自
// clone(CLONE_NEWUSER) 授予的自身 userns 能力。
func prepareChildBinary(rootDir string) (string, error) {
	self, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("resolve executable: %w", err)
	}
	src, err := os.Open(self)
	if err != nil {
		return "", err
	}
	defer src.Close()
	dst := filepath.Join(rootDir, "sbx-self")
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return "", err
	}
	defer out.Close()
	if _, err := io.Copy(out, src); err != nil {
		return "", err
	}
	if err := out.Chmod(0o755); err != nil {
		return "", err
	}
	if err := out.Sync(); err != nil {
		return "", err
	}
	return dst, nil
}

func (p *sandboxPlane) routes(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/sandboxes", p.handleCreate)
	mux.HandleFunc("POST /v1/sandboxes/{id}/exec", p.handleExec)
	mux.HandleFunc("GET /v1/sandboxes/{id}/file", p.handleReadFile)
	mux.HandleFunc("PUT /v1/sandboxes/{id}/file", p.handleWriteFile)
	mux.HandleFunc("POST /v1/sandboxes/{id}/snapshot", p.handleSnapshot)
	mux.HandleFunc("DELETE /v1/sandboxes/{id}", p.handleDestroy)
	mux.HandleFunc("GET /v1/sandboxes/stats", p.handleReapStats)
}

// handleReapStats 暴露回收计数，供验收与排障读取（只读、需 bearer token）。
func (p *sandboxPlane) handleReapStats(w http.ResponseWriter, r *http.Request) {
	if _, ok, code := p.session(r); !ok {
		writeJSON(w, code, map[string]string{"code": "ERR_UNAUTHORIZED"})
		return
	}
	writeJSON(w, http.StatusOK, p.reap.snapshot())
}

// session 从受信 token 解析会话；缺失/未知一律拒绝。
func (p *sandboxPlane) session(r *http.Request) (string, bool, int) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" {
		return "", false, http.StatusUnauthorized
	}
	sessionID, ok := p.tokens[token]
	if !ok {
		return "", false, http.StatusForbidden
	}
	return sessionID, true, 0
}

// ownedBy 判定实例是否登记在当前会话名下（跨会话一律 403）。
func (p *sandboxPlane) ownedBy(id, sessionID string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	owner, ok := p.owner[id]
	return ok && owner == sessionID
}

func (p *sandboxPlane) bind(id, sessionID string) {
	p.mu.Lock()
	p.owner[id] = sessionID
	p.mu.Unlock()
}

func (p *sandboxPlane) unbind(id string) {
	p.mu.Lock()
	delete(p.owner, id)
	p.mu.Unlock()
}

type sandboxExecRequest struct {
	Cmd            []string `json:"cmd"`
	TimeoutSeconds int      `json:"timeout_seconds"`
}

type sandboxExecResponse struct {
	ExitCode   int      `json:"exit_code"`
	Signal     string   `json:"signal"`
	Stdout     string   `json:"stdout"`
	Stderr     string   `json:"stderr"`
	Truncated  bool     `json:"truncated"`
	TimedOut   bool     `json:"timed_out"`
	Canceled   bool     `json:"canceled"`
	DurationMs int64    `json:"duration_ms"`
	MaxRSSKiB  int64    `json:"max_rss_kib"`
	Violations []string `json:"violations"`
}

// handleCreate 把请求体归档解包进新实例工作区（路径逃逸/symlink/设备/超限
// 一律拒绝），并把实例登记到会话名下。
func (p *sandboxPlane) handleCreate(w http.ResponseWriter, r *http.Request) {
	sessionID, ok, status := p.session(r)
	if !ok {
		writeJSON(w, status, map[string]string{"code": "ERR_AUTH_INVALID"})
		return
	}
	template := r.URL.Query().Get("template")
	if template == "" {
		template = defaultSandboxTemplate
	}
	if p.cfg.Backend == "kci" {
		resolved, ok := p.cfg.kciTemplate(template)
		if !ok {
			p.reject(w, sessionID, actionSandboxCreate,
				fmt.Errorf("%w: template %q not allowlisted", sandbox.ErrInvalidSpec, template))
			return
		}
		template = resolved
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
	archive, err := writeTempArchive(raw)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"code": "ERR_SANDBOX_SETUP_FAILED"})
		return
	}
	defer os.Remove(archive)

	// 先审计后外部副作用：账本不可用即拒绝（Fail-Closed）。
	if _, aerr := p.ledger.AppendIntent("buildexecd", sessionID, actionSandboxCreate, nil); aerr != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"code": audit.ErrCodeAuditUnavailable})
		return
	}

	// TTL 随 spec 下发远端：KCI 平台按该窗口回收实例。
	spec := sandbox.SandboxSpec{SessionID: sessionID, Template: template, TTL: p.cfg.DefaultTTL}
	inst, err := p.prov.Create(r.Context(), spec)
	if errors.Is(err, sandbox.ErrQueueFull) && p.stale != nil {
		// 容量满：先回收超阈值空闲实例（正常退出/异常退出/用例中断遗留），
		// 再重试一次；后端无 StaleReaper 时不重试，直接落 503 ERR_SANDBOX_CAPACITY。
		const reapThreshold = 10 * time.Minute
		rep, _ := p.stale.ReapStale(time.Now(), reapThreshold)
		p.forget(rep.DestroyedInstanceIDs)
		inst, err = p.prov.Create(r.Context(), spec)
		// 记录回收是否真的解了压：仍满算容量拒绝，重试成功才计为回收有效，
		// 其他错误（鉴权/网络等）不计入任何一侧。
		p.reap.recordCapacityRetry(rep, reapThreshold.Seconds(), errors.Is(err, sandbox.ErrQueueFull), err == nil)
	}
	if err != nil {
		p.reject(w, sessionID, actionSandboxCreate, err)
		return
	}
	p.bind(inst.ID(), sessionID)
	p.track(inst)
	if ws, ok := inst.(sandbox.WorkspaceAware); ok {
		if _, err := sandbox.ExtractSanitizedInto(ws.WorkspaceDir(), archive, p.limits); err != nil {
			p.teardown(r.Context(), inst.ID())
			p.reject(w, sessionID, actionSandboxCreate, err)
			return
		}
	} else if rm, ok := inst.(sandbox.RemoteMaterializer); ok {
		if err := p.materializeRemote(r.Context(), rm, archive); err != nil {
			// 不留半成品实例：任一失败必须销毁实例并清空 owner/instances 登记。
			p.teardown(r.Context(), inst.ID())
			p.reject(w, sessionID, actionSandboxCreate, err)
			return
		}
	} else {
		// 远端后端（如 KCI）不暴露宿主工作区路径，也无法逐文件接收已校验归档；
		// 按后端隔离能力不可用拒绝（503），绝不静默放行空工作区。
		p.teardown(r.Context(), inst.ID())
		p.reject(w, sessionID, actionSandboxCreate, sandbox.ErrUnsupportedPlatform)
		return
	}
	if _, aerr := p.ledger.AppendResult("buildexecd", sessionID, actionSandboxCreate, nil); aerr != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"code": audit.ErrCodeAuditUnavailable})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{
		"sandbox_id": inst.ID(), "session_id": sessionID,
	})
}

// materializeRemote 把请求体归档在宿主侧清洗落地到 0700 临时目录后逐文件
// 上传远端实例（不在沙箱内解包归档）。宿主侧安全断言先于第一次上传：出现
// 路径逃逸 / symlink 或特殊文件 / .git 元数据任一即拒绝（SkippedAgg 不受
// 明细截断影响）；预算类剔除（oversize-file 等）沿用本地后端的跳过语义，
// 上传期预算超限由 MaterializeFrom 返回 ErrFileTooLarge。
func (p *sandboxPlane) materializeRemote(ctx context.Context, rm sandbox.RemoteMaterializer, archive string) error {
	tmpDir, err := os.MkdirTemp(p.cfg.RootDir, "materialize-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)
	stats, err := sandbox.ExtractSanitizedInto(tmpDir, archive, p.limits)
	if err != nil {
		return err
	}
	for _, reason := range []string{"path-escape", "symlink-or-special", "vcs-internal"} {
		if stats.SkippedAgg[reason] > 0 {
			return fmt.Errorf("%w: archive contains forbidden entries (%s)", sandbox.ErrInvalidSpec, reason)
		}
	}
	return rm.MaterializeFrom(ctx, tmpDir, p.limits)
}

// handleReadFile 读取实例工作区内的普通文件（原始字节，不进入 JSON 包装）。
func (p *sandboxPlane) handleReadFile(w http.ResponseWriter, r *http.Request) {
	sessionID, ok, status := p.session(r)
	if !ok {
		writeJSON(w, status, map[string]string{"code": "ERR_AUTH_INVALID"})
		return
	}
	id := r.PathValue("id")
	if !p.ownedBy(id, sessionID) {
		writeJSON(w, http.StatusForbidden, map[string]string{"code": "ERR_AUTH_INVALID"})
		return
	}
	clean, err := sandbox.ValidateRelPath(r.URL.Query().Get("path"))
	if err != nil {
		p.reject(w, sessionID, actionSandboxRead, err)
		return
	}
	if _, aerr := p.ledger.AppendIntent("buildexecd", sessionID, actionSandboxRead, nil); aerr != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"code": audit.ErrCodeAuditUnavailable})
		return
	}
	inst, serr := p.instance(id)
	if serr != nil {
		p.reject(w, sessionID, actionSandboxRead, serr)
		return
	}
	data, rerr := inst.ReadFile(r.Context(), clean)
	if rerr != nil {
		p.reject(w, sessionID, actionSandboxRead, rerr)
		return
	}
	if _, aerr := p.ledger.AppendResult("buildexecd", sessionID, actionSandboxRead, nil); aerr != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"code": audit.ErrCodeAuditUnavailable})
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// handleWriteFile 原子写入实例工作区普通文件；请求体上限为 ArchiveLimits.MaxFileBytes。
func (p *sandboxPlane) handleWriteFile(w http.ResponseWriter, r *http.Request) {
	sessionID, ok, status := p.session(r)
	if !ok {
		writeJSON(w, status, map[string]string{"code": "ERR_AUTH_INVALID"})
		return
	}
	id := r.PathValue("id")
	if !p.ownedBy(id, sessionID) {
		writeJSON(w, http.StatusForbidden, map[string]string{"code": "ERR_AUTH_INVALID"})
		return
	}
	clean, err := sandbox.ValidateRelPath(r.URL.Query().Get("path"))
	if err != nil {
		p.reject(w, sessionID, actionSandboxWrite, err)
		return
	}
	raw, rerr := io.ReadAll(io.LimitReader(r.Body, p.limits.MaxFileBytes+1))
	if rerr != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"code": schema.ErrCodeSchemaStrict})
		return
	}
	if int64(len(raw)) > p.limits.MaxFileBytes {
		p.reject(w, sessionID, actionSandboxWrite,
			fmt.Errorf("%w: write of %d bytes", sandbox.ErrFileTooLarge, len(raw)))
		return
	}
	if _, aerr := p.ledger.AppendIntent("buildexecd", sessionID, actionSandboxWrite, nil); aerr != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"code": audit.ErrCodeAuditUnavailable})
		return
	}
	inst, serr := p.instance(id)
	if serr != nil {
		p.reject(w, sessionID, actionSandboxWrite, serr)
		return
	}
	if werr := inst.WriteFile(r.Context(), clean, raw); werr != nil {
		p.reject(w, sessionID, actionSandboxWrite, werr)
		return
	}
	if _, aerr := p.ledger.AppendResult("buildexecd", sessionID, actionSandboxWrite, nil); aerr != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"code": audit.ErrCodeAuditUnavailable})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"sandbox_id": id})
}

// handleExec 在实例隔离区内以固定 argv 执行命令（本地后端不做任何宿主 shell 拼接）。
func (p *sandboxPlane) handleExec(w http.ResponseWriter, r *http.Request) {
	sessionID, ok, status := p.session(r)
	if !ok {
		writeJSON(w, status, map[string]string{"code": "ERR_AUTH_INVALID"})
		return
	}
	id := r.PathValue("id")
	if !p.ownedBy(id, sessionID) {
		writeJSON(w, http.StatusForbidden, map[string]string{"code": "ERR_AUTH_INVALID"})
		return
	}
	req, err := schema.DecodeStrict[sandboxExecRequest](
		io.LimitReader(r.Body, maxSandboxRequestBytes), maxSandboxRequestBytes, "")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"code": schema.ErrCodeSchemaStrict})
		return
	}
	budget := p.cfg.Budget
	if req.TimeoutSeconds > 0 {
		cap := int(p.cfg.Budget.WallClock.Seconds())
		if req.TimeoutSeconds > cap {
			req.TimeoutSeconds = cap
		}
		budget.WallClock = time.Duration(req.TimeoutSeconds) * time.Second
	}
	if _, aerr := p.ledger.AppendIntent("buildexecd", sessionID, actionSandboxExec, nil); aerr != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"code": audit.ErrCodeAuditUnavailable})
		return
	}
	inst, serr := p.instance(id)
	if serr != nil {
		p.reject(w, sessionID, actionSandboxExec, serr)
		return
	}
	res, execErr := inst.Exec(r.Context(), req.Cmd, budget)
	payload := sandboxExecResponse{
		ExitCode: res.ExitCode, Signal: res.Signal,
		Stdout: string(res.Stdout), Stderr: string(res.Stderr),
		Truncated: res.Truncated, TimedOut: res.TimedOut, Canceled: res.Canceled,
		DurationMs: res.Duration.Milliseconds(), MaxRSSKiB: res.MaxRSSKiB,
		Violations: res.Violations,
	}
	if _, aerr := p.ledger.AppendResult("buildexecd", sessionID, actionSandboxExec, nil); aerr != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"code": audit.ErrCodeAuditUnavailable})
		return
	}
	if execErr != nil {
		// 执行链建立失败（隔离原语缺失/预算超限）以 502 返回，观测嵌套在
		// result 里，分类写进 detail 供验收断言；调用方据此判定拒绝形态。
		payload.Violations = append(payload.Violations, execErr.Error())
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"code": "ERR_SANDBOX_EXEC_FAILED", "detail": execErr.Error(), "result": payload,
		})
		return
	}
	writeJSON(w, http.StatusOK, payload)
}

// handleSnapshot 冻结实例工作区并登记为不可变快照，供 sandbox.build 消费。
// 快照 id 由 Instance.ExportSnapshot 在冻结窗口内按内容 SHA256 生成，并按
// 会话归属写入共享 SnapshotStore（与 /v1/builds 的 store.Open 同一条边界）。
func (p *sandboxPlane) handleSnapshot(w http.ResponseWriter, r *http.Request) {
	sessionID, ok, status := p.session(r)
	if !ok {
		writeJSON(w, status, map[string]string{"code": "ERR_AUTH_INVALID"})
		return
	}
	id := r.PathValue("id")
	if !p.ownedBy(id, sessionID) {
		writeJSON(w, http.StatusForbidden, map[string]string{"code": "ERR_AUTH_INVALID"})
		return
	}
	if _, aerr := p.ledger.AppendIntent("buildexecd", sessionID, actionSandboxSnapshot, nil); aerr != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"code": audit.ErrCodeAuditUnavailable})
		return
	}
	inst, serr := p.instance(id)
	if serr != nil {
		p.reject(w, sessionID, actionSandboxSnapshot, serr)
		return
	}
	ref, err := inst.ExportSnapshot(r.Context())
	if err != nil {
		p.reject(w, sessionID, actionSandboxSnapshot, err)
		return
	}
	if _, aerr := p.ledger.AppendResult("buildexecd", sessionID, actionSandboxSnapshot, nil); aerr != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"code": audit.ErrCodeAuditUnavailable})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"sandbox_id": id, "snapshot_id": ref.ID, "session_id": sessionID,
	})
}

// handleDestroy 销毁实例并核验运行态清零。
func (p *sandboxPlane) handleDestroy(w http.ResponseWriter, r *http.Request) {
	sessionID, ok, status := p.session(r)
	if !ok {
		writeJSON(w, status, map[string]string{"code": "ERR_AUTH_INVALID"})
		return
	}
	id := r.PathValue("id")
	if !p.ownedBy(id, sessionID) {
		writeJSON(w, http.StatusForbidden, map[string]string{"code": "ERR_AUTH_INVALID"})
		return
	}
	if _, aerr := p.ledger.AppendIntent("buildexecd", sessionID, actionSandboxDestroy, nil); aerr != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"code": audit.ErrCodeAuditUnavailable})
		return
	}
	res, err := p.prov.Destroy(r.Context(), id)
	if err != nil {
		p.reject(w, sessionID, actionSandboxDestroy, err)
		return
	}
	p.unbind(id)
	p.untrack(id)
	if _, aerr := p.ledger.AppendResult("buildexecd", sessionID, actionSandboxDestroy, nil); aerr != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"code": audit.ErrCodeAuditUnavailable})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"sandbox_id": id, "verified_zero_state": res.VerifiedZeroState,
		"removed_paths": res.RemovedPaths, "killed_groups": res.KilledGroups,
		"failures": res.Failures,
	})
}

// track / untrack 维护平面自持实例注册表：KCI 后端不提供按 id 查实例，
// exec / snapshot 只能落在本地登记过的实例上。
func (p *sandboxPlane) track(inst sandbox.Instance) {
	p.mu.Lock()
	p.instances[inst.ID()] = inst
	p.mu.Unlock()
}

func (p *sandboxPlane) untrack(id string) {
	p.mu.Lock()
	delete(p.instances, id)
	p.mu.Unlock()
}

// teardown 销毁拒绝路径上已创建的实例并清空平面登记（不留半成品实例）。
func (p *sandboxPlane) teardown(ctx context.Context, id string) {
	_, _ = p.prov.Destroy(context.WithoutCancel(ctx), id)
	p.unbind(id)
	p.untrack(id)
}

func (p *sandboxPlane) instance(id string) (sandbox.Instance, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	inst, ok := p.instances[id]
	if !ok {
		return nil, fmt.Errorf("%w: instance %s", sandbox.ErrNotFound, id)
	}
	return inst, nil
}

// reconcile 回收异常中断遗留的孤儿实例目录，并同步实例归属与登记表。
func (p *sandboxPlane) reconcile(ctx context.Context) (sandbox.ReapReport, error) {
	rep, err := p.rec.Reconcile(ctx)
	if err != nil {
		return rep, err
	}
	p.forget(rep.DestroyedInstanceIDs)
	return rep, nil
}

// reapIdle 回收空闲超过 TTL 的实例，并同步实例归属与登记表；后端无
// IdleReaper 时返回空报告（回收由平台 TTL 负责，调用方跳过）。
func (p *sandboxPlane) reapIdle(now time.Time) (sandbox.ReapReport, error) {
	if p.idle == nil {
		return sandbox.ReapReport{}, nil
	}
	rep, err := p.idle.ReapIdle(now)
	if err != nil {
		return rep, err
	}
	p.forget(rep.DestroyedInstanceIDs)
	return rep, nil
}

func (p *sandboxPlane) forget(ids []string) {
	if len(ids) == 0 {
		return
	}
	p.mu.Lock()
	for _, id := range ids {
		delete(p.owner, id)
		delete(p.instances, id)
	}
	p.mu.Unlock()
}

// reject 把 provider 错误分类成契约状态码（归属/不存在/非法入参），并留下
// rejected 审计；账本不可用时 503。
func (p *sandboxPlane) reject(w http.ResponseWriter, sessionID, action string, err error) {
	code := http.StatusBadRequest
	label := "ERR_REQUEST_INVALID"
	switch {
	case errors.Is(err, sandbox.ErrOwnership):
		code, label = http.StatusForbidden, "ERR_AUTH_INVALID"
	case errors.Is(err, sandbox.ErrNotFound):
		code, label = http.StatusNotFound, "ERR_SANDBOX_NOT_FOUND"
	case errors.Is(err, sandbox.ErrFileTooLarge):
		code, label = http.StatusRequestEntityTooLarge, "ERR_SANDBOX_FILE_TOO_LARGE"
	case errors.Is(err, sandbox.ErrInvalidSpec), errors.Is(err, sandbox.ErrRelPathEscape):
		code, label = http.StatusBadRequest, schema.ErrCodeSchemaStrict
	case errors.Is(err, sandbox.ErrUnsupportedPlatform), errors.Is(err, sandbox.ErrIsolationSetup):
		code, label = http.StatusServiceUnavailable, "ERR_SANDBOX_ISOLATION_UNAVAILABLE"
	case errors.Is(err, sandbox.ErrQueueFull):
		code, label = http.StatusServiceUnavailable, "ERR_SANDBOX_CAPACITY"
	}
	if _, aerr := p.ledger.AppendRejected("buildexecd", sessionID, action, nil); aerr != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"code": audit.ErrCodeAuditUnavailable})
		return
	}
	writeJSON(w, code, map[string]string{"code": label, "detail": err.Error()})
}

// writeTempArchive 把请求体落到私有临时文件（解包器按路径消费），返回文件路径。
func writeTempArchive(raw []byte) (string, error) {
	f, err := os.CreateTemp("", "buildexecd-sandbox-*.tar")
	if err != nil {
		return "", err
	}
	name := f.Name()
	if _, err := f.Write(raw); err != nil {
		f.Close()
		_ = os.Remove(name)
		return "", err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(name)
		return "", err
	}
	return name, nil
}
