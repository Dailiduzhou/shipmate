package gitops

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/Dailiduzhou/shipmate/internal/policy"
	"github.com/google/go-github/v66/github"
)

const (
	MaxReadFile   = 128 << 10
	MaxReadTotal  = 1 << 20
	maxGitReply   = 8 << 20 // Recursive GitHub trees may be larger than blobs.
	githubAPIBase = "https://api.github.com"
	studentRepo   = "student-app"
)

var (
	validOwner = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}$`)
	validRepo  = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
	gitSHA     = regexp.MustCompile(`^[a-f0-9]{40}$`)
	errRead    = errors.New("repo.read failed")
)

func githubBase(owner, repo, token, apiBase string) (*url.URL, error) {
	if !validOwner.MatchString(owner) || token == "" {
		return nil, errors.New("GitHub requires repository owner and installation token")
	}
	if !validRepo.MatchString(repo) || repo == "." || repo == ".." {
		return nil, errors.New("invalid GitHub repository name")
	}
	u, err := url.Parse(apiBase)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" ||
		u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return nil, errors.New("GitHub requires an absolute https base URL without path, credentials, query or fragment")
	}
	return &url.URL{Scheme: u.Scheme, Host: u.Host, Path: "/"}, nil
}

// repoPath returns only canonical API paths inside the configured repository.
func repoPath(p, owner, repo string) (string, bool) {
	route, ok := strings.CutPrefix(p, "/repos/"+owner+"/"+repo+"/")
	return route, ok && path.Clean(p) == p
}

// GitHubReader reads text at an immutable commit in one configured repository.
type GitHubReader struct {
	owner  string
	repo   string
	client *github.Client
}

func NewGitHubReader(owner, token string) (*GitHubReader, error) {
	return NewGitHubReaderForRepo(owner, studentRepo, token)
}

func newGitHubReader(owner, token string, transport http.RoundTripper) (*GitHubReader, error) {
	return NewGitHubReaderWithBase(owner, token, githubAPIBase, transport)
}

func NewGitHubReaderWithBase(owner, token, apiBase string, transport http.RoundTripper) (*GitHubReader, error) {
	return NewGitHubReaderForRepoWithBase(owner, studentRepo, token, apiBase, transport)
}

func NewGitHubReaderForRepo(owner, repo, token string) (*GitHubReader, error) {
	return NewGitHubReaderForRepoWithBase(owner, repo, token, githubAPIBase, nil)
}

// NewGitHubReaderForRepoWithBase accepts a trusted HTTPS fixture and its TLS transport.
func NewGitHubReaderForRepoWithBase(owner, repo, token, apiBase string, transport http.RoundTripper) (*GitHubReader, error) {
	u, err := githubBase(owner, repo, token, apiBase)
	if err != nil {
		return nil, err
	}
	if transport == nil {
		transport = http.DefaultTransport
	}
	client := &http.Client{
		Timeout: 5 * time.Second,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Transport: readOnlyTransport{next: transport, apiHost: u.Host, owner: owner, repo: repo},
	}
	gh := github.NewClient(client).WithAuthToken(token)
	gh.BaseURL = u
	return &GitHubReader{owner: owner, repo: repo, client: gh}, nil
}

type readOnlyTransport struct {
	next    http.RoundTripper
	apiHost string
	owner   string
	repo    string
}

func (t readOnlyTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	route, ok := repoPath(r.URL.Path, t.owner, t.repo)
	if !ok || !strings.HasPrefix(route, "git/") || r.Method != http.MethodGet || r.URL.Scheme != "https" || r.URL.Host != t.apiHost {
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
	c, _, err := r.client.Git.GetCommit(ctx, r.owner, r.repo, commit)
	if err != nil || c.GetSHA() != commit || !gitSHA.MatchString(c.GetTree().GetSHA()) {
		return nil, errRead
	}
	sha := c.GetTree().GetSHA()
	tree, _, err := r.client.Git.GetTree(ctx, r.owner, r.repo, sha, true)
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
			blob, _, err = r.client.Git.GetBlobRaw(ctx, r.owner, r.repo, sha)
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
