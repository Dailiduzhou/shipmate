package gitops

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/Dailiduzhou/shipmate/internal/policy"
	"github.com/google/go-github/v66/github"
)

// proposal.submit 的错误码（implementation.md §二.2 策略域补充）。
const (
	// ErrCodeSubmitFailed 为 Git Data API 交互失败或远端对象完整性核验失败。
	ErrCodeSubmitFailed = "ERR_REPO_SUBMIT_FAILED"
	// ErrCodeCASConflict 为受管分支当前 head 与 expected_head_sha 不一致，
	// 或受管分支不存在时 expected_head_sha 未绑定 base_sha。
	ErrCodeCASConflict = "ERR_SUBMIT_CAS_CONFLICT"
)

const (
	statusSubmitFailed = http.StatusBadGateway
	statusCASConflict  = http.StatusConflict
	// maxSubmitReply 为 Git Data API 写响应体的体积上限（写响应均为小型 JSON）。
	maxSubmitReply = 1 << 20
	commitObject   = "commit"
	blobObject     = "blob"
	normalFileMode = "100644"
	mainBranch     = "main"
)

var (
	errSubmit      = errors.New("proposal.submit failed")
	sessionBranch  = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	prNumberPathRe = regexp.MustCompile(`^/repos/[^/]+/student-app/pulls/[0-9]+$`)
)

// SubmitError 为 proposal.submit 流程的受阻类型化错误（策略域错误由
// internal/policy 的 *Error 原样透传）。
type SubmitError struct {
	ErrCode string
	Status  int
	Detail  string
}

func (e *SubmitError) Error() string { return e.ErrCode + ": " + e.Detail }

func submitf(code string, status int, format string, args ...any) *SubmitError {
	return &SubmitError{ErrCode: code, Status: status, Detail: fmt.Sprintf(format, args...)}
}

// SubmitRequest 为受信接线传入的、已由服务端会话表绑定的提案提交请求。
// BaseSHA 与 SessionID 来自会话，不接受请求体覆盖；ExpectedHeadSHA 为
// 客户端视角的受管分支当前 head，用于 CAS 防覆盖并发人工提交。
type SubmitRequest struct {
	SessionID       string
	BaseSHA         string
	ExpectedHeadSHA string
	Title           string
	Body            string
	UnifiedDiff     string
}

// SubmitResult 为受管分支与 PR 的最终状态。
type SubmitResult struct {
	Branch          string
	HeadSHA         string
	PreviousHeadSHA string
	ParentSHA       string
	PRNumber        int64
	PRURL           string
}

// Submitter 经 GitHub Git Data API 全程在内存构造 Blob -> Tree -> Commit 并
// 建立/更新受管分支与 PR；严禁在本地调用 git CLI 或检出工作目录。
type Submitter struct {
	owner  string
	client *github.Client
}

// NewSubmitter 使用 student-app 受限安装令牌与受控写传输构造提交器。
func NewSubmitter(owner, token string) (*Submitter, error) {
	return newSubmitter(owner, token, http.DefaultTransport)
}

func newSubmitter(owner, token string, transport http.RoundTripper) (*Submitter, error) {
	return newSubmitterWithBase(owner, token, "https://api.github.com", transport)
}

// NewSubmitterWithBase constructs a submitter for an offline HTTPS GitHub
// fixture. Production wiring uses NewSubmitter, which fixes api.github.com.
func NewSubmitterWithBase(owner, token, apiBase string, transport http.RoundTripper) (*Submitter, error) {
	return newSubmitterWithBase(owner, token, apiBase, transport)
}

func newSubmitterWithBase(owner, token, apiBase string, transport http.RoundTripper) (*Submitter, error) {
	if !validOwner.MatchString(owner) || token == "" {
		return nil, errors.New("GitHub submitter requires repository owner and installation token")
	}
	u, err := url.Parse(apiBase)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" ||
		u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return nil, errors.New("GitHub submitter requires an absolute https base URL without path, credentials, query or fragment")
	}
	if transport == nil {
		transport = http.DefaultTransport
	}
	client := &http.Client{
		Timeout: 30 * time.Second,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Transport: submitTransport{next: transport, apiHost: u.Host},
	}
	gh := github.NewClient(client).WithAuthToken(token)
	gh.BaseURL = &url.URL{Scheme: u.Scheme, Host: u.Host, Path: "/"}
	return &Submitter{owner: owner, client: gh}, nil
}

// submitTransport 只放行固定 GitHub API 主机上 proposal.submit 所需的
// 读端点与写端点；其余方法/路径在拨号前硬拒绝。
type submitTransport struct {
	next    http.RoundTripper
	apiHost string
}

func (t submitTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	apiHost := t.apiHost
	if apiHost == "" {
		apiHost = "api.github.com"
	}
	if r.URL.Scheme != "https" || r.URL.Host != apiHost || !submitAllowed(r.Method, r.URL.Path) {
		return nil, errSubmit
	}
	resp, err := t.next.RoundTrip(r)
	if err != nil {
		return nil, errSubmit
	}
	resp.Body = http.MaxBytesReader(nil, resp.Body, maxSubmitReply)
	return resp, nil
}

func submitAllowed(method, p string) bool {
	if !strings.HasPrefix(p, "/repos/") || !strings.Contains(p, "/student-app/") {
		return false
	}
	switch method {
	case http.MethodGet:
		return true // commits/trees/blobs/ref/pulls 只读端点。
	case http.MethodPost:
		for _, suffix := range []string{"/git/blobs", "/git/trees", "/git/commits", "/git/refs", "/pulls"} {
			if strings.HasSuffix(p, suffix) {
				return true
			}
		}
		return false
	case http.MethodPatch:
		return strings.Contains(p, "/git/refs/") || prNumberPathRe.MatchString(p)
	}
	return false
}

// Submit 执行 proposal.submit 的纯内存补丁落实与远端对象构造。
//
// 顺序：补丁解析 -> 形态/受保护路径门禁 -> 读取并 CAS 核对受管分支 head
// （不存在时使用会话 base_sha）-> 以该 head 的树落实补丁与迁移门禁 ->
// 二次差量复验 -> 创建 Blob/Tree/Commit -> 更新受管分支 -> 建立或更新 PR。
// base_sha 只约束会话起点；增量提交始终以远端当前 head 为父提交，避免覆盖
// 前一次提案。任一门禁拒绝时不创建任何远端 Git 对象。
func (s *Submitter) Submit(ctx context.Context, req SubmitRequest) (SubmitResult, error) {
	if !sessionBranch.MatchString(req.SessionID) || strings.Contains(req.SessionID, "..") {
		return SubmitResult{}, submitf(ErrCodeSubmitFailed, http.StatusBadRequest, "session_id 非法")
	}
	if !gitSHA.MatchString(req.BaseSHA) || !gitSHA.MatchString(req.ExpectedHeadSHA) {
		return SubmitResult{}, submitf(ErrCodeSubmitFailed, http.StatusBadRequest, "base_sha/expected_head_sha 必须为 40 位小写 hex")
	}
	changes, perr := parseProposal(req.UnifiedDiff)
	if perr != nil {
		return SubmitResult{}, perr
	}

	branch := "agent/" + req.SessionID
	branchExists, branchHeadSHA, serr := s.lookupBranch(ctx, branch)
	if serr != nil {
		return SubmitResult{}, serr
	}
	parentSHA := req.BaseSHA
	if branchExists {
		if branchHeadSHA != req.ExpectedHeadSHA {
			return SubmitResult{}, submitf(ErrCodeCASConflict, statusCASConflict,
				"受管分支 %s 当前 head %s 与 expected_head_sha %s 不一致", branch, branchHeadSHA, req.ExpectedHeadSHA)
		}
		parentSHA = branchHeadSHA
	} else if req.ExpectedHeadSHA != req.BaseSHA {
		return SubmitResult{}, submitf(ErrCodeCASConflict, statusCASConflict,
			"受管分支不存在时 expected_head_sha 必须绑定 base_sha")
	}

	base, baseTreeSHA, serr := s.fetchBaseTree(ctx, parentSHA)
	if serr != nil {
		return SubmitResult{}, serr
	}
	candidate, resolved, perr := s.resolveTree(ctx, base, changes)
	if perr != nil {
		return SubmitResult{}, perr
	}

	blobSHAs, serr := s.createBlobs(ctx, resolved)
	if serr != nil {
		return SubmitResult{}, serr
	}
	newTreeSHA, serr := s.createTree(ctx, baseTreeSHA, resolved, blobSHAs)
	if serr != nil {
		return SubmitResult{}, serr
	}
	if serr := s.verifyRemoteTree(ctx, newTreeSHA, candidate); serr != nil {
		return SubmitResult{}, serr
	}
	newCommitSHA, serr := s.createCommit(ctx, req, newTreeSHA, parentSHA)
	if serr != nil {
		return SubmitResult{}, serr
	}
	if serr := s.writeBranch(ctx, branch, branchExists, newCommitSHA); serr != nil {
		return SubmitResult{}, serr
	}
	prNumber, prURL, serr := s.publishPullRequest(ctx, branch, branchExists, req)
	if serr != nil {
		return SubmitResult{}, serr
	}
	return SubmitResult{
		Branch: branch, HeadSHA: newCommitSHA, PreviousHeadSHA: parentSHA,
		ParentSHA: parentSHA, PRNumber: prNumber, PRURL: prURL,
	}, nil
}

// fetchBaseTree 读取 base_sha 的不可变递归树并构造内存索引，返回树对象 SHA。
func (s *Submitter) fetchBaseTree(ctx context.Context, commit string) (policy.TreeIndex, string, *SubmitError) {
	c, _, err := s.client.Git.GetCommit(ctx, s.owner, studentRepo, commit)
	if err != nil || c.GetSHA() != commit || !gitSHA.MatchString(c.GetTree().GetSHA()) {
		return nil, "", submitf(ErrCodeSubmitFailed, statusSubmitFailed, "读取基准提交 %s 失败", commit)
	}
	treeSHA := c.GetTree().GetSHA()
	index, serr := s.readTree(ctx, treeSHA)
	if serr != nil {
		return nil, "", serr
	}
	return index, treeSHA, nil
}

// readTree 递归读取指定树对象为“仅 blob”的内存索引；截断树直接拒绝。
func (s *Submitter) readTree(ctx context.Context, treeSHA string) (policy.TreeIndex, *SubmitError) {
	tree, _, err := s.client.Git.GetTree(ctx, s.owner, studentRepo, treeSHA, true)
	if err != nil || tree.GetSHA() != treeSHA || tree.Truncated == nil || tree.GetTruncated() {
		return nil, submitf(ErrCodeSubmitFailed, statusSubmitFailed, "读取树 %s 失败或被截断", treeSHA)
	}
	index := make(policy.TreeIndex, len(tree.Entries))
	for _, e := range tree.Entries {
		if e.GetType() != blobObject {
			continue
		}
		index[e.GetPath()] = policy.TreeEntry{Path: e.GetPath(), Mode: e.GetMode(), SHA: e.GetSHA()}
	}
	return index, nil
}

// fetchBlob 读取单个 blob 并核对 Git blob 哈希，禁止返回哈希不一致内容。
func (s *Submitter) fetchBlob(ctx context.Context, sha string) ([]byte, error) {
	if !gitSHA.MatchString(sha) {
		return nil, errSubmit
	}
	data, _, err := s.client.Git.GetBlobRaw(ctx, s.owner, studentRepo, sha)
	if err != nil || policy.BlobSHA(data) != sha {
		return nil, errSubmit
	}
	return data, nil
}

func (s *Submitter) lookupBranch(ctx context.Context, branch string) (bool, string, *SubmitError) {
	ref, resp, err := s.client.Git.GetRef(ctx, s.owner, studentRepo, "heads/"+branch)
	if err == nil {
		if !gitSHA.MatchString(ref.GetObject().GetSHA()) {
			return false, "", submitf(ErrCodeSubmitFailed, statusSubmitFailed, "受管分支 %s 引用非法", branch)
		}
		return true, ref.GetObject().GetSHA(), nil
	}
	if resp != nil && resp.StatusCode == http.StatusNotFound {
		return false, "", nil
	}
	return false, "", submitf(ErrCodeSubmitFailed, statusSubmitFailed, "读取受管分支 %s 失败", branch)
}

// createBlobs 为每个新增/修改/改名内容创建远端 Blob，并核对返回哈希。
func (s *Submitter) createBlobs(ctx context.Context, resolved []policy.ResolvedChange) (map[string]string, *SubmitError) {
	shas := make(map[string]string, len(resolved))
	for _, rc := range resolved {
		if rc.Kind == policy.KindDeleted {
			continue
		}
		want := policy.BlobSHA(rc.Content)
		blob, _, err := s.client.Git.CreateBlob(ctx, s.owner, studentRepo, &github.Blob{
			Content:  github.String(base64.StdEncoding.EncodeToString(rc.Content)),
			Encoding: github.String("base64"),
		})
		if err != nil || blob.GetSHA() != want {
			return nil, submitf(ErrCodeSubmitFailed, statusSubmitFailed, "创建 blob 失败或哈希不一致: %s", rc.Path)
		}
		shas[rc.Path] = want
	}
	return shas, nil
}

// createTree 以 base_tree 为基准提交增量条目，返回新树对象 SHA。
func (s *Submitter) createTree(ctx context.Context, baseTreeSHA string, resolved []policy.ResolvedChange, blobSHAs map[string]string) (string, *SubmitError) {
	entries := make([]*github.TreeEntry, 0, len(resolved))
	entry := func(p string, sha *string) *github.TreeEntry {
		return &github.TreeEntry{Path: github.String(p), Mode: github.String(normalFileMode), Type: github.String(blobObject), SHA: sha}
	}
	for _, rc := range resolved {
		switch rc.Kind {
		case policy.KindDeleted:
			entries = append(entries, entry(rc.DelPath, nil))
		case policy.KindRenamed:
			entries = append(entries, entry(rc.DelPath, nil))
			entries = append(entries, entry(rc.Path, github.String(blobSHAs[rc.Path])))
		default: // added, modified
			entries = append(entries, entry(rc.Path, github.String(blobSHAs[rc.Path])))
		}
	}
	tree, _, err := s.client.Git.CreateTree(ctx, s.owner, studentRepo, baseTreeSHA, entries)
	if err != nil || !gitSHA.MatchString(tree.GetSHA()) {
		return "", submitf(ErrCodeSubmitFailed, statusSubmitFailed, "创建树失败")
	}
	return tree.GetSHA(), nil
}

// verifyRemoteTree 回读远端新树并逐路径对比内存候选树，捕获装配/上传偏差。
func (s *Submitter) verifyRemoteTree(ctx context.Context, treeSHA string, candidate policy.TreeIndex) *SubmitError {
	remote, serr := s.readTree(ctx, treeSHA)
	if serr != nil {
		return serr
	}
	if len(remote) != len(candidate) {
		return submitf(ErrCodeSubmitFailed, statusSubmitFailed, "远端树路径数 %d 与候选树 %d 不一致", len(remote), len(candidate))
	}
	for p, want := range candidate {
		got, ok := remote[p]
		if !ok || got.SHA != want.SHA || got.Mode != want.Mode {
			return submitf(ErrCodeSubmitFailed, statusSubmitFailed, "远端树与候选树在路径 %s 不一致", p)
		}
	}
	return nil
}

func (s *Submitter) createCommit(ctx context.Context, req SubmitRequest, treeSHA, parentSHA string) (string, *SubmitError) {
	message := req.Title
	if req.Body != "" {
		message += "\n\n" + req.Body
	}
	commit, _, err := s.client.Git.CreateCommit(ctx, s.owner, studentRepo, &github.Commit{
		Message: github.String(message),
		Tree:    &github.Tree{SHA: github.String(treeSHA)},
		Parents: []*github.Commit{{SHA: github.String(parentSHA)}},
	}, nil)
	if err != nil || !gitSHA.MatchString(commit.GetSHA()) {
		return "", submitf(ErrCodeSubmitFailed, statusSubmitFailed, "创建提交失败")
	}
	return commit.GetSHA(), nil
}

func (s *Submitter) writeBranch(ctx context.Context, branch string, exists bool, commitSHA string) *SubmitError {
	refName := "refs/heads/" + branch
	if exists {
		ref, _, err := s.client.Git.UpdateRef(ctx, s.owner, studentRepo, &github.Reference{
			Ref:    github.String(refName),
			Object: &github.GitObject{Type: github.String(commitObject), SHA: github.String(commitSHA)},
		}, false)
		if err != nil || ref.GetObject().GetSHA() != commitSHA {
			return submitf(ErrCodeSubmitFailed, statusSubmitFailed, "更新受管分支 %s 失败", branch)
		}
		return nil
	}
	ref, _, err := s.client.Git.CreateRef(ctx, s.owner, studentRepo, &github.Reference{
		Ref:    github.String(refName),
		Object: &github.GitObject{Type: github.String(commitObject), SHA: github.String(commitSHA)},
	})
	if err != nil || ref.GetObject().GetSHA() != commitSHA {
		return submitf(ErrCodeSubmitFailed, statusSubmitFailed, "创建受管分支 %s 失败", branch)
	}
	return nil
}

// publishPullRequest 首次建立受管 PR，后续更新标题/正文；受管分支与 PR
// 必须一一对应，出现多个打开 PR 视为不一致并拒绝。
func (s *Submitter) publishPullRequest(ctx context.Context, branch string, exists bool, req SubmitRequest) (int64, string, *SubmitError) {
	if exists {
		pr, serr := s.openPullRequest(ctx, branch)
		if serr != nil {
			return 0, "", serr
		}
		updated, _, err := s.client.PullRequests.Edit(ctx, s.owner, studentRepo, pr.GetNumber(), &github.PullRequest{
			Title: github.String(req.Title),
			Body:  github.String(req.Body),
		})
		if err != nil || updated.GetNumber() == 0 {
			return 0, "", submitf(ErrCodeSubmitFailed, statusSubmitFailed, "更新受管 PR 失败")
		}
		return int64(updated.GetNumber()), updated.GetHTMLURL(), nil
	}
	created, _, err := s.client.PullRequests.Create(ctx, s.owner, studentRepo, &github.NewPullRequest{
		Title: github.String(req.Title),
		Head:  github.String(branch),
		Base:  github.String(mainBranch),
		Body:  github.String(req.Body),
	})
	if err != nil || created.GetNumber() == 0 {
		return 0, "", submitf(ErrCodeSubmitFailed, statusSubmitFailed, "创建受管 PR 失败")
	}
	return int64(created.GetNumber()), created.GetHTMLURL(), nil
}

func (s *Submitter) openPullRequest(ctx context.Context, branch string) (*github.PullRequest, *SubmitError) {
	prs, _, err := s.client.PullRequests.List(ctx, s.owner, studentRepo, &github.PullRequestListOptions{
		Head:  s.owner + ":" + branch,
		State: "open",
	})
	if err != nil {
		return nil, submitf(ErrCodeSubmitFailed, statusSubmitFailed, "读取受管 PR 失败")
	}
	var match *github.PullRequest
	for _, pr := range prs {
		if pr.GetHead().GetRef() != branch {
			continue
		}
		if match != nil {
			return nil, submitf(ErrCodeSubmitFailed, statusSubmitFailed, "受管分支 %s 存在多个打开 PR", branch)
		}
		match = pr
	}
	if match == nil {
		return nil, submitf(ErrCodeSubmitFailed, statusSubmitFailed, "受管分支 %s 已存在但缺少打开 PR", branch)
	}
	return match, nil
}

func parseProposal(diff string) ([]policy.FileChange, *policy.Error) {
	changes, perr := policy.ParseUnifiedDiff(diff)
	if perr != nil {
		return nil, perr
	}
	if perr := policy.CheckPatchShape(changes); perr != nil {
		return nil, perr
	}
	if perr := policy.CheckProtectedPaths(changes); perr != nil {
		return nil, perr
	}

	return changes, nil
}

func (s *Submitter) resolveTree(ctx context.Context, base policy.TreeIndex, changes []policy.FileChange) (policy.TreeIndex, []policy.ResolvedChange, *policy.Error) {
	resolved, perr := policy.ResolveChanges(changes, func(path string) ([]byte, error) {
		entry, ok := base[path]
		if !ok {
			return nil, fmt.Errorf("基准树缺少路径 %s", path)
		}
		return s.fetchBlob(ctx, entry.SHA)
	})
	if perr != nil {
		return nil, nil, perr
	}
	if perr := policy.CheckMigrations(base, resolved); perr != nil {
		return nil, nil, perr
	}
	candidate, perr := policy.BuildCandidateTree(base, resolved)
	if perr != nil {
		return nil, nil, perr
	}
	if perr := policy.VerifyTreeDiff(base, candidate, resolved); perr != nil {
		return nil, nil, perr
	}

	return candidate, resolved, nil
}
