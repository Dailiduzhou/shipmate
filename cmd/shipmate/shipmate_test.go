package main

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Dailiduzhou/shipmate/internal/caddyctl"
	"github.com/Dailiduzhou/shipmate/internal/schema"
	"github.com/Dailiduzhou/shipmate/internal/statemachine"
)

const (
	githubURL  = "https://api.example.test"
	runtimeURL = "https://runtime.example.test"
	mockToken  = "synthetic-gh-value"
	mockKey    = "synthetic-runtime-value"
	sha        = "0123456789abcdef0123456789abcdef01234567"
	starter    = "../../examples/python-starter"
)

// Keep http.Client's real redirect handling, replacing only the wire with httptest.
type recorderTransport struct{ handler http.Handler }

func (m recorderTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		defer r.Body.Close()
	}
	rec := httptest.NewRecorder()
	m.handler.ServeHTTP(rec, r)
	return rec.Result(), nil
}

func stub(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	t.Setenv("GITHUB_TOKEN", mockToken)
	t.Setenv("SHIPMATE_RUNTIME_API_KEY", mockKey)
	t.Setenv("SHIPMATE_RUNTIME_API_KEY_FILE", "")
	t.Setenv("SHIPMATE_RUNTIME_URL", "")
	prev := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = prev })
	http.DefaultTransport = recorderTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Host == "api.example.test" {
			if r.Header.Get("Accept") != "application/vnd.github+json" || r.Header.Get("Authorization") != "Bearer "+mockToken || r.Header.Get("X-GitHub-Api-Version") != "2022-11-28" || r.UserAgent() != "shipmate-cli/1.0" {
				t.Error("incorrect GitHub credentials or headers")
			}
		}
		handler(w, r)
	})}
}

func invoke(t *testing.T, want int, input string, args ...string) (string, string) {
	t.Helper()
	var out, stderr bytes.Buffer
	code := run(args, strings.NewReader(input), &out, &stderr)
	combined := out.String() + stderr.String()
	for _, s := range []string{mockToken, mockKey} {
		if strings.Contains(combined, s) {
			t.Fatal("credential in output")
		}
	}
	if code != want {
		t.Fatalf("%s exit=%d want=%d\n%s", args[0], code, want, combined)
	}
	return out.String(), stderr.String()
}

func contains(t *testing.T, s string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(s, p) {
			t.Fatalf("missing %q in %s", p, s)
		}
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func write(t *testing.T, path, s string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(s), mode); err != nil {
		t.Fatal(err)
	}
}

func TestDoctor(t *testing.T) {
	invalid := false
	stub(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			t.Fatal("unexpected method")
		}
		switch r.URL.Path {
		case "/user":
			if invalid {
				http.Error(w, mockToken, 401)
				return
			}
			fmt.Fprint(w, `{"login":"beginner"}`)
		case "/v1/tasks":
			switch r.Header.Get("Authorization") {
			case "":
				w.WriteHeader(401)
			case "Bearer " + mockKey:
				fmt.Fprint(w, `{"tasks":[]}`)
			default:
				t.Fatal("incorrect runtime key")
			}
		default:
			t.Fatal(r.URL.Path)
		}
	})
	args := []string{"doctor", "--api-base", githubURL, "--runtime-url", runtimeURL, "--deployer-bin", "git"}
	out, _ := invoke(t, 0, "", args...)
	contains(t, out, "go", "git", "docker", "[OK] login=beginner", "[OK] runtime reachable, authenticated")
	t.Setenv("SHIPMATE_RUNTIME_API_KEY", "")
	out, _ = invoke(t, 0, "", args...)
	contains(t, out, "runtime reachable, auth enforced")
	file := filepath.Join(t.TempDir(), "runtime")
	write(t, file, mockKey+"\n", 0600)
	t.Setenv("SHIPMATE_RUNTIME_API_KEY_FILE", file)
	invalid = true
	out, _ = invoke(t, 1, "", append(args, "--json")...)
	if !json.Valid([]byte(out)) {
		t.Fatal(out)
	}
	contains(t, out, `"ok":false`, `"FAIL"`, "authenticated")
	t.Setenv("GITHUB_TOKEN", "")
	out, _ = invoke(t, 0, "", args...)
	contains(t, out, "[WARN]")
	write(t, file, "line1\nline2", 0600)
	invoke(t, 1, "", args...)
}

func TestInit(t *testing.T) {
	stub(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/Org/123_Demo":
			fmt.Fprint(w, `{"id":101}`)
		case "/repos/Org/ops":
			fmt.Fprint(w, `{"id":102}`)
		case "/repos/Org/ops/actions/workflows/release.yaml":
			fmt.Fprint(w, `{"id":103}`)
		default:
			t.Fatal(r.URL.Path)
		}
	})
	for _, mode := range []string{"team", "solo"} {
		dir := starter
		if mode == "solo" {
			dir += "/raw-beginner"
		}
		scan, err := scanAppDir(dir)
		if err != nil || scan.stack != "python" {
			t.Fatal(scan, err)
		}
		for _, item := range checks {
			if scan.ready[item] != (mode == "team") {
				t.Error(item, scan.ready)
			}
		}
		out := t.TempDir()
		args := []string{"init", "--dir", dir, "--app-repo", "Org/123_Demo", "--ops-repo", "Org/ops", "--mode", mode, "--out", out}
		if mode == "solo" {
			args = append(args, "--api-base", githubURL, "--resolve-github")
		}
		msg, _ := invoke(t, 0, "", args...)
		contains(t, msg, "python", "web-stateless")
		if mode == "solo" {
			contains(t, msg, "[缺少] /readyz", "shipmate deploy")
		}
		policy := read(t, out+"/ops/policies/host-policy.json")
		if err := schema.Validate(schema.NameHostPolicy, []byte(policy)); err != nil {
			t.Fatal(err)
		}
		contains(t, policy, "ghcr.io/org/", "app-123-demo", mode)
		if mode == "solo" {
			contains(t, policy, `"101"`, `"102"`, `"103"`)
		} else {
			contains(t, policy, `"0"`)
		}
		profile, err := caddyctl.LoadProfile(out + "/host/profile.conf")
		if err != nil {
			t.Fatal(err)
		}
		route, err := profile.Route(18080)
		if err != nil || !reflect.DeepEqual(route.AllowedOrigins, []string{"http://localhost"}) {
			t.Fatal(route, err)
		}
		if _, err = caddyctl.Render("../../student-ops/templates/Caddyfile.tmpl", route); err != nil {
			t.Fatal(err)
		}
		ci := read(t, out+"/app/.github/workflows/ci.yaml")
		contains(t, ci, "pull_request:", "python3 -m compileall .", "F05", "hadolint", "gitleaks", "docker buildx build")
		if strings.Contains(ci, "pull_request_target") {
			t.Error("unsafe trigger")
		}
		image := read(t, out+"/app/.github/workflows/image-publish.yaml")
		contains(t, image, "highest_migration_version: 0", "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855", "app-123-demo")
		_, publish, ok := strings.Cut(image, "\n  image-publish:")
		if !ok || strings.Contains(publish, "actions/checkout") {
			t.Error("F05")
		}
		contains(t, publish, "packages: write", "candidate.json")
		release := read(t, out+"/ops/.github/workflows/release.yaml")
		contains(t, release, "verify-candidate:", "publish-manifest:", "release-prod-", "manifest.json", "approval_mode="+mode)
		for _, gate := range []string{"environment: production", "approve-production"} {
			if strings.Contains(release, gate) != (mode == "team") {
				t.Error("wrong gate", gate)
			}
		}
		contains(t, read(t, out+"/NEXT_STEPS.md"), "--mode "+mode, "--profile web-stateless", "--resolve-github")
	}
}

func TestScanAndInitBoundaries(t *testing.T) {
	dir := t.TempDir()
	for _, d := range []string{"migrations", "secrets", ".git", "node_modules", ".venv", "venv", "__pycache__"} {
		if err := os.Mkdir(filepath.Join(dir, d), 0755); err != nil {
			t.Fatal(err)
		}
		if d != "migrations" {
			write(t, filepath.Join(dir, d, "bad.py"), "/readyz", 0600)
		}
	}
	write(t, dir+"/.env.py", "/version", 0600)
	write(t, dir+"/go.mod", "module demo", 0600)
	if err := os.Symlink(dir+"/.env.py", dir+"/link.go"); err != nil {
		t.Fatal(err)
	}
	scan, err := scanAppDir(dir)
	if err != nil || !scan.postgres || scan.stack != "go" || scan.ready["/readyz"] || scan.ready["/version"] {
		t.Fatal(scan, err)
	}
	out := t.TempDir()
	args := []string{"init", "--dir", dir, "--app-repo", "acme/app", "--ops-repo", "acme/ops", "--out", out}
	invoke(t, 1, "", append(args, "--app-repo-id", "invalid")...)
	if _, err = os.Stat(out + "/ops"); !os.IsNotExist(err) {
		t.Fatal("wrote before validation")
	}
	invoke(t, 0, "", args...)
	contains(t, read(t, out+"/ops/policies/host-policy.json"), "postgres-app")
	contains(t, read(t, out+"/app/.github/workflows/image-publish.yaml"), "go vet ./... && go test ./...", "tree.hexdigest()")
}

func TestDeploy(t *testing.T) {
	for _, result := range []string{"success", "blocked", "async"} {
		t.Run(result, func(t *testing.T) {
			polls, posts := 0, 0
			stub(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Host == "runtime.example.test" && r.Header.Get("Authorization") != "Bearer "+mockKey {
					t.Fatal("bad runtime authorization")
				}
				switch r.Method + " " + r.URL.Path {
				case "GET /repos/org/web":
					fmt.Fprint(w, `{"id":12345}`)
				case "GET /repos/org/web/branches/main":
					fmt.Fprintf(w, `{"commit":{"sha":"%s"}}`, sha)
				case "GET /repos/org/web/actions/workflows/ci.yaml":
					fmt.Fprint(w, `{"id":67890}`)
				case "POST /v1/tasks":
					posts++
					want := map[string]any{"repo": "org/web", "repo_full_name": "org/web", "repo_id": float64(12345), "base_sha": sha, "expected_head_sha": sha, "title": "containerize", "ci_workflow_ids": []any{float64(67890)}}
					if result == "blocked" {
						want["build_preset"] = "web-generic"
					}
					var got map[string]any
					if json.NewDecoder(r.Body).Decode(&got) != nil || !reflect.DeepEqual(got, want) {
						t.Fatal("task payload mismatch", got)
					}
					w.WriteHeader(202)
					fmt.Fprint(w, `{"session_id":"s1","status":"accepted"}`)
				case "GET /v1/tasks/s1":
					polls++
					switch {
					case result == "blocked":
						fmt.Fprintf(w, `{"status":"completed","termination":"blocked","escalation_detail":"policy violation","human_todo_md":"review proposal %s"}`, mockKey)
					case polls <= 2:
						fmt.Fprint(w, `{"status":"ci_pending","termination":"ci_pending","proposal":{"pr_number":17},"trace":[{"node":"build","ok":true}]}`)
					default:
						fmt.Fprint(w, `{"status":"completed","termination":"success","proposal":{"pr_number":17},"trace":[{"node":"build","ok":true},{"node":"ci_read","state":"success"}]}`)
					}
				default:
					t.Fatal(r.URL.Path)
				}
			})
			args := []string{"deploy", "--app-repo", "org/web", "--title", "containerize", "--api-base", githubURL, "--runtime-url", runtimeURL, "--poll-interval", "1ms", "--timeout", "2s"}
			code := 0
			if result == "blocked" {
				args = append(args, "--preset", "web-generic")
				code = 1
			}
			if result == "async" {
				args = append(args, "--wait=false")
			}
			out, _ := invoke(t, code, "", args...)
			contains(t, out, "session_id=s1")
			if posts != 1 {
				t.Fatal(posts)
			}
			switch result {
			case "blocked":
				contains(t, out, "termination=blocked", "review proposal", "policy violation")
			case "success":
				contains(t, out, "ci_pending 等待 CI https://github.com/org/web/pull/17", "ci_read state=success", "shipmate release")
				if strings.Count(out, "build ok=true") != 1 || strings.Count(out, "等待 CI") != 1 {
					t.Fatal("duplicate progress")
				}
			case "async":
				if polls != 0 {
					t.Fatal("polled with wait=false")
				}
			}
		})
	}
}

func archive(t *testing.T, data string) []byte {
	t.Helper()
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	f, err := z.Create("candidate.json")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = io.WriteString(f, data); err != nil {
		t.Fatal(err)
	}
	if err = z.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestRelease(t *testing.T) {
	const image = "ghcr.io/org/web@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	candidate := fmt.Sprintf(`{"schema_version":1,"app_id":"web","source_repository_id":"12345","source_sha":"%s","build_run_id":"47","image":"%s","platform":"linux/amd64","migrations_sha256":"e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855","highest_migration_version":0}`, sha, image)
	for _, tc := range []struct {
		name, input  string
		args         []string
		code, writes int
	}{
		{"dry", "", []string{"--dry-run"}, 0, 0},
		{"team", "DEPLOY\n", []string{"--confirm"}, 0, 3},
		{"cancel", "DEPLOY \n", []string{"--mode", "solo"}, 1, 3},
		{"confirmed", "DEPLOY\n", []string{"--mode", "solo"}, 0, 4},
		{"auto", "", []string{"--mode", "solo", "--confirm", "--build-run-id", "47"}, 0, 4},
		{"invalid-request", "", []string{"--migration-mode", "expand"}, 1, 0},
		{"duplicate", "", nil, 1, 0},
		{"oversized", "", nil, 1, 0},
		{"mismatch", "", nil, 1, 0},
		{"conflict", "", nil, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := candidate
			switch tc.name {
			case "duplicate":
				data = `{"app_id":"web",` + data[1:]
			case "oversized":
				data += strings.Repeat(" ", artifactLimit)
			case "mismatch":
				data = strings.Replace(data, `"47"`, `"48"`, 1)
			}
			zipData := archive(t, data)
			writes, downloads := 0, 0
			stub(t, func(w http.ResponseWriter, r *http.Request) {
				var body map[string]string
				if r.Method != "GET" {
					writes++
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Fatal(err)
					}
				}
				switch r.Method + " " + r.URL.Path {
				case "GET /repos/org/web/actions/workflows/image-publish.yaml/runs":
					if tc.name == "auto" || r.URL.Query().Get("branch") != "main" || r.URL.Query().Get("event") != "push" {
						t.Fatal("incorrect run lookup")
					}
					fmt.Fprint(w, `{"workflow_runs":[{"id":48,"event":"push","head_branch":"main","status":"completed","conclusion":"failure"},{"id":47,"event":"push","head_branch":"main","status":"completed","conclusion":"success"}]}`)
				case "GET /repos/org/web/actions/runs/47/artifacts":
					fmt.Fprint(w, `{"artifacts":[{"name":"candidate.json","id":31,"expired":false}]}`)
				case "GET /repos/org/web/actions/artifacts/31/zip":
					// Go normally forwards credentials to subdomains. The CLI must remove them.
					http.Redirect(w, r, "https://blob.api.example.test/file", http.StatusFound)
				case "GET /file":
					if r.URL.Host != "blob.api.example.test" || r.Header.Get("Authorization") != "" {
						t.Fatal("authorization forwarded to artifact host")
					}
					downloads++
					w.Write(zipData)
				case "GET /repos/org/ops/branches/main":
					fmt.Fprintf(w, `{"commit":{"sha":"%s"}}`, sha)
				case "GET /repos/org/ops/contents/requests/prod.json":
					if r.URL.Query().Get("ref") != sha {
						t.Fatal("unbound file read")
					}
					if tc.name == "auto" {
						w.WriteHeader(404)
					} else {
						fmt.Fprint(w, `{"sha":"old","content":"e30="}`)
					}
				case "POST /repos/org/ops/git/refs":
					if body["sha"] != sha || body["ref"] != "refs/heads/release/47" {
						t.Fatal("wrong branch")
					}
					if tc.name == "conflict" {
						w.WriteHeader(422)
					} else {
						w.WriteHeader(201)
					}
				case "PUT /repos/org/ops/contents/requests/prod.json":
					raw, err := base64.StdEncoding.DecodeString(body["content"])
					if err != nil || schema.Validate(schema.NameRequestsProd, raw) != nil || body["branch"] != "release/47" || (body["sha"] == "old") != (tc.name != "auto") {
						t.Fatal("wrong upsert")
					}
					fmt.Fprintf(w, `{"commit":{"sha":"%s"}}`, strings.Repeat("b", 40))
				case "POST /repos/org/ops/pulls":
					if body["base"] != "main" || body["head"] != "release/47" {
						t.Fatal("wrong PR")
					}
					fmt.Fprint(w, `{"number":13,"html_url":"https://github.com/org/ops/pull/13"}`)
				case "PUT /repos/org/ops/pulls/13/merge":
					if tc.writes != 4 || body["sha"] != strings.Repeat("b", 40) {
						t.Fatal("unexpected or unbound merge")
					}
					fmt.Fprint(w, `{"merged":true}`)
				default:
					t.Fatal(r.URL.Path)
				}
			})
			args := []string{"release", "--app-repo", "org/web", "--ops-repo", "org/ops", "--api-base", githubURL}
			out, stderr := invoke(t, tc.code, tc.input, append(args, tc.args...)...)
			if writes != tc.writes || downloads != 1 {
				t.Fatal(writes, downloads)
			}
			switch tc.name {
			case "dry":
				if err := schema.Validate(schema.NameRequestsProd, []byte(out)); err != nil {
					t.Fatal(err)
				}
			case "team":
				contains(t, out, "/pull/13", "独立审查人", "production")
			case "cancel":
				contains(t, out, "[MODE: solo]", image, "DEPLOY")
			case "confirmed", "auto":
				contains(t, out, "[MODE: solo]", "https://github.com/org/ops/actions")
			case "conflict":
				contains(t, stderr, "release/47")
			}
		})
	}
}

func TestStatusAndRollback(t *testing.T) {
	stub(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/tasks" || r.Header.Get("Authorization") != "Bearer "+mockKey {
			t.Fatal("bad task listing request")
		}
		fmt.Fprint(w, `{"tasks":[{"session_id":"s17","repo":"org/web","status":"completed","termination":"success","proposal":{"pr_number":17}}]}`)
	})
	dir := t.TempDir()
	bin := dir + "/fake deployer"
	write(t, bin, `#!/bin/bash
set -euo pipefail
case "$1" in
  status)
    printf '%s\n' "$REPORT"
    exit "$STATUS_CODE"
    ;;
  rollback)
    echo switched
    echo result >&2
    exit "$ROLLBACK_CODE"
    ;;
  *) exit 99 ;;
esac
`, 0755)
	s := statemachine.StatusReport{ApprovalMode: "solo", AppProfile: "web-stateless", Active: statemachine.SlotSummary{Slot: "green", ReleaseID: "prod-2", Generation: 2, SourceSHA: sha}, Previous: statemachine.SlotSummary{Slot: "blue", ReleaseID: "prod-1"}, ExternalInternalBlocked: true}
	setReport := func() {
		raw, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("REPORT", string(raw))
	}
	setReport()
	t.Setenv("STATUS_CODE", "0")
	t.Setenv("ROLLBACK_CODE", "0")
	args := []string{"status", "--deployer-bin", bin, "--runtime-url", runtimeURL}
	out, _ := invoke(t, 0, "", args...)
	contains(t, out, "solo [单人模式]", "web-stateless", "prod-2", "prod-1", "/internal/* 403=true", "s17", "org/web", "success")
	out, _ = invoke(t, 0, "", append(args, "--json")...)
	var combined struct {
		Deployer statemachine.StatusReport
		Tasks    []taskSummary
	}
	if json.Unmarshal([]byte(out), &combined) != nil || combined.Deployer.Active.Generation != 2 || len(combined.Tasks) != 1 || combined.Tasks[0].number() != 17 {
		t.Fatal(out)
	}
	out, stderr := invoke(t, 0, "", "status", "--deployer-bin", dir+"/missing", "--runtime-url", runtimeURL)
	contains(t, out, "s17")
	contains(t, stderr, "部署器")
	invoke(t, 1, "", "status", "--deployer-bin", dir+"/missing")
	rollback := []string{"rollback", "--deployer-bin", bin}
	out, _ = invoke(t, 1, "no\n", rollback...)
	if strings.Contains(out, "switched") {
		t.Fatal("unconfirmed rollback")
	}
	out, stderr = invoke(t, 0, "ROLLBACK\n", rollback...)
	contains(t, out, "prod-2", "prod-1", "switched")
	contains(t, stderr, "result")
	t.Setenv("ROLLBACK_CODE", "7")
	invoke(t, 7, "", append(rollback, "--yes")...)
	s.ManualRequired = true
	s.Previous = statemachine.SlotSummary{}
	setReport()
	t.Setenv("STATUS_CODE", "6")
	out, _ = invoke(t, 0, "", args...)
	contains(t, out, "manual_required")
	out, _ = invoke(t, 1, "", append(rollback, "--yes")...)
	contains(t, out, "无法回滚")
}

func TestCredentialFilePrecedence(t *testing.T) {
	calls := 0
	stub(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"login":"beginner"}`)
		case "/v1/tasks":
			if r.Header.Get("Authorization") != "Bearer "+mockKey {
				t.Fatal("runtime flag did not override environment")
			}
			http.Error(w, mockKey, 503)
		default:
			t.Fatal(r.URL.Path)
		}
	})
	dir := t.TempDir()
	write(t, dir+"/gh", " "+mockToken+"\n", 0600)
	write(t, dir+"/rt", mockKey+"\n", 0600)
	t.Setenv("GITHUB_TOKEN", "other-value")
	t.Setenv("SHIPMATE_RUNTIME_API_KEY_FILE", dir+"/absent")
	t.Setenv("SHIPMATE_RUNTIME_URL", runtimeURL)
	args := []string{"doctor", "--api-base", githubURL, "--token-file", dir + "/gh", "--runtime-key-file", dir + "/rt"}
	out, _ := invoke(t, 1, "", args...)
	contains(t, out, "[OK] login=beginner", "[FAIL]", "503")
	write(t, dir+"/gh", "first\nsecond", 0600)
	invoke(t, 1, "", args...)
	if calls != 3 {
		t.Fatal("invalid file triggered GitHub request")
	}
}

func TestNodeAndDefaultID(t *testing.T) {
	dir := t.TempDir()
	write(t, dir+"/package.json", "{}", 0600)
	out := t.TempDir()
	invoke(t, 0, "", "init", "--dir", dir, "--app-repo", "owner/API_v1", "--ops-repo", "owner/ops", "--out", out)
	contains(t, read(t, out+"/app/.github/workflows/ci.yaml"), "npm test --if-present")
	contains(t, read(t, out+"/ops/policies/host-policy.json"), "api-v1", "team", "web-stateless")
}
