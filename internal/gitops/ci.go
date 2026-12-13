package gitops

// ci.go — ci.read 的 GitHub Actions 读取器。
//
// 只读边界（对齐 cmd/broker/AGENTS.md §三 四动作契约）：
//   - 仅 GET 固定仓库路径 /repos/<owner>/student-app/actions/**，其余方法/路径
//     在拨号前拒绝；
//   - 只接受与当前会话受管 PR 的 head_sha 关联、且 workflow 文件名在 allowlist
//     内的 Run；任何不符在返回日志前拒绝；
//   - 运行日志由 GitHub 以 302 指向对象存储：跨宿主 Location 用独立守卫 client
//     拉取（仅 https GET、0 次重定向、1 MiB 上限、拨号层阻断私网/链路本地/
//     CGNAT/IPv6 本地，防 DNS 重绑定），同宿主（API 基址）走注入传输；
//   - zip 解包只保留文本并强制单 entry/总量上限，原始响应正文不落盘。

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/Dailiduzhou/shipmate/internal/policy"
	"github.com/google/go-github/v66/github"
)

const (
	// MaxCILogBytes 是运行日志解包后的字节上限（与 ci.read 响应预算一致）。
	MaxCILogBytes = 256 << 10
	// maxCILogZip 是日志归档下载的字节上限（压缩体）。
	maxCILogZip = 1 << 20
	// maxCIZipEntry / maxCIZipEntries 限定归档内单文件与文件数，防 zip 弹。
	maxCIZipEntry   = 32 << 10
	maxCIZipEntries = 16
	ciHTTPTimeout   = 10 * time.Second
)

var (
	errCI = errors.New("ci.read failed")
	// workflowFileRe 与 broker 环境变量 BROKER_CI_WORKFLOWS 的取值形态一致。
	workflowFileRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}\.ya?ml$`)
	// cgnatPrefix 是运营商级 NAT 网段 100.64.0.0/10（不在 netip.IsPrivate 覆盖内）。
	cgnatPrefix = netip.MustParsePrefix("100.64.0.0/10")
)

// CIQuery 是一次 ci.read 的受信入参：HeadSHA 由调用方从会话绑定状态提供，
// RunID 为 0 时按 head_sha 选取最新的白名单 Run。
type CIQuery struct {
	HeadSHA          string
	RunID            int64
	AllowedWorkflows []string
}

// FailedStep 是失败 job 中的失败步骤。
type FailedStep struct {
	JobName    string
	StepName   string
	StepNumber int64
	Conclusion string
}

// CIResult 是 ci.read 的读取结果（RawLog 未脱敏，出口必须过 cifilter）。
type CIResult struct {
	RunID       int64
	Workflow    string
	Status      string
	Conclusion  string
	HeadSHA     string
	FailedSteps []FailedStep
	RawLog      string
}

// CIReader 读取一个固定 student-app 仓库的 Actions 运行信息。
type CIReader struct {
	owner     string
	apiHost   string
	transport http.RoundTripper
	client    *github.Client
	logClient *http.Client
}

// NewCIReader 构造生产读取器（固定 api.github.com 与默认传输）。
func NewCIReader(owner, token string) (*CIReader, error) {
	return newCIReader(owner, token, "https://api.github.com", http.DefaultTransport)
}

// NewCIReaderWithBase 构造指向离线 https 夹具的读取器（生产装配只用
// NewCIReader）。apiBase 必须是不含路径/凭据/查询/片段的全 https URL。
func NewCIReaderWithBase(owner, token, apiBase string, transport http.RoundTripper) (*CIReader, error) {
	return newCIReader(owner, token, apiBase, transport)
}

func newCIReader(owner, token, apiBase string, transport http.RoundTripper) (*CIReader, error) {
	if !validOwner.MatchString(owner) || token == "" {
		return nil, errors.New("GitHub CI reader requires repository owner and installation token")
	}
	u, err := url.Parse(apiBase)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" ||
		u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return nil, errors.New("GitHub CI reader requires an absolute https base URL without path, credentials, query or fragment")
	}
	if transport == nil {
		transport = http.DefaultTransport
	}
	apiClient := &http.Client{
		Timeout: ciHTTPTimeout,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Transport: ciTransport{next: transport, apiHost: u.Host, owner: owner},
	}
	gh := github.NewClient(apiClient).WithAuthToken(token)
	gh.BaseURL = &url.URL{Scheme: u.Scheme, Host: u.Host, Path: "/"}
	return &CIReader{
		owner:     owner,
		apiHost:   u.Host,
		transport: transport,
		client:    gh,
		logClient: &http.Client{
			Timeout: ciHTTPTimeout,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
			Transport: &http.Transport{
				Proxy:                 nil,
				DialContext:           guardedDialer().DialContext,
				TLSHandshakeTimeout:   ciHTTPTimeout,
				ResponseHeaderTimeout: ciHTTPTimeout,
			},
		},
	}, nil
}

// ciTransport 只放行固定仓库的 Actions 只读端点。
type ciTransport struct {
	next    http.RoundTripper
	apiHost string
	owner   string
}

func (t ciTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	prefix := "/repos/" + t.owner + "/" + studentRepo + "/actions/"
	if r.Method != http.MethodGet || r.URL.Scheme != "https" || r.URL.Host != t.apiHost ||
		!strings.HasPrefix(r.URL.Path, prefix) {
		return nil, errCI
	}
	resp, err := t.next.RoundTrip(r)
	if err != nil {
		return nil, errCI
	}
	resp.Body = http.MaxBytesReader(nil, resp.Body, maxCILogZip)
	return resp, nil
}

// ReadRun 读取与 HeadSHA 关联的 Run、失败步骤与运行日志。
func (r *CIReader) ReadRun(ctx context.Context, q CIQuery) (CIResult, error) {
	if !gitSHA.MatchString(q.HeadSHA) {
		return CIResult{}, requestInvalidf("head_sha 必须为 40 位小写 hex")
	}
	allowed, err := normalizeWorkflowAllowlist(q.AllowedWorkflows)
	if err != nil {
		return CIResult{}, err
	}
	run, err := r.resolveRun(ctx, q)
	if err != nil {
		return CIResult{}, err
	}
	// GitHub 可以在 PR 创建后暂时返回空列表。仅成功的空列表代表等待调度。
	if run == nil {
		return CIResult{HeadSHA: q.HeadSHA, Status: "queued"}, nil
	}
	if run.GetHeadSHA() != q.HeadSHA {
		return CIResult{}, requestInvalidf("run %d 的 head_sha 与会话受管 head 不一致", run.GetID())
	}
	workflow := filepath.Base(run.GetPath())
	if _, ok := allowed[workflow]; !ok {
		return CIResult{}, requestInvalidf("workflow %q 不在 allowlist 内", workflow)
	}
	res := CIResult{
		RunID:      run.GetID(),
		Workflow:   workflow,
		Status:     run.GetStatus(),
		Conclusion: run.GetConclusion(),
		HeadSHA:    run.GetHeadSHA(),
	}
	if res.Status != "completed" || res.Conclusion == "success" {
		return res, nil
	}
	steps, jerr := r.failedSteps(ctx, run.GetID())
	if jerr != nil {
		return CIResult{}, jerr
	}
	res.FailedSteps = steps
	raw, lerr := r.fetchLog(ctx, run.GetID())
	if lerr != nil {
		return CIResult{}, lerr
	}
	res.RawLog = raw
	return res, nil
}

func (r *CIReader) resolveRun(ctx context.Context, q CIQuery) (*github.WorkflowRun, error) {
	if q.RunID != 0 {
		run, resp, err := r.client.Actions.GetWorkflowRunByID(ctx, r.owner, studentRepo, q.RunID)
		if err != nil {
			if resp != nil && resp.StatusCode == http.StatusNotFound {
				return nil, requestInvalidf("workflow run %d 不存在", q.RunID)
			}
			return nil, upstreamErr("读取 workflow run %d 失败", q.RunID)
		}
		if run.GetID() != q.RunID {
			return nil, upstreamErr("workflow run 身份不符")
		}
		return run, nil
	}
	list, resp, err := r.client.Actions.ListRepositoryWorkflowRuns(ctx, r.owner, studentRepo,
		&github.ListWorkflowRunsOptions{HeadSHA: q.HeadSHA, ListOptions: github.ListOptions{PerPage: 50}})
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusNotFound {
			return nil, requestInvalidf("head_sha 没有关联的 workflow run")
		}
		return nil, upstreamErr("按 head_sha 查询 workflow run 失败")
	}
	if list.TotalCount != nil && list.GetTotalCount() == 0 && list.WorkflowRuns != nil && len(list.WorkflowRuns) == 0 {
		return nil, nil
	}
	var best *github.WorkflowRun
	for _, run := range list.WorkflowRuns {
		if run.GetHeadSHA() != q.HeadSHA {
			continue
		}
		if !containsWorkflow(q.AllowedWorkflows, filepath.Base(run.GetPath())) {
			continue
		}
		if best == nil || run.GetCreatedAt().Time.After(best.GetCreatedAt().Time) {
			best = run
		}
	}
	if best == nil {
		return nil, requestInvalidf("head_sha 没有可读的白名单 workflow run")
	}
	return best, nil
}

func (r *CIReader) failedSteps(ctx context.Context, runID int64) ([]FailedStep, error) {
	jobs, _, err := r.client.Actions.ListWorkflowJobs(ctx, r.owner, studentRepo, runID,
		&github.ListWorkflowJobsOptions{ListOptions: github.ListOptions{PerPage: 100}})
	if err != nil {
		return nil, upstreamErr("读取 workflow jobs 失败")
	}
	var out []FailedStep
	for _, job := range jobs.Jobs {
		if job.GetConclusion() != "failure" {
			continue
		}
		for _, step := range job.Steps {
			if step.GetConclusion() != "failure" || step.GetNumber() <= 0 {
				continue
			}
			out = append(out, FailedStep{
				JobName:    job.GetName(),
				StepName:   step.GetName(),
				StepNumber: int64(step.GetNumber()),
				Conclusion: step.GetConclusion(),
			})
		}
	}
	return out, nil
}

// fetchLog 取运行日志：GitHub 以 302 指向对象存储，Location 必须为 https。
func (r *CIReader) fetchLog(ctx context.Context, runID int64) (string, error) {
	location, _, err := r.client.Actions.GetWorkflowRunLogs(ctx, r.owner, studentRepo, runID, 0)
	if err != nil || location == nil {
		return "", upstreamErr("获取运行日志地址失败")
	}
	if location.Scheme != "https" || location.Host == "" || location.User != nil {
		return "", upstreamErr("运行日志地址非法")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, location.String(), nil)
	if err != nil {
		return "", upstreamErr("构造运行日志请求失败")
	}
	client := r.logClient
	if location.Host == r.apiHost {
		// 同宿主（离线夹具/API 自身）使用注入传输；跨宿主一律走守卫 client。
		client = &http.Client{
			Timeout: ciHTTPTimeout,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
			Transport: r.transport,
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", upstreamErr("下载运行日志失败")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", upstreamErr("运行日志下载返回 %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxCILogZip+1))
	if err != nil || len(body) > maxCILogZip {
		return "", upstreamErr("运行日志超出字节上限")
	}
	return unzipCILog(body)
}

// unzipCILog 解包 GitHub 日志归档：只保留文本 entry，强制单文件/总量上限。
func unzipCILog(body []byte) (string, error) {
	zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		return "", upstreamErr("运行日志归档非法")
	}
	if len(zr.File) > maxCIZipEntries {
		return "", upstreamErr("运行日志归档条目超限")
	}
	var b strings.Builder
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		if f.UncompressedSize64 > maxCIZipEntry {
			return "", upstreamErr("运行日志单文件超限")
		}
		rc, err := f.Open()
		if err != nil {
			return "", upstreamErr("运行日志条目不可读")
		}
		data, rerr := io.ReadAll(io.LimitReader(rc, maxCIZipEntry+1))
		rc.Close()
		if rerr != nil || len(data) > maxCIZipEntry {
			return "", upstreamErr("运行日志条目超限")
		}
		if b.Len()+len(data) > MaxCILogBytes {
			return "", upstreamErr("运行日志总量超限")
		}
		b.Write(data)
		if !bytes.HasSuffix(data, []byte("\n")) {
			b.WriteByte('\n')
		}
	}
	return b.String(), nil
}

func normalizeWorkflowAllowlist(list []string) (map[string]struct{}, error) {
	out := make(map[string]struct{}, len(list))
	for _, name := range list {
		if !workflowFileRe.MatchString(name) {
			return nil, requestInvalidf("workflow 名称非法：%q", name)
		}
		out[name] = struct{}{}
	}
	if len(out) == 0 {
		return nil, requestInvalidf("workflow allowlist 不能为空")
	}
	return out, nil
}

func containsWorkflow(list []string, name string) bool {
	for _, v := range list {
		if v == name {
			return true
		}
	}
	return false
}

// requestInvalidf 返回 400 入参/关联错误（不自造新码）。
func requestInvalidf(format string, args ...any) *Error {
	return &Error{ErrCode: policy.ErrCodeRequestInvalid, Status: http.StatusBadRequest,
		Detail: fmt.Sprintf(format, args...)}
}

// guardedDialer 在拨号层阻断 loopback/私网/链路本地/CGNAT/IPv6 本地地址，
// 防 DNS 重绑定把日志下载指向内网。
func guardedDialer() *net.Dialer {
	return &net.Dialer{
		Timeout: ciHTTPTimeout,
		Control: func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return errCI
			}
			addr, err := netip.ParseAddr(host)
			if err != nil {
				return errCI
			}
			if blockedEgressAddr(addr) {
				return errCI
			}
			return nil
		},
	}
}

// blockedEgressAddr 返回该地址是否属于禁止出站网段。
func blockedEgressAddr(addr netip.Addr) bool {
	addr = addr.Unmap()
	switch {
	case addr.IsLoopback(), addr.IsPrivate(), addr.IsLinkLocalUnicast(), addr.IsLinkLocalMulticast(),
		addr.IsMulticast(), addr.IsUnspecified(), addr.IsInterfaceLocalMulticast():
		return true
	}
	return cgnatPrefix.Contains(addr)
}
