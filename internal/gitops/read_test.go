package gitops

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Dailiduzhou/shipmate/internal/policy"
)

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestGitHubReader(t *testing.T) {
	const source = "package app\n"
	const token = "f02-synthetic-installation-token"
	const prefix = "/repos/fixture-owner/student-app/git/"
	commit, tree := strings.Repeat("a", 40), strings.Repeat("b", 40)
	blob := policy.BlobSHA([]byte(source))
	for _, tc := range []struct {
		name         string
		mutation     string
		paths        []string
		wantRequests []string
	}{
		{"immutable-commit", "", []string{"app.go", "app.go"}, []string{"commits", "trees", "blobs"}},
		{"missing-file", "", []string{"app.go", "missing.go"}, []string{"commits", "trees"}},
		{"truncated-tree", "truncated", []string{"app.go"}, []string{"commits", "trees"}},
		{"symbolic-link", "symlink", []string{"app.go"}, []string{"commits", "trees"}},
		{"submodule", "submodule", []string{"app.go"}, []string{"commits", "trees"}},
		{"oversized-file", "oversize", []string{"app.go"}, []string{"commits", "trees"}},
		{"blob-sha-mismatch", "blob", []string{"app.go"}, []string{"commits", "trees", "blobs"}},
		{"redirect-not-followed", "redirect", []string{"app.go"}, []string{"commits"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var got []string
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer "+token || r.Method != http.MethodGet {
					t.Error("fixture expected an authenticated read-only request")
					http.Error(w, "unauthorized", http.StatusUnauthorized)
					return
				}
				switch r.URL.Path {
				case prefix + "commits/" + commit:
					mu.Lock()
					got = append(got, "commits")
					mu.Unlock()
					if tc.mutation == "redirect" {
						http.Redirect(w, r, "https://api.github.com"+prefix+"trees/"+tree, http.StatusFound)
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"sha": commit, "tree": map[string]string{"sha": tree}})
				case prefix + "trees/" + tree:
					mu.Lock()
					got = append(got, "trees")
					mu.Unlock()
					if r.URL.Query().Get("recursive") != "1" {
						t.Error("expected recursive immutable tree read")
					}
					entry := map[string]any{"path": "app.go", "mode": "100644", "type": "blob", "size": len(source), "sha": blob}
					switch tc.mutation {
					case "symlink":
						entry["mode"] = "120000"
					case "submodule":
						entry["mode"], entry["type"] = "160000", "commit"
					case "oversize":
						entry["size"] = MaxReadFile + 1
					}
					_ = json.NewEncoder(w).Encode(map[string]any{
						"sha": tree, "truncated": tc.mutation == "truncated", "tree": []any{entry},
					})
				case prefix + "blobs/" + blob:
					mu.Lock()
					got = append(got, "blobs")
					mu.Unlock()
					if tc.mutation == "blob" {
						_, _ = w.Write([]byte(strings.Repeat("x", len(source))))
						return
					}
					_, _ = w.Write([]byte(source))
				default:
					t.Error("unexpected fixture endpoint")
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			origin, err := url.Parse(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			reader, err := newGitHubReader("fixture-owner", token, transportFunc(func(req *http.Request) (*http.Response, error) {
				local := req.Clone(req.Context())
				local.URL.Host, local.Host = origin.Host, origin.Host
				return server.Client().Transport.RoundTrip(local)
			}))
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			data, err := reader.ReadText(ctx, commit, tc.paths)
			if tc.name == "immutable-commit" {
				if err != nil || !reflect.DeepEqual(data, [][]byte{[]byte(source), []byte(source)}) {
					t.Fatalf("immutable read: %q %v", data, err)
				}
			} else if data != nil || err != errRead {
				t.Fatalf("expected fail-closed read, got %q %v", data, err)
			}
			mu.Lock()
			defer mu.Unlock()
			if !reflect.DeepEqual(got, tc.wantRequests) {
				t.Fatalf("API requests %v, want %v", got, tc.wantRequests)
			}
		})
	}
}
