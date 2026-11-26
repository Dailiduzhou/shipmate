package main

import (
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/Dailiduzhou/shipmate/internal/policy"
)

type proposalTreeEntry struct {
	Mode string
	SHA  string
}

type proposalFixture struct {
	srv *httptest.Server

	mu       sync.Mutex
	commits  map[string]string
	parents  map[string]string
	trees    map[string]map[string]proposalTreeEntry
	blobs    map[string][]byte
	branches map[string]string
	prTitle  string
	prBody   string
	prHead   string
	prOpen   bool
	writes   int
	requests int
}

func proposalSHA(parts ...string) string {
	h := sha1.New()
	for _, part := range parts {
		_, _ = io.WriteString(h, part)
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func proposalTreeSHA(tree map[string]proposalTreeEntry) string {
	paths := make([]string, 0, len(tree))
	for path := range tree {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	parts := make([]string, 0, len(paths)*3)
	for _, path := range paths {
		entry := tree[path]
		parts = append(parts, path, entry.Mode, entry.SHA)
	}
	return proposalSHA(parts...)
}

func startProposalFixture(t *testing.T, pki testPKI) *proposalFixture {
	t.Helper()
	f := &proposalFixture{
		commits:  map[string]string{},
		parents:  map[string]string{},
		trees:    map[string]map[string]proposalTreeEntry{},
		blobs:    map[string][]byte{},
		branches: map[string]string{},
	}
	baseTree := map[string]proposalTreeEntry{}
	for path, content := range map[string]string{
		"README.md":                   "line1\nline2\nline3\n",
		"migrations/0001_init.up.sql": "CREATE TABLE t (id int);\n",
	} {
		sha := policy.BlobSHA([]byte(content))
		f.blobs[sha] = []byte(content)
		baseTree[path] = proposalTreeEntry{Mode: "100644", SHA: sha}
	}
	baseTreeSHA := proposalTreeSHA(baseTree)
	f.trees[baseTreeSHA] = baseTree
	f.commits[fixtureBaseSHA] = baseTreeSHA

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.requests++
		if r.Method != http.MethodGet {
			f.writes++
		}
		f.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer "+fixtureToken {
			http.Error(w, "missing installation token", http.StatusUnauthorized)
			return
		}
		prefix := "/repos/" + fixtureOwner + "/student-app/"
		if !strings.HasPrefix(r.URL.Path, prefix) {
			http.NotFound(w, r)
			return
		}
		route := strings.TrimPrefix(r.URL.Path, prefix)
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(route, "git/commits/"):
			f.getProposalCommit(w, strings.TrimPrefix(route, "git/commits/"))
		case r.Method == http.MethodGet && strings.HasPrefix(route, "git/trees/"):
			f.getProposalTree(w, r, strings.TrimPrefix(route, "git/trees/"))
		case r.Method == http.MethodGet && strings.HasPrefix(route, "git/blobs/"):
			f.getProposalBlob(w, strings.TrimPrefix(route, "git/blobs/"))
		case r.Method == http.MethodGet && strings.HasPrefix(route, "git/ref/"):
			f.getProposalRef(w, strings.TrimPrefix(route, "git/ref/"))
		case r.Method == http.MethodPost && route == "git/blobs":
			f.createProposalBlob(w, r)
		case r.Method == http.MethodPost && route == "git/trees":
			f.createProposalTree(w, r)
		case r.Method == http.MethodPost && route == "git/commits":
			f.createProposalCommit(w, r)
		case r.Method == http.MethodPost && route == "git/refs":
			f.createProposalRef(w, r)
		case r.Method == http.MethodPatch && strings.HasPrefix(route, "git/refs/"):
			f.updateProposalRef(w, r, strings.TrimPrefix(route, "git/refs/"))
		case r.Method == http.MethodGet && route == "pulls":
			f.listProposalPulls(w)
		case r.Method == http.MethodPost && route == "pulls":
			f.createProposalPull(w, r)
		case r.Method == http.MethodPatch && route == "pulls/1":
			f.editProposalPull(w, r)
		default:
			http.NotFound(w, r)
		}
	})
	srv := httptest.NewUnstartedServer(mux)
	cert, err := tls.X509KeyPair(pki.leaves["github"].cert, pki.leaves["github"].key)
	if err != nil {
		t.Fatalf("github proposal fixture cert: %v", err)
	}
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13}
	srv.StartTLS()
	f.srv = srv
	t.Cleanup(srv.Close)
	return f
}

func (f *proposalFixture) getProposalCommit(w http.ResponseWriter, sha string) {
	f.mu.Lock()
	tree, ok := f.commits[sha]
	f.mu.Unlock()
	if !ok {
		http.NotFound(w, nil)
		return
	}
	writeJSONBody(w, map[string]any{"sha": sha, "tree": map[string]string{"sha": tree}})
}

func (f *proposalFixture) getProposalTree(w http.ResponseWriter, r *http.Request, sha string) {
	if r.URL.Query().Get("recursive") != "1" {
		http.Error(w, "recursive required", http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	tree, ok := f.trees[sha]
	f.mu.Unlock()
	if !ok {
		http.NotFound(w, nil)
		return
	}
	paths := make([]string, 0, len(tree))
	for path := range tree {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	entries := make([]map[string]any, 0, len(paths))
	for _, path := range paths {
		entry := tree[path]
		entries = append(entries, map[string]any{
			"path": path, "mode": entry.Mode, "type": "blob", "sha": entry.SHA,
		})
	}
	writeJSONBody(w, map[string]any{"sha": sha, "truncated": false, "tree": entries})
}

func (f *proposalFixture) getProposalBlob(w http.ResponseWriter, sha string) {
	f.mu.Lock()
	content, ok := f.blobs[sha]
	f.mu.Unlock()
	if !ok {
		http.NotFound(w, nil)
		return
	}
	_, _ = w.Write(content)
}

func (f *proposalFixture) getProposalRef(w http.ResponseWriter, ref string) {
	branch := strings.TrimPrefix(ref, "heads/")
	f.mu.Lock()
	head, ok := f.branches[branch]
	f.mu.Unlock()
	if !ok {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"message":"Not Found"}`)
		return
	}
	writeJSONBody(w, map[string]any{"ref": "refs/" + ref, "object": map[string]string{"sha": head, "type": "commit"}})
}

func (f *proposalFixture) createProposalBlob(w http.ResponseWriter, r *http.Request) {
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
	f.mu.Unlock()
	writeJSONBody(w, map[string]string{"sha": sha})
}

func (f *proposalFixture) createProposalTree(w http.ResponseWriter, r *http.Request) {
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
	defer f.mu.Unlock()
	base, ok := f.trees[body.BaseTree]
	if !ok {
		http.Error(w, "unknown base tree", http.StatusBadRequest)
		return
	}
	next := make(map[string]proposalTreeEntry, len(base)+len(body.Tree))
	for path, entry := range base {
		next[path] = entry
	}
	for _, entry := range body.Tree {
		if entry.SHA == nil {
			delete(next, entry.Path)
		} else {
			next[entry.Path] = proposalTreeEntry{Mode: entry.Mode, SHA: *entry.SHA}
		}
	}
	sha := proposalTreeSHA(next)
	f.trees[sha] = next
	writeJSONBody(w, map[string]any{"sha": sha, "tree": []any{}})
}

func (f *proposalFixture) createProposalCommit(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Message string   `json:"message"`
		Tree    string   `json:"tree"`
		Parents []string `json:"parents"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Parents) != 1 {
		http.Error(w, "bad commit", http.StatusBadRequest)
		return
	}
	sha := proposalSHA("commit", body.Tree, body.Parents[0], body.Message)
	f.mu.Lock()
	f.commits[sha] = body.Tree
	f.parents[sha] = body.Parents[0]
	f.mu.Unlock()
	writeJSONBody(w, map[string]string{"sha": sha})
}

func (f *proposalFixture) createProposalRef(w http.ResponseWriter, r *http.Request) {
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

func (f *proposalFixture) updateProposalRef(w http.ResponseWriter, r *http.Request, ref string) {
	var body struct {
		SHA   string `json:"sha"`
		Force bool   `json:"force"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Force {
		http.Error(w, "bad ref update", http.StatusBadRequest)
		return
	}
	branch := strings.TrimPrefix(ref, "heads/")
	f.mu.Lock()
	f.branches[branch] = body.SHA
	f.mu.Unlock()
	writeJSONBody(w, map[string]any{"ref": "refs/" + ref, "object": map[string]string{"sha": body.SHA, "type": "commit"}})
}

func (f *proposalFixture) listProposalPulls(w http.ResponseWriter) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.prOpen {
		writeJSONBody(w, []any{})
		return
	}
	writeJSONBody(w, []map[string]any{{
		"number": 1, "head": map[string]string{"ref": f.prHead},
		"html_url": "https://github.com/fixture-owner/student-app/pull/1",
	}})
}

func (f *proposalFixture) createProposalPull(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Title string `json:"title"`
		Head  string `json:"head"`
		Body  string `json:"body"`
		Base  string `json:"base"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Base != "main" {
		http.Error(w, "bad pull", http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.prTitle, f.prBody, f.prHead, f.prOpen = body.Title, body.Body, body.Head, true
	f.mu.Unlock()
	writeJSONBody(w, map[string]any{
		"number": 1, "title": body.Title, "body": body.Body,
		"html_url": "https://github.com/fixture-owner/student-app/pull/1",
	})
}

func (f *proposalFixture) editProposalPull(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Title string `json:"title"`
		Body  string `json:"body"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "bad pull edit", http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.prTitle, f.prBody = body.Title, body.Body
	f.mu.Unlock()
	writeJSONBody(w, map[string]any{
		"number": 1, "title": body.Title, "body": body.Body,
		"html_url": "https://github.com/fixture-owner/student-app/pull/1",
	})
}

const proposalModifyReadme = `diff --git a/README.md b/README.md
index 1111111..2222222 100644
--- a/README.md
+++ b/README.md
@@ -1,3 +1,3 @@
 line1
-line2
+LINE2
 line3
`

const proposalAddDoc = `diff --git a/docs/new.md b/docs/new.md
new file mode 100644
index 0000000..3333333
--- /dev/null
+++ b/docs/new.md
@@ -0,0 +1,2 @@
+hello
+world
`

type proposalReply struct {
	Result struct {
		StructuredContent struct {
			Branch          string `json:"branch"`
			HeadSHA         string `json:"head_sha"`
			PreviousHeadSHA string `json:"previous_head_sha"`
			ParentSHA       string `json:"parent_sha"`
			PRNumber        int64  `json:"pr_number"`
			PRURL           string `json:"pr_url"`
		} `json:"structuredContent"`
	} `json:"result"`
	Error struct {
		Data map[string]string `json:"data"`
	} `json:"error"`
}

func callProposal(t *testing.T, client *http.Client, base, token string, id int, args map[string]any) (int, []byte, proposalReply) {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": id, "method": "tools/call",
		"params": map[string]any{"name": "proposal.submit", "arguments": args},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := callMCP(t, client, base, "Bearer "+token, string(body))
	var reply proposalReply
	if err := json.Unmarshal(got.body, &reply); err != nil {
		t.Fatalf("proposal reply is not JSON: %v: %s", err, got.body)
	}
	return got.status, got.body, reply
}

func proposalArgs(base, expected, title, diff string) map[string]any {
	return map[string]any{
		"base_sha": base, "expected_head_sha": expected, "title": title,
		"body": "managed proposal", "unified_diff": diff,
	}
}

func TestBrokerProposalSubmitChainsRemoteHead(t *testing.T) {
	dir := t.TempDir()
	pki := newTestPKI(t)
	pki.write(t, dir)
	fixture := startProposalFixture(t, pki)
	tokenOut := filepath.Join(dir, "session", "token.json")
	proc := startBroker(t, brokerEnv(t, dir, fixture.srv.URL, tokenOut), pki)
	base := "https://" + proc.addr
	agent := mtlsClient(t, pki, "agent")
	token := readTokenFile(t, tokenOut)

	tools := callMCP(t, agent, base, "Bearer "+token,
		`{"jsonrpc":"2.0","id":90,"method":"tools/list","params":{}}`)
	if tools.status != http.StatusOK || !strings.Contains(string(tools.body), `"name":"proposal.submit"`) ||
		!strings.Contains(string(tools.body), `"base_sha"`) || !strings.Contains(string(tools.body), `"expected_head_sha"`) {
		t.Fatalf("tools/list must discover proposal.submit and its required fields: %d %s", tools.status, tools.body)
	}

	status, raw, first := callProposal(t, agent, base, token, 1,
		proposalArgs(fixtureBaseSHA, fixtureBaseSHA, "first", proposalModifyReadme))
	if status != http.StatusOK {
		t.Fatalf("first proposal.submit = %d: %s", status, raw)
	}
	firstResult := first.Result.StructuredContent
	if firstResult.HeadSHA == "" || firstResult.PRNumber != 1 ||
		firstResult.PreviousHeadSHA != fixtureBaseSHA || firstResult.ParentSHA != fixtureBaseSHA {
		t.Fatalf("unexpected first result: %+v", firstResult)
	}
	if !strings.Contains(string(raw), `"previous_head_sha"`) || !strings.Contains(string(raw), `"parent_sha"`) {
		t.Fatalf("text and structured results must expose parent metadata: %s", raw)
	}

	status, raw, second := callProposal(t, agent, base, token, 2,
		proposalArgs(fixtureBaseSHA, firstResult.HeadSHA, "second", proposalAddDoc))
	if status != http.StatusOK {
		t.Fatalf("incremental proposal.submit = %d: %s", status, raw)
	}
	secondResult := second.Result.StructuredContent
	if secondResult.PreviousHeadSHA != firstResult.HeadSHA || secondResult.ParentSHA != firstResult.HeadSHA {
		t.Fatalf("incremental result must use first remote head: first=%s second=%+v", firstResult.HeadSHA, secondResult)
	}
	fixture.mu.Lock()
	parent := fixture.parents[secondResult.HeadSHA]
	finalTree := fixture.trees[fixture.commits[secondResult.HeadSHA]]
	readmeSHA := finalTree["README.md"].SHA
	_, docExists := finalTree["docs/new.md"]
	fixture.mu.Unlock()
	if parent != firstResult.HeadSHA {
		t.Fatalf("remote commit parent = %s, want %s", parent, firstResult.HeadSHA)
	}
	if readmeSHA != policy.BlobSHA([]byte("line1\nLINE2\nline3\n")) || !docExists {
		t.Fatalf("incremental tree did not retain both changes: README=%s doc=%v", readmeSHA, docExists)
	}

	// A stale expected head is a CAS conflict, not an empty-input error.
	fixture.mu.Lock()
	writesBefore := fixture.writes
	fixture.mu.Unlock()
	status, raw, conflict := callProposal(t, agent, base, token, 3,
		proposalArgs(fixtureBaseSHA, fixtureBaseSHA, "stale", proposalAddDoc))
	if status != http.StatusConflict || conflict.Error.Data["code"] != "ERR_SUBMIT_CAS_CONFLICT" {
		t.Fatalf("stale head = %d %s, want 409 ERR_SUBMIT_CAS_CONFLICT", status, raw)
	}
	fixture.mu.Lock()
	if fixture.writes != writesBefore {
		fixture.mu.Unlock()
		t.Fatal("CAS conflict created remote writes")
	}
	fixture.mu.Unlock()

	// The request base is only an anti-spoofing check against the registered
	// session base; it can never select a different commit for the update.
	fixture.mu.Lock()
	requestsBefore := fixture.requests
	fixture.mu.Unlock()
	status, raw, spoof := callProposal(t, agent, base, token, 4,
		proposalArgs(strings.Repeat("e", 40), secondResult.HeadSHA, "spoof", proposalAddDoc))
	if status != http.StatusBadRequest || spoof.Error.Data["code"] != policy.ErrCodeRequestInvalid {
		t.Fatalf("base spoof = %d %s, want 400 ERR_REQUEST_INVALID", status, raw)
	}
	fixture.mu.Lock()
	if fixture.requests != requestsBefore {
		fixture.mu.Unlock()
		t.Fatal("base spoof reached GitHub")
	}
	fixture.mu.Unlock()

	for name, mutate := range map[string]func(map[string]any){
		"missing expected head": func(args map[string]any) { delete(args, "expected_head_sha") },
		"empty expected head":   func(args map[string]any) { args["expected_head_sha"] = "" },
		"unknown field":         func(args map[string]any) { args["session_id"] = "other" },
	} {
		t.Run(name, func(t *testing.T) {
			args := proposalArgs(fixtureBaseSHA, secondResult.HeadSHA, "invalid", proposalAddDoc)
			mutate(args)
			status, raw, reply := callProposal(t, agent, base, token, 5, args)
			if status != http.StatusBadRequest || reply.Error.Data["code"] != "ERR_SCHEMA_STRICT" {
				t.Fatalf("invalid input = %d %s, want 400 ERR_SCHEMA_STRICT", status, raw)
			}
		})
	}

	if err := proc.stop(); err != nil {
		t.Fatalf("stop broker: %v", err)
	}
	chain, err := os.ReadFile(filepath.Join(dir, "audit", "audit.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"action":"proposal.submit"`, `"phase":"intent"`, `"phase":"result"`, `"phase":"rejected"`} {
		if !strings.Contains(string(chain), want) {
			t.Fatalf("audit chain missing %s: %s", want, chain)
		}
	}
}
