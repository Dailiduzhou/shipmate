package sandbox

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"testing"
)

// materializeSource 构造宿主侧清洗后目录形态的源树（仅普通文件与目录）。
func materializeSource(t *testing.T, files map[string]string) string {
	t.Helper()
	src := t.TempDir()
	for rel, body := range files {
		full := filepath.Join(src, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return src
}

// materializeReqs 提取假控制面收到的 PUT file 请求（路径 → body）。
func materializeReqs(t *testing.T, f *kciFake) map[string]string {
	t.Helper()
	got := map[string]string{}
	for _, req := range f.requests() {
		if req.method != http.MethodPut {
			continue
		}
		u, err := url.Parse(req.uri)
		if err != nil {
			t.Fatalf("parse uri %q: %v", req.uri, err)
		}
		got[u.Query().Get("path")] = string(req.body)
	}
	return got
}

func TestKCIMaterializeFromUploadsFiles(t *testing.T) {
	f := newKCIFake(t)
	inst := &kciInstance{id: "sbx-1", sessionID: "sess-1", client: kciTestClient(t, f, nil)}
	src := materializeSource(t, map[string]string{
		"a.txt": "alpha", "dir/b.txt": "bravo",
	})
	if err := inst.MaterializeFrom(context.Background(), src, DefaultArchiveLimits()); err != nil {
		t.Fatalf("MaterializeFrom: %v", err)
	}
	got := materializeReqs(t, f)
	if len(got) != 2 || got["a.txt"] != "alpha" || got["dir/b.txt"] != "bravo" {
		t.Fatalf("uploaded files mismatch: %#v", got)
	}
	for _, req := range f.requests() {
		if req.auth != "Bearer "+kciTestToken {
			t.Fatalf("upload without bearer auth: %+v", req)
		}
	}
}

func TestKCIMaterializeFromZeroLimitsUsesDefaults(t *testing.T) {
	f := newKCIFake(t)
	inst := &kciInstance{id: "sbx-1", sessionID: "sess-1", client: kciTestClient(t, f, nil)}
	if err := inst.MaterializeFrom(context.Background(), t.TempDir(), ArchiveLimits{}); err != nil {
		t.Fatalf("empty source: %v", err)
	}
	src := materializeSource(t, map[string]string{"a.txt": "alpha"})
	if err := inst.MaterializeFrom(context.Background(), src, ArchiveLimits{}); err != nil {
		t.Fatalf("default limits: %v", err)
	}
	if len(materializeReqs(t, f)) != 1 {
		t.Fatal("default-limit upload missing")
	}
}

func TestKCIMaterializeFromBudgets(t *testing.T) {
	cases := []struct {
		name  string
		files map[string]string
		limit ArchiveLimits
	}{
		{"single-file", map[string]string{"big.txt": "four"}, ArchiveLimits{MaxFileBytes: 3, MaxTotalBytes: 1 << 20, MaxFileCount: 100}},
		{"total-bytes", map[string]string{"a.txt": "abc", "b.txt": "def"}, ArchiveLimits{MaxFileBytes: 10, MaxTotalBytes: 4, MaxFileCount: 100}},
		{"file-count", map[string]string{"a.txt": "a", "b.txt": "b"}, ArchiveLimits{MaxFileBytes: 10, MaxTotalBytes: 1 << 20, MaxFileCount: 1}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newKCIFake(t)
			inst := &kciInstance{id: "sbx-1", sessionID: "sess-1", client: kciTestClient(t, f, nil)}
			err := inst.MaterializeFrom(context.Background(), materializeSource(t, tc.files), tc.limit)
			if !errors.Is(err, ErrFileTooLarge) {
				t.Fatalf("want ErrFileTooLarge, got %v", err)
			}
		})
	}
}

func TestKCIMaterializeFromRejectsNonRegular(t *testing.T) {
	f := newKCIFake(t)
	inst := &kciInstance{id: "sbx-1", sessionID: "sess-1", client: kciTestClient(t, f, nil)}
	src := materializeSource(t, map[string]string{"a.txt": "alpha"})
	if err := os.Symlink(filepath.Join(src, "a.txt"), filepath.Join(src, "link")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if err := inst.MaterializeFrom(context.Background(), src, DefaultArchiveLimits()); !errors.Is(err, ErrNotRegularFile) {
		t.Fatalf("want ErrNotRegularFile, got %v", err)
	}
}

func TestKCIMaterializeFromUploadFailure(t *testing.T) {
	f := newKCIFake(t)
	f.setHooks(func(h *kciFakeHooks) {
		h.write = func(w http.ResponseWriter, _ []byte) { w.WriteHeader(http.StatusInternalServerError) }
	})
	inst := &kciInstance{id: "sbx-1", sessionID: "sess-1", client: kciTestClient(t, f, nil)}
	src := materializeSource(t, map[string]string{"a.txt": "alpha"})
	if err := inst.MaterializeFrom(context.Background(), src, DefaultArchiveLimits()); !errors.Is(err, ErrIsolationSetup) {
		t.Fatalf("want ErrIsolationSetup, got %v", err)
	}
}
