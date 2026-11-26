package releaseauth

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	gh "github.com/google/go-github/v66/github"
)

// GHClient is the read-only evidence source used by release verification.
type GHClient interface {
	RepositoryRef(ctx context.Context, repoID int64) (owner, name string, err error)
	GetWorkflowRun(ctx context.Context, owner, repo string, runID int64) (WorkflowRun, error)
	ListWorkflowJobs(ctx context.Context, owner, repo string, runID, attempt int64) ([]WorkflowJob, error)
	DownloadContents(ctx context.Context, owner, repo, path, ref string, maxBytes int64) ([]byte, error)
	ListReleases(ctx context.Context, owner, repo string, pageLimit int) ([]Release, error)
	DownloadReleaseAsset(ctx context.Context, url, etag string, maxBytes int64) (body []byte, newETag string, notModified bool, err error)
}

type WorkflowRun struct {
	ID         int64
	Status     string
	Conclusion string
	HeadSHA    string
	HeadBranch string
	WorkflowID int64
	Attempt    int64
	Number     int64
	RepoID     int64
	Event      string
}

type WorkflowJob struct {
	Name       string
	Status     string
	Conclusion string
	Attempt    int64
}

type Release struct {
	ID     int64
	Name   string
	Assets []Asset
}

type Asset struct {
	ID   int64
	Name string
	URL  string // GitHub REST API asset URL, not browser_download_url.
}

// ghAPI 为基于 google/go-github v66 的生产实现（只读面，测试注入伪实现不触网）。
type ghAPI struct {
	client   *gh.Client
	http     *http.Client
	token    string
	refCache map[int64][2]string
	mu       sync.Mutex
}

// bearerTransport 在所有出站请求注入只读 Bearer Token。
type bearerTransport struct {
	token string
	base  http.RoundTripper
}

func (t *bearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r := req.Clone(req.Context())
	r.Header.Set("Authorization", "Bearer "+t.token)
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(r)
}

// NewGHClient 构造生产 GitHub 客户端；token 可为空（公共仓只读）。
func NewGHClient(token string) GHClient {
	return NewGHClientWithBaseURL(token, "")
}

// NewGHClientWithBaseURL 在 token 之外支持 API BaseURL 覆盖
// （默认 https://api.github.com；主机演练经 STUDENT_DEPLOYER_GITHUB_API 注入）。
func NewGHClientWithBaseURL(token, apiBaseURL string) GHClient {
	var hc *http.Client
	if token != "" {
		hc = &http.Client{Transport: &bearerTransport{token: token}, Timeout: 30 * time.Second}
	}
	ghClient := gh.NewClient(hc)
	if apiBaseURL != "" && apiBaseURL != "https://api.github.com" {
		u, err := url.Parse(strings.TrimRight(apiBaseURL, "/") + "/")
		if err != nil {
			return &brokenGH{err: fmt.Errorf("invalid github api base url: %w", err)}
		}
		ghClient.BaseURL = u
		upload, _ := url.Parse("https://uploads." + u.Host + "/")
		ghClient.UploadURL = upload
	}
	assetHTTP := &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("too many GitHub asset redirects")
		}
		if ghClient.BaseURL.Scheme == "https" && req.URL.Scheme != "https" {
			return errors.New("GitHub asset redirect must use HTTPS")
		}
		req.Header.Del("Authorization")
		return nil
	}}
	return &ghAPI{client: ghClient, http: assetHTTP, token: token, refCache: map[int64][2]string{}}
}

// brokenGH 在配置错误时呈现 Fail-Closed（所有调用立即报错）。
type brokenGH struct{ err error }

func (b *brokenGH) RepositoryRef(context.Context, int64) (string, string, error) {
	return "", "", b.err
}
func (b *brokenGH) GetWorkflowRun(context.Context, string, string, int64) (WorkflowRun, error) {
	return WorkflowRun{}, b.err
}
func (b *brokenGH) ListWorkflowJobs(context.Context, string, string, int64, int64) ([]WorkflowJob, error) {
	return nil, b.err
}
func (b *brokenGH) DownloadContents(context.Context, string, string, string, string, int64) ([]byte, error) {
	return nil, b.err
}
func (b *brokenGH) ListReleases(context.Context, string, string, int) ([]Release, error) {
	return nil, b.err
}
func (b *brokenGH) DownloadReleaseAsset(context.Context, string, string, int64) ([]byte, string, bool, error) {
	return nil, "", false, b.err
}

// RepositoryRef 解析数字仓库 ID → owner/name（进程内缓存）。
func (g *ghAPI) RepositoryRef(ctx context.Context, repoID int64) (string, string, error) {
	g.mu.Lock()
	if pair, ok := g.refCache[repoID]; ok {
		g.mu.Unlock()
		return pair[0], pair[1], nil
	}
	g.mu.Unlock()
	repo, _, err := g.client.Repositories.GetByID(ctx, repoID)
	if err != nil {
		return "", "", fmt.Errorf("resolve repository %d: %w", repoID, err)
	}
	owner, name, err := splitFullName(repo.GetFullName())
	if err != nil {
		return "", "", err
	}
	g.mu.Lock()
	g.refCache[repoID] = [2]string{owner, name}
	g.mu.Unlock()
	return owner, name, nil
}

func splitFullName(full string) (string, string, error) {
	for i := 0; i < len(full); i++ {
		if full[i] == '/' && i > 0 && i < len(full)-1 {
			return full[:i], full[i+1:], nil
		}
	}
	return "", "", fmt.Errorf("malformed repository full name %q", full)
}

// GetWorkflowRun 反查 Workflow Run。
func (g *ghAPI) GetWorkflowRun(ctx context.Context, owner, repo string, runID int64) (WorkflowRun, error) {
	run, _, err := g.client.Actions.GetWorkflowRunByID(ctx, owner, repo, runID)
	if err != nil {
		return WorkflowRun{}, fmt.Errorf("get workflow run %d: %w", runID, err)
	}
	out := WorkflowRun{
		ID:         run.GetID(),
		Status:     run.GetStatus(),
		Conclusion: run.GetConclusion(),
		HeadSHA:    run.GetHeadSHA(),
		HeadBranch: run.GetHeadBranch(),
		WorkflowID: run.GetWorkflowID(),
		Attempt:    int64(run.GetRunAttempt()),
		Number:     int64(run.GetRunNumber()),
		Event:      run.GetEvent(),
	}
	if run.Repository != nil {
		out.RepoID = run.Repository.GetID()
	}
	return out, nil
}

// ListWorkflowJobs 按指定 attempt 精确列出 Job 结论。
func (g *ghAPI) ListWorkflowJobs(ctx context.Context, owner, repo string, runID, attempt int64) ([]WorkflowJob, error) {
	jobs, _, err := g.client.Actions.ListWorkflowJobsAttempt(ctx, owner, repo, runID, attempt, nil)
	if err != nil {
		return nil, fmt.Errorf("list jobs of run %d attempt %d: %w", runID, attempt, err)
	}
	out := make([]WorkflowJob, 0, len(jobs.Jobs))
	for _, j := range jobs.Jobs {
		out = append(out, WorkflowJob{
			Name:       j.GetName(),
			Status:     j.GetStatus(),
			Conclusion: j.GetConclusion(),
			Attempt:    int64(j.GetRunAttempt()),
		})
	}
	return out, nil
}

// DownloadContents 按不可变 commit ref 拉取文本内容（字节上限硬截断）。
func (g *ghAPI) DownloadContents(ctx context.Context, owner, repo, path, ref string, maxBytes int64) ([]byte, error) {
	rc, _, err := g.client.Repositories.DownloadContents(ctx, owner, repo, path, &gh.RepositoryContentGetOptions{Ref: ref})
	if err != nil {
		return nil, fmt.Errorf("download %s@%s: %w", path, ref, err)
	}
	defer rc.Close()
	raw, err := io.ReadAll(io.LimitReader(rc, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > maxBytes {
		return nil, fmt.Errorf("content %s@%s exceeds %d bytes", path, ref, maxBytes)
	}
	return raw, nil
}

// ListReleases 自新至旧返回 Release 元数据（每页 50，最多 pageLimit 页）。
func (g *ghAPI) ListReleases(ctx context.Context, owner, repo string, pageLimit int) ([]Release, error) {
	var out []Release
	for page := 1; page <= pageLimit; page++ {
		rels, resp, err := g.client.Repositories.ListReleases(ctx, owner, repo,
			&gh.ListOptions{Page: page, PerPage: 50})
		if err != nil {
			return nil, fmt.Errorf("list releases page %d: %w", page, err)
		}
		for _, r := range rels {
			rel := Release{ID: r.GetID(), Name: r.GetName()}
			for _, a := range r.Assets {
				rel.Assets = append(rel.Assets, Asset{
					ID: a.GetID(), Name: a.GetName(),
					URL: a.GetURL(),
				})
			}
			out = append(out, rel)
		}
		if resp == nil || resp.NextPage == 0 {
			break
		}
	}
	return out, nil
}

// DownloadReleaseAsset 鉴权请求 API 资产；CDN 重定向不携带 GitHub 令牌。
func (g *ghAPI) DownloadReleaseAsset(ctx context.Context, assetURL, etag string, maxBytes int64) ([]byte, string, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, assetURL, nil)
	if err != nil {
		return nil, "", false, err
	}
	base := g.client.BaseURL
	if req.URL.Scheme != base.Scheme || req.URL.Host != base.Host || req.URL.User != nil {
		return nil, "", false, errors.New("release asset URL must use the configured GitHub API origin")
	}
	req.Header.Set("Accept", "application/octet-stream")
	if g.token != "" {
		req.Header.Set("Authorization", "Bearer "+g.token)
	}
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	resp, err := g.http.Do(req)
	if err != nil {
		return nil, "", false, err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotModified:
		return nil, etag, true, nil
	case resp.StatusCode == http.StatusOK:
		raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
		if err != nil {
			return nil, "", false, err
		}
		if int64(len(raw)) > maxBytes {
			return nil, "", false, fmt.Errorf("release asset exceeds %d bytes", maxBytes)
		}
		return raw, resp.Header.Get("ETag"), false, nil
	default:
		return nil, "", false, fmt.Errorf("download release asset: status %d", resp.StatusCode)
	}
}
