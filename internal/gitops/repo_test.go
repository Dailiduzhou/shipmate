package gitops

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func inMemoryGitHub(h http.Handler) transportFunc {
	return func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Result(), nil
	}
}

func TestForRepoClients(t *testing.T) {
	ctx := context.Background()
	f := newFakeGitHub(t, baseFiles())
	f.repo = "my-python-app"
	const api = "https://fixture.test"
	prefix := "/repos/" + f.owner + "/" + f.repo + "/"
	tr := inMemoryGitHub(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Host != "fixture.test" || !strings.HasPrefix(r.URL.Path, prefix) {
			t.Fatalf("unexpected GitHub URL %s", r.URL)
		}
		if r.URL.Path == prefix+"actions/runs/42" {
			writeJSONBody(w, map[string]any{"id": 42, "head_sha": f.baseSHA, "path": ".github/workflows/ci.yaml", "status": "queued"})
			return
		}
		f.ServeHTTP(w, r)
	}))
	reader, err := NewGitHubReaderForRepoWithBase(f.owner, f.repo, submitToken, api, tr)
	if err != nil {
		t.Fatal(err)
	}
	data, err := reader.ReadText(ctx, f.baseSHA, []string{"app.go"})
	if err != nil || len(data) != 1 || string(data[0]) != "package app\n" {
		t.Fatalf("ReadText = %q, %v", data, err)
	}
	submitter, err := NewSubmitterForRepoWithBase(f.owner, f.repo, submitToken, api, tr)
	if err != nil {
		t.Fatal(err)
	}
	head := f.baseSHA
	for _, diff := range []string{modifyReadme, addDoc} {
		result, err := submitter.Submit(ctx, SubmitRequest{
			SessionID: "web", BaseSHA: f.baseSHA, ExpectedHeadSHA: head, UnifiedDiff: diff, Title: "test",
		})
		if err != nil || result.PRURL != "https://github.com/fixture-owner/my-python-app/pull/1" {
			t.Fatalf("Submit = %+v, %v", result, err)
		}
		head = result.HeadSHA
	}
	ci, err := NewCIReaderForRepoWithBase(f.owner, f.repo, submitToken, api, tr)
	if err != nil {
		t.Fatal(err)
	}
	run, err := ci.ReadRun(ctx, CIQuery{HeadSHA: f.baseSHA, RunID: 42, AllowedWorkflows: []string{"ci.yaml"}})
	if err != nil || run.RunID != 42 {
		t.Fatalf("ReadRun = %+v, %v", run, err)
	}

	for _, tc := range []struct {
		client       *http.Client
		method, path string
	}{
		{reader.client.Client(), "GET", "/repos/fixture-owner/student-app/git/commits/" + head},
		{submitter.client.Client(), "POST", "/repos/fixture-owner/student-app/git/trees"},
		{submitter.client.Client(), "PATCH", "/repos/other/my-python-app/pulls/1"},
		{submitter.client.Client(), "PATCH", prefix + "pulls/1/merge"},
		{submitter.client.Client(), "PATCH", prefix + "extra/pulls/1"},
		{submitter.client.Client(), "GET", prefix + "git/../../student-app/git/trees/" + head},
		{ci.client.Client(), "GET", "/repos/fixture-owner/my-python-app-extra/actions/runs"},
	} {
		req, err := http.NewRequest(tc.method, api+tc.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if resp, err := tc.client.Do(req); err == nil {
			resp.Body.Close()
			t.Errorf("transport accepted %s %s", tc.method, tc.path)
		}
	}
}

func TestForRepoNameValidation(t *testing.T) {
	for _, name := range []string{"", ".", "..", "a/b", "a%2Fb", "app ", "repo?x", strings.Repeat("a", 101)} {
		_, readErr := NewGitHubReaderForRepo("owner", name, submitToken)
		_, submitErr := NewSubmitterForRepo("owner", name, submitToken)
		_, ciErr := NewCIReaderForRepo("owner", name, submitToken)
		if readErr == nil || submitErr == nil || ciErr == nil {
			t.Errorf("accepted invalid repo %q (%v, %v, %v)", name, readErr, submitErr, ciErr)
		}
	}
	if _, err := NewGitHubReaderForRepo("owner", strings.Repeat("A._-", 25), submitToken); err != nil {
		t.Fatal(err)
	}
}

func TestWorkspaceWebProjects(t *testing.T) {
	files := map[string]string{}
	want := map[string][]byte{}
	for _, name := range []string{
		"Dockerfile", ".dockerignore", "go.mod", "go.sum", "requirements.txt", "pyproject.toml",
		"package.json", "package-lock.json", "tsconfig.json", "cmd/app/main.go", "server.py", "src/api_v2/app.py",
		"app.js", "src/lib/index.mjs", "src/app.cjs", "src/types.d.ts", "templates/index.html",
		"templates/pages/home.html", "static/site.css", "static/js/app.min.js", "static/docs/index.html", "migrations/001_x.up.sql",
	} {
		files[name] = "content\n"
		want[name] = []byte(files[name])
	}
	for _, name := range []string{
		".env", "secrets/key.py", "src/secrets/read.go", "node_modules/x/index.js", "src/node_modules/x.ts",
		".github/config.js", ".git/hooks/test.py", "venv/main.py", "src/.venv/test.py", "src/__pycache__/test.py",
		"src/../x.go", "dir.with.dot/app.js", "src/.hidden.py", "src/package.json", "src/templates/index.html",
		"templates/static.css", "static/image.png", "migrations/001_x.down.sql", "migrations/nested/001_x.up.sql",
	} {
		files[name] = "password=plaintext-password"
	}
	f := newFakeGitHub(t, files)
	s, err := NewSubmitterWithBase(f.owner, submitToken, "https://fixture.test", inMemoryGitHub(f))
	if err != nil {
		t.Fatal(err)
	}
	diff := strings.ReplaceAll(addDoc, "docs/new.md", "src/new.ts") + strings.ReplaceAll(addDoc, "docs/new.md", "src/secrets/new.py")
	want["src/new.ts"] = []byte("hello\nworld\n")
	got, err := s.Workspace(context.Background(), f.baseSHA, diff)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("Workspace = %q, %v", got, err)
	}
	for _, name := range []string{"app.py", "app.js", "app.ts", "templates/home.html", "static/style.css"} {
		if safeWorkspaceFile(name, []byte("package app\nfunc configure(password string) { cfg.Password = password }")) {
			t.Errorf("Go exception applied to %s", name)
		}
	}
}
