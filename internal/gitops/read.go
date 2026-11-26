package gitops

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"time"

	"github.com/Dailiduzhou/shipmate/internal/policy"
	"github.com/google/go-github/v66/github"
)

const (
	MaxReadFile  = 128 << 10
	MaxReadTotal = 1 << 20
	maxGitReply  = 8 << 20 // Recursive GitHub trees may be larger than blobs.
	studentRepo  = "student-app"
)

var (
	validOwner = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}$`)
	gitSHA     = regexp.MustCompile(`^[a-f0-9]{40}$`)
	errRead    = errors.New("repo.read failed")
)

// GitHubReader reads text at an immutable commit in one configured student-app
// repository. It accepts a read-only installation token from trusted wiring.
type GitHubReader struct {
	owner  string
	client *github.Client
}

func NewGitHubReader(owner, token string) (*GitHubReader, error) {
	return newGitHubReader(owner, token, http.DefaultTransport)
}

func newGitHubReader(owner, token string, transport http.RoundTripper) (*GitHubReader, error) {
	if !validOwner.MatchString(owner) || token == "" {
		return nil, errors.New("GitHub reader requires repository owner and installation token")
	}
	client := &http.Client{
		Timeout: 5 * time.Second,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Transport: readOnlyTransport{next: transport, apiHost: "api.github.com"},
	}
	return &GitHubReader{owner: owner, client: github.NewClient(client).WithAuthToken(token)}, nil
}

// NewGitHubReaderWithBase 构造指向指定 https 基址的只读 GitHub 读取器，
// 供离线回环验收夹具使用（生产装配仅使用 NewGitHubReader，固定
// api.github.com）。apiBase 必须是不含路径、凭据、查询与片段的全 https
// 绝对 URL；transport 为注入的 RoundTripper（nil 时使用默认传输），
// 由调用方负责对基址的 TLS 信任锚配置。
func NewGitHubReaderWithBase(owner, token, apiBase string, transport http.RoundTripper) (*GitHubReader, error) {
	u, err := url.Parse(apiBase)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" ||
		u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return nil, errors.New("GitHub reader requires an absolute https base URL without path, credentials, query or fragment")
	}
	if !validOwner.MatchString(owner) || token == "" {
		return nil, errors.New("GitHub reader requires repository owner and installation token")
	}
	if transport == nil {
		transport = http.DefaultTransport
	}
	client := &http.Client{
		Timeout: 5 * time.Second,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Transport: readOnlyTransport{next: transport, apiHost: u.Host},
	}
	gh := github.NewClient(client).WithAuthToken(token)
	gh.BaseURL = &url.URL{Scheme: u.Scheme, Host: u.Host, Path: "/"}
	return &GitHubReader{owner: owner, client: gh}, nil
}

type readOnlyTransport struct {
	next    http.RoundTripper
	apiHost string
}

func (t readOnlyTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != http.MethodGet || r.URL.Scheme != "https" || r.URL.Host != t.apiHost {
		return nil, errRead
	}
	resp, err := t.next.RoundTrip(r)
	if err != nil {
		return nil, errRead
	}
	resp.Body = http.MaxBytesReader(nil, resp.Body, maxGitReply)
	return resp, nil
}

// ReadText receives a validated session commit and validated repo-relative paths.
// It never resolves a path through symlinks, submodules, or GitHub download URLs.
func (r *GitHubReader) ReadText(ctx context.Context, commit string, paths []string) ([][]byte, error) {
	c, _, err := r.client.Git.GetCommit(ctx, r.owner, studentRepo, commit)
	if err != nil || c.GetSHA() != commit || !gitSHA.MatchString(c.GetTree().GetSHA()) {
		return nil, errRead
	}
	sha := c.GetTree().GetSHA()
	tree, _, err := r.client.Git.GetTree(ctx, r.owner, studentRepo, sha, true)
	if err != nil || tree.GetSHA() != sha || tree.Truncated == nil || tree.GetTruncated() {
		return nil, errRead
	}
	needed := make(map[string]*github.TreeEntry, len(paths))
	for _, name := range paths {
		needed[name] = nil
	}
	for _, entry := range tree.Entries {
		if prior, ok := needed[entry.GetPath()]; ok {
			if prior != nil {
				return nil, errRead
			}
			needed[entry.GetPath()] = entry
		}
	}
	size := 0
	for _, name := range paths {
		e := needed[name]
		if e.GetType() != "blob" || (e.GetMode() != "100644" && e.GetMode() != "100755") ||
			e.Size == nil || e.GetSize() < 0 || e.GetSize() > MaxReadFile || !gitSHA.MatchString(e.GetSHA()) {
			return nil, errRead
		}
		size += e.GetSize()
		if size > MaxReadTotal {
			return nil, errRead
		}
	}
	out := make([][]byte, 0, len(paths))
	blobs := make(map[string][]byte, len(paths))
	for _, name := range paths {
		e := needed[name]
		sha := e.GetSHA()
		blob, cached := blobs[sha]
		if !cached {
			var err error
			blob, _, err = r.client.Git.GetBlobRaw(ctx, r.owner, studentRepo, sha)
			if err != nil || policy.BlobSHA(blob) != sha {
				return nil, errRead
			}
			blobs[sha] = blob
		}
		if len(blob) != e.GetSize() {
			return nil, errRead
		}
		out = append(out, blob)
	}
	return out, nil
}
