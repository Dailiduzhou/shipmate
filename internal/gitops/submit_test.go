package gitops

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Dailiduzhou/shipmate/internal/policy"
)

// fakePR 与 treeNode 为回环 GitHub Git Data API 固件的内存状态。
type fakePR struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	Body   string `json:"body"`
	Head   string `json:"-"`
	URL    string `json:"html_url"`
}

type treeNode struct{ Mode, Type, SHA string }

type fakeGitHub struct {
	mu        sync.Mutex
	owner     string
	repo      string
	baseSHA   string
	commits   map[string]string              // commit SHA -> tree SHA
	parents   map[string]string              // commit SHA -> parent commit SHA
	trees     map[string]map[string]treeNode // tree SHA -> path -> blob node
	blobs     map[string][]byte              // blob SHA -> content
	branches  map[string]string              // "agent/x" -> head SHA
	prs       map[int]*fakePR
	nextPR    int
	ops       []string
	tamperSHA bool // 令 CreateBlob 返回错误哈希
	tamperTr  bool // 令 CreateTree 返回被篡改的树
}

func sha1hex(s string) string {
	sum := sha1.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

func treeSHA(m map[string]treeNode) string {
	paths := make([]string, 0, len(m))
	for p := range m {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	var b strings.Builder
	for _, p := range paths {
		n := m[p]
		fmt.Fprintf(&b, "%s\x00%s\x00%s\n", p, n.Mode, n.SHA)
	}
	return sha1hex(b.String())
}

// newFakeGitHub 以给定基准文件集合构造固件；所有文件为 100644 普通文本。
func newFakeGitHub(t *testing.T, files map[string]string) *fakeGitHub {
	t.Helper()
	f := &fakeGitHub{
		owner:    "fixture-owner",
		repo:     "student-app",
		commits:  map[string]string{},
		parents:  map[string]string{},
		trees:    map[string]map[string]treeNode{},
		blobs:    map[string][]byte{},
		branches: map[string]string{},
		prs:      map[int]*fakePR{},
	}
	base := make(map[string]treeNode, len(files))
	for p, content := range files {
		sha := policy.BlobSHA([]byte(content))
		f.blobs[sha] = []byte(content)
		base[p] = treeNode{Mode: "100644", Type: "blob", SHA: sha}
	}
	tree := treeSHA(base)
	f.trees[tree] = base
	f.baseSHA = sha1hex("commit:" + tree)
	f.commits[f.baseSHA] = tree
	return f
}

func (f *fakeGitHub) record(op string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops = append(f.ops, op)
}

func (f *fakeGitHub) writes() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, op := range f.ops {
		if !strings.HasPrefix(op, "GET ") {
			out = append(out, op)
		}
	}
	return out
}

func (f *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.record(r.Method + " " + r.URL.Path)
	prefix := "/repos/" + f.owner + "/" + f.repo + "/"
	if !strings.HasPrefix(r.URL.Path, prefix) {
		http.NotFound(w, r)
		return
	}
	route := strings.TrimPrefix(r.URL.Path, prefix)
	switch {
	case r.Method == http.MethodGet && strings.HasPrefix(route, "git/commits/"):
		f.getCommit(w, strings.TrimPrefix(route, "git/commits/"))
	case r.Method == http.MethodGet && strings.HasPrefix(route, "git/trees/"):
		f.getTree(w, strings.TrimPrefix(route, "git/trees/"))
	case r.Method == http.MethodGet && strings.HasPrefix(route, "git/blobs/"):
		f.getBlob(w, strings.TrimPrefix(route, "git/blobs/"))
	case r.Method == http.MethodPost && route == "git/blobs":
		f.createBlob(w, r)
	case r.Method == http.MethodPost && route == "git/trees":
		f.createTree(w, r)
	case r.Method == http.MethodPost && route == "git/commits":
		f.createCommit(w, r)
	case r.Method == http.MethodGet && strings.HasPrefix(route, "git/ref/"):
		f.getRef(w, strings.TrimPrefix(route, "git/ref/"))
	case r.Method == http.MethodPost && route == "git/refs":
		f.createRef(w, r)
	case r.Method == http.MethodPatch && strings.HasPrefix(route, "git/refs/"):
		f.updateRef(w, r, strings.TrimPrefix(route, "git/refs/"))
	case r.Method == http.MethodGet && route == "pulls":
		f.listPulls(w)
	case r.Method == http.MethodPost && route == "pulls":
		f.createPull(w, r)
	case r.Method == http.MethodPatch && strings.HasPrefix(route, "pulls/"):
		f.editPull(w, r, strings.TrimPrefix(route, "pulls/"))
	default:
		http.NotFound(w, r)
	}
}

func writeJSONBody(w http.ResponseWriter, body any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(body)
}

func (f *fakeGitHub) getCommit(w http.ResponseWriter, sha string) {
	f.mu.Lock()
	tree, ok := f.commits[sha]
	f.mu.Unlock()
	if !ok {
		http.NotFound(w, nil)
		return
	}
	writeJSONBody(w, map[string]any{"sha": sha, "tree": map[string]string{"sha": tree}})
}

func (f *fakeGitHub) getTree(w http.ResponseWriter, sha string) {
	f.mu.Lock()
	tree, ok := f.trees[sha]
	defer f.mu.Unlock()
	if !ok {
		http.NotFound(w, nil)
		return
	}
	paths := make([]string, 0, len(tree))
	for p := range tree {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	entries := make([]map[string]any, 0, len(paths))
	for _, p := range paths {
		n := tree[p]
		entries = append(entries, map[string]any{"path": p, "mode": n.Mode, "type": n.Type, "sha": n.SHA, "size": len(f.blobs[n.SHA])})
	}
	writeJSONBody(w, map[string]any{"sha": sha, "truncated": false, "tree": entries})
}

func (f *fakeGitHub) getBlob(w http.ResponseWriter, sha string) {
	f.mu.Lock()
	content, ok := f.blobs[sha]
	f.mu.Unlock()
	if !ok {
		http.NotFound(w, nil)
		return
	}
	_, _ = w.Write(content)
}

func (f *fakeGitHub) createBlob(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Content  string `json:"content"`
		Encoding string `json:"encoding"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Encoding != "base64" {
		http.Error(w, "bad blob", http.StatusBadRequest)
		return
	}
	content, err := base64.StdEncoding.DecodeString(body.Content)
	if err != nil {
		http.Error(w, "bad base64", http.StatusBadRequest)
		return
	}
	sha := policy.BlobSHA(content)
	f.mu.Lock()
	f.blobs[sha] = content
	tamper := f.tamperSHA
	f.mu.Unlock()
	if tamper {
		sha = strings.Repeat("0", 40)
	}
	writeJSONBody(w, map[string]string{"sha": sha})
}

func (f *fakeGitHub) createTree(w http.ResponseWriter, r *http.Request) {
	var body struct {
		BaseTree string `json:"base_tree"`
		Tree     []struct {
			Path string  `json:"path"`
			Mode string  `json:"mode"`
			Type string  `json:"type"`
			SHA  *string `json:"sha"`
		} `json:"tree"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "bad tree", http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	next := make(map[string]treeNode, len(f.trees[body.BaseTree]))
	for p, n := range f.trees[body.BaseTree] {
		next[p] = n
	}
	for _, e := range body.Tree {
		if e.SHA == nil {
			delete(next, e.Path)
			continue
		}
		next[e.Path] = treeNode{Mode: e.Mode, Type: e.Type, SHA: *e.SHA}
	}
	sha := treeSHA(next)
	if f.tamperTr {
		next["unexpected.txt"] = treeNode{Mode: "100644", Type: "blob", SHA: strings.Repeat("e", 40)}
	}
	f.trees[sha] = next
	f.mu.Unlock()
	writeJSONBody(w, map[string]any{"sha": sha, "tree": []any{}})
}

func (f *fakeGitHub) createCommit(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Message string   `json:"message"`
		Tree    string   `json:"tree"`
		Parents []string `json:"parents"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Parents) != 1 {
		http.Error(w, "bad commit", http.StatusBadRequest)
		return
	}
	sha := sha1hex("commit:" + body.Tree + ":" + body.Parents[0] + ":" + body.Message)
	f.mu.Lock()
	f.commits[sha] = body.Tree
	f.parents[sha] = body.Parents[0]
	f.mu.Unlock()
	writeJSONBody(w, map[string]string{"sha": sha})
}

func (f *fakeGitHub) getRef(w http.ResponseWriter, ref string) {
	branch := strings.TrimPrefix(ref, "heads/")
	f.mu.Lock()
	head, ok := f.branches[branch]
	f.mu.Unlock()
	if !ok {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"Not Found"}`))
		return
	}
	writeJSONBody(w, map[string]any{"ref": "refs/" + ref, "object": map[string]string{"sha": head, "type": "commit"}})
}

func (f *fakeGitHub) createRef(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "bad ref", http.StatusBadRequest)
		return
	}
	branch := strings.TrimPrefix(body.Ref, "refs/heads/")
	f.mu.Lock()
	f.branches[branch] = body.SHA
	f.mu.Unlock()
	writeJSONBody(w, map[string]any{"ref": body.Ref, "object": map[string]string{"sha": body.SHA, "type": "commit"}})
}

func (f *fakeGitHub) updateRef(w http.ResponseWriter, r *http.Request, refPath string) {
	var body struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "bad ref", http.StatusBadRequest)
		return
	}
	branch := strings.TrimPrefix(refPath, "heads/")
	f.mu.Lock()
	f.branches[branch] = body.SHA
	f.mu.Unlock()
	writeJSONBody(w, map[string]any{"ref": "refs/" + refPath, "object": map[string]string{"sha": body.SHA, "type": "commit"}})
}

func (f *fakeGitHub) listPulls(w http.ResponseWriter) {
	f.mu.Lock()
	out := make([]map[string]any, 0, len(f.prs))
	nums := make([]int, 0, len(f.prs))
	for n := range f.prs {
		nums = append(nums, n)
	}
	sort.Ints(nums)
	for _, n := range nums {
		pr := f.prs[n]
		out = append(out, map[string]any{"number": pr.Number, "head": map[string]string{"ref": pr.Head}, "html_url": pr.URL})
	}
	f.mu.Unlock()
	writeJSONBody(w, out)
}

func (f *fakeGitHub) createPull(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Title string `json:"title"`
		Head  string `json:"head"`
		Body  string `json:"body"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "bad pull", http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.nextPR++
	number := f.nextPR
	pr := &fakePR{Number: number, Title: body.Title, Body: body.Body, Head: body.Head}
	pr.URL = fmt.Sprintf("https://github.com/%s/%s/pull/%d", f.owner, f.repo, number)
	f.prs[number] = pr
	f.mu.Unlock()
	writeJSONBody(w, pr)
}

func (f *fakeGitHub) editPull(w http.ResponseWriter, r *http.Request, raw string) {
	var number int
	if _, err := fmt.Sscanf(raw, "%d", &number); err != nil {
		http.Error(w, "bad number", http.StatusBadRequest)
		return
	}
	var body struct {
		Title string `json:"title"`
		Body  string `json:"body"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.mu.Lock()
	pr, ok := f.prs[number]
	if ok {
		pr.Title, pr.Body = body.Title, body.Body
	}
	f.mu.Unlock()
	if !ok {
		http.NotFound(w, nil)
		return
	}
	writeJSONBody(w, pr)
}

// submitServer 启动回环 TLS 固件并返回经受控传输接入的提交器。
func submitServer(t *testing.T, fake *fakeGitHub, token string) *Submitter {
	t.Helper()
	server := httptest.NewTLSServer(fake)
	t.Cleanup(server.Close)
	origin, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	submitter, err := newSubmitter(fake.owner, token, transportFunc(func(req *http.Request) (*http.Response, error) {
		local := req.Clone(req.Context())
		local.URL.Host, local.Host = origin.Host, origin.Host
		return server.Client().Transport.RoundTrip(local)
	}))
	if err != nil {
		t.Fatal(err)
	}
	return submitter
}

const (
	submitToken = "f02-synthetic-installation-token"
	submitNow   = "2026-11-25T00:00:00Z"
)

func baseFiles() map[string]string {
	return map[string]string{
		"README.md":                   "line1\nline2\nline3\n",
		"app.go":                      "package app\n",
		"migrations/0001_init.up.sql": "CREATE TABLE t (id int);\n",
	}
}

const modifyReadme = `diff --git a/README.md b/README.md
index 1111111..2222222 100644
--- a/README.md
+++ b/README.md
@@ -1,3 +1,3 @@
 line1
-line2
+LINE2
 line3
`

const addDoc = `diff --git a/docs/new.md b/docs/new.md
new file mode 100644
index 0000000..3333333
--- /dev/null
+++ b/docs/new.md
@@ -0,0 +1,2 @@
+hello
+world
`

func TestSubmitCreateFlow(t *testing.T) {
	fake := newFakeGitHub(t, baseFiles())
	submitter := submitServer(t, fake, submitToken)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := submitter.Submit(ctx, SubmitRequest{
		SessionID:       "sess-1",
		BaseSHA:         fake.baseSHA,
		ExpectedHeadSHA: fake.baseSHA,
		Title:           "feat: add doc and edit readme",
		Body:            "body",
		UnifiedDiff:     modifyReadme + addDoc,
	})
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	if res.Branch != "agent/sess-1" || res.PRNumber != 1 ||
		!strings.HasSuffix(res.PRURL, "/pull/1") || !gitSHA.MatchString(res.HeadSHA) {
		t.Fatalf("unexpected result: %+v", res)
	}
	if res.PreviousHeadSHA != fake.baseSHA || res.ParentSHA != fake.baseSHA || fake.parents[res.HeadSHA] != fake.baseSHA {
		t.Fatalf("first submit must parent the session base: %+v", res)
	}
	if head := fake.branches["agent/sess-1"]; head != res.HeadSHA {
		t.Fatalf("branch head %q != result %q", head, res.HeadSHA)
	}
	want := []string{
		"POST /repos/fixture-owner/student-app/git/blobs", // README.md
		"POST /repos/fixture-owner/student-app/git/blobs", // docs/new.md
		"POST /repos/fixture-owner/student-app/git/trees",
		"POST /repos/fixture-owner/student-app/git/commits",
		"POST /repos/fixture-owner/student-app/git/refs",
		"POST /repos/fixture-owner/student-app/pulls",
	}
	if got := fake.writes(); !equalStrings(got, want) {
		t.Fatalf("write sequence %v, want %v", got, want)
	}
}

func TestSubmitUpdateFlow(t *testing.T) {
	fake := newFakeGitHub(t, baseFiles())
	submitter := submitServer(t, fake, submitToken)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	first, err := submitter.Submit(ctx, SubmitRequest{
		SessionID: "sess-2", BaseSHA: fake.baseSHA, ExpectedHeadSHA: fake.baseSHA,
		Title: "feat: first", Body: "first", UnifiedDiff: modifyReadme,
	})
	if err != nil {
		t.Fatalf("first submit: %v", err)
	}
	fake.mu.Lock()
	fake.ops = nil
	fake.mu.Unlock()

	// 第二次提案仍以原会话 base_sha 为输入，但必须读取远端最新 head 的
	// Tree，并以第一次提案的新 head 为父提交，保留增量修改。
	res, err := submitter.Submit(ctx, SubmitRequest{
		SessionID: "sess-2", BaseSHA: fake.baseSHA, ExpectedHeadSHA: first.HeadSHA,
		Title: "feat: iterate", Body: "second", UnifiedDiff: addDoc,
	})
	if err != nil {
		t.Fatalf("incremental submit: %v", err)
	}
	if res.PRNumber != first.PRNumber {
		t.Fatalf("expected managed PR %d, got %d", first.PRNumber, res.PRNumber)
	}
	if res.PreviousHeadSHA != first.HeadSHA || res.ParentSHA != first.HeadSHA || fake.parents[res.HeadSHA] != first.HeadSHA {
		t.Fatalf("incremental submit must parent remote head %s: %+v", first.HeadSHA, res)
	}
	finalTree := fake.trees[fake.commits[res.HeadSHA]]
	if got := finalTree["README.md"].SHA; got != policy.BlobSHA([]byte("line1\nLINE2\nline3\n")) {
		t.Fatalf("incremental tree lost first submit's README change: %s", got)
	}
	if _, ok := finalTree["docs/new.md"]; !ok {
		t.Fatal("incremental tree is missing docs/new.md")
	}
	want := []string{
		"POST /repos/fixture-owner/student-app/git/blobs",
		"POST /repos/fixture-owner/student-app/git/trees",
		"POST /repos/fixture-owner/student-app/git/commits",
		"PATCH /repos/fixture-owner/student-app/git/refs/heads/agent/sess-2",
		"PATCH /repos/fixture-owner/student-app/pulls/1",
	}
	if got := fake.writes(); !equalStrings(got, want) {
		t.Fatalf("write sequence %v, want %v", got, want)
	}
}

func TestSubmitRejectsBeforeRemoteWrite(t *testing.T) {
	for _, tc := range []struct {
		name   string
		diff   string
		code   string
		status int
	}{
		{
			name: "protected-path",
			diff: "diff --git a/.github/workflows/ci.yml b/.github/workflows/ci.yml\n" +
				"new file mode 100644\n--- /dev/null\n+++ b/.github/workflows/ci.yml\n@@ -0,0 +1,1 @@\n+x\n",
			code: policy.ErrCodeProtectedPath, status: policy.StatusProtectedPath,
		},
		{
			name: "executable-mode",
			diff: "diff --git a/run.sh b/run.sh\nnew file mode 100755\n--- /dev/null\n+++ b/run.sh\n@@ -0,0 +1,1 @@\n+#!/bin/sh\n",
			code: policy.ErrCodePatchInvalid, status: policy.StatusPatchInvalid,
		},
		{
			name: "historical-migration-delete",
			diff: "diff --git a/migrations/0001_init.up.sql b/migrations/0001_init.up.sql\n" +
				"deleted file mode 100644\n--- a/migrations/0001_init.up.sql\n+++ /dev/null\n@@ -1,1 +0,0 @@\n-CREATE TABLE t (id int);\n",
			code: policy.ErrCodeProtectedPath, status: policy.StatusProtectedPath,
		},
		{
			name: "destructive-migration",
			diff: "diff --git a/migrations/0002_bad.up.sql b/migrations/0002_bad.up.sql\n" +
				"new file mode 100644\n--- /dev/null\n+++ b/migrations/0002_bad.up.sql\n@@ -0,0 +1,1 @@\n+DROP TABLE t;\n",
			code: policy.ErrCodeProtectedPath, status: policy.StatusProtectedPath,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeGitHub(t, baseFiles())
			submitter := submitServer(t, fake, submitToken)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_, err := submitter.Submit(ctx, SubmitRequest{
				SessionID: "sess-x", BaseSHA: fake.baseSHA, ExpectedHeadSHA: fake.baseSHA,
				Title: "t", UnifiedDiff: tc.diff,
			})
			var perr *policy.Error
			if !errors.As(err, &perr) || perr.ErrCode != tc.code || perr.Status != tc.status {
				t.Fatalf("want policy %s, got %v", tc.code, err)
			}
			if writes := fake.writes(); len(writes) != 0 {
				t.Fatalf("policy rejection must not write remote objects: %v", writes)
			}
		})
	}
}

func TestSubmitCASConflict(t *testing.T) {
	fake := newFakeGitHub(t, baseFiles())
	fake.branches["agent/sess-3"] = sha1hex("remote-head")
	submitter := submitServer(t, fake, submitToken)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := submitter.Submit(ctx, SubmitRequest{
		SessionID: "sess-3", BaseSHA: fake.baseSHA, ExpectedHeadSHA: fake.baseSHA,
		Title: "t", UnifiedDiff: addDoc,
	})
	var serr *SubmitError
	if !errors.As(err, &serr) || serr.ErrCode != ErrCodeCASConflict || serr.Status != http.StatusConflict {
		t.Fatalf("want cas conflict, got %v", err)
	}
	if writes := fake.writes(); len(writes) != 0 {
		t.Fatalf("cas conflict must not write remote objects: %v", writes)
	}
}

func TestSubmitFirstExpectedMustBindBase(t *testing.T) {
	fake := newFakeGitHub(t, baseFiles())
	submitter := submitServer(t, fake, submitToken)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := submitter.Submit(ctx, SubmitRequest{
		SessionID: "sess-4", BaseSHA: fake.baseSHA, ExpectedHeadSHA: strings.Repeat("9", 40),
		Title: "t", UnifiedDiff: addDoc,
	})
	var serr *SubmitError
	if !errors.As(err, &serr) || serr.ErrCode != ErrCodeCASConflict {
		t.Fatalf("want cas conflict, got %v", err)
	}
}

func TestSubmitBlobHashMismatch(t *testing.T) {
	fake := newFakeGitHub(t, baseFiles())
	fake.tamperSHA = true
	submitter := submitServer(t, fake, submitToken)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := submitter.Submit(ctx, SubmitRequest{
		SessionID: "sess-5", BaseSHA: fake.baseSHA, ExpectedHeadSHA: fake.baseSHA,
		Title: "t", UnifiedDiff: addDoc,
	})
	var serr *SubmitError
	if !errors.As(err, &serr) || serr.ErrCode != ErrCodeSubmitFailed {
		t.Fatalf("want submit failed, got %v", err)
	}
}

func TestSubmitRemoteTreeMismatch(t *testing.T) {
	fake := newFakeGitHub(t, baseFiles())
	fake.tamperTr = true
	submitter := submitServer(t, fake, submitToken)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := submitter.Submit(ctx, SubmitRequest{
		SessionID: "sess-6", BaseSHA: fake.baseSHA, ExpectedHeadSHA: fake.baseSHA,
		Title: "t", UnifiedDiff: addDoc,
	})
	var serr *SubmitError
	if !errors.As(err, &serr) || serr.ErrCode != ErrCodeSubmitFailed {
		t.Fatalf("want submit failed, got %v", err)
	}
}

func TestSubmitRejectsForeignHost(t *testing.T) {
	// 受控传输必须拒绝非 https://api.github.com 的拨号目标。
	tr := submitTransport{next: transportFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("transport must not dial a foreign host")
		return nil, io.EOF
	})}
	req, err := http.NewRequest(http.MethodGet, "http://169.254.169.254/latest/meta-data", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tr.RoundTrip(req); !errors.Is(err, errSubmit) {
		t.Fatalf("want errSubmit, got %v", err)
	}
	req.URL.Scheme = "https"
	req.URL.Host = "api.github.com"
	req.URL.Path = "/repos/o/student-app/git/blobs"
	req.Method = http.MethodDelete
	if _, err := tr.RoundTrip(req); !errors.Is(err, errSubmit) {
		t.Fatalf("disallowed method must be rejected, got %v", err)
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestWorkspaceMatchesSubmittedTree(t *testing.T) {
	f := newFakeGitHub(t, map[string]string{"main.go": "package main\n", "go.mod": "module demo\n", ".env": "ignored", "secrets/db_app_password": "ignored"})
	s := submitServer(t, f, submitToken)
	ctx := context.Background()
	diff := strings.ReplaceAll(addDoc, "docs/new.md", "Dockerfile")
	files, err := s.Workspace(ctx, f.baseSHA, diff)
	if err != nil || len(files) != 3 || string(files["Dockerfile"]) != "hello\nworld\n" || len(f.branches) != 0 {
		t.Fatalf("preview: %v %v", files, err)
	}
	res, err := s.Submit(ctx, SubmitRequest{SessionID: "sess-1", BaseSHA: f.baseSHA, ExpectedHeadSHA: f.baseSHA, Title: "build", UnifiedDiff: diff})
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range files {
		if got := f.trees[f.commits[res.HeadSHA]][name].SHA; got != policy.BlobSHA(data) {
			t.Fatalf("PR differs at %s", name)
		}
	}
	if _, err := s.Workspace(ctx, res.HeadSHA, diff); err == nil {
		t.Fatal("duplicate addition accepted on latest head")
	}
	if _, err := s.Workspace(ctx, res.HeadSHA, strings.ReplaceAll(addDoc, "docs/new.md", ".github/test.yml")); err == nil {
		t.Fatal("protected path accepted")
	}
}

func TestWorkspacePreservesGoReferencesButRejectsCredentials(t *testing.T) {
	for _, tc := range []struct {
		path, content string
		ok            bool
	}{
		{"main.go", "package example\nconst defaultPasswordFile = \"/run/secrets/db_app_password\"", true},
		{"db.go", "package example\nfunc configure(password string) { cfg.Password = password }", true},
		{"db.go", "package example\nfunc configure() { cfg.Password = \"plaintext-password\" }", false},
		{"db.go", "package example\nfunc configure(password string) { cfg.Password = password }\n// password=plaintext-password", false},
		{"Dockerfile", "ENV password=plaintext-password", false},
	} {
		if safeWorkspaceFile(tc.path, []byte(tc.content)) != tc.ok {
			t.Errorf("unexpected workspace check for %q", tc.content)
		}
	}
}
