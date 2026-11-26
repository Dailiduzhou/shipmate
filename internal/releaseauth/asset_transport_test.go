package releaseauth

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestPrivateReleaseAssetUsesRESTAndDoesNotForwardToken(t *testing.T) {
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("GitHub authorization reached the redirected download")
		}
		w.Header().Set("ETag", `"manifest"`)
		_, _ = io.WriteString(w, `{"private":true}`)
	}))
	defer cdn.Close()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" || r.Header.Get("Accept") != "application/octet-stream" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Header.Get("If-None-Match") == `"manifest"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		http.Redirect(w, r, cdn.URL, http.StatusFound)
	}))
	defer api.Close()
	g := NewGHClientWithBaseURL("test-token", api.URL)
	ctx := context.Background()
	asset := api.URL + "/repos/example/ops/releases/assets/42"
	body, tag, unchanged, err := g.DownloadReleaseAsset(ctx, asset, "", 512)
	if err != nil || tag != `"manifest"` || unchanged || string(body) != `{"private":true}` {
		t.Fatalf("private download = %q, %q, %v, %v", body, tag, unchanged, err)
	}
	_, _, unchanged, err = g.DownloadReleaseAsset(ctx, asset, tag, 512)
	if err != nil || !unchanged {
		t.Fatalf("conditional asset request = %v, %v", unchanged, err)
	}
	if _, _, _, err := g.DownloadReleaseAsset(ctx, cdn.URL, "", 512); err == nil {
		t.Fatal("the configured GitHub identity must not be used on a different origin")
	}
}
