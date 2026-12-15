package builder

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newPredownloadExecutor(t *testing.T, expectedDigest string, statuses ...int) (*Executor, *fakeRunner, []byte) {
	t.Helper()
	payload := []byte("module-v1\n")
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(statuses) > 0 && statuses[0] != http.StatusOK {
			w.WriteHeader(statuses[0])
			return
		}
		_, _ = w.Write(payload)
	}))
	t.Cleanup(upstream.Close)
	transport := RestrictedTransport()
	transport.DialContext = (&net.Dialer{}).DialContext
	transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	proxy, err := NewEgressProxy(EgressProxyConfig{
		AllowedHosts: []string{"127.0.0.1"}, MaxResponseBytes: 1024,
		Transport: transport,
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig(t.TempDir())
	cfg.Presets = map[string]Preset{"test": testPreset()}
	cfg.Predownloads = []PreloadArtifact{{
		URL: upstream.URL + "/private/fixture-secret?signature=fixture-secret", SHA256: expectedDigest,
	}}
	cfg.EgressProxy = proxy
	cfg.BuildkitReadyTimeout = 3 * time.Second
	cfg.JobDeadline = 30 * time.Second
	cfg.CandidateImage = func(snapshotID, jobID string) string { return "candidate/" + jobID }
	runner := &fakeRunner{}
	cfg.Prober = &fakeProber{runner: runner}
	ex, err := NewExecutor(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ex.runner = runner
	return ex, runner, payload
}

func TestPredownloadPopulatesPrivateContentStore(t *testing.T) {
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte("module-v1\n")))
	ex, runner, payload := newPredownloadExecutor(t, digest)
	snapshot := mintSnapshot(t, ex, "sess-1", map[string]string{"Dockerfile": "FROM scratch\n"})
	var stored []byte
	var mode os.FileMode
	runner.onBuildctl = func() {
		matches, err := filepath.Glob(filepath.Join(ex.cfg.RootDir, "jobs", "*", "content", digest))
		if err != nil || len(matches) != 1 {
			t.Errorf("predownload artifact missing before buildctl: %v %v", matches, err)
			return
		}
		stored, _ = os.ReadFile(matches[0])
		info, err := os.Stat(matches[0])
		if err == nil {
			mode = info.Mode().Perm()
		}
	}
	id, err := ex.Submit(context.Background(), spec(snapshot))
	if err != nil {
		t.Fatal(err)
	}
	if state := waitTerminal(t, ex, id); state.Status != JobSucceeded {
		result, _ := ex.Result(context.Background(), id)
		t.Fatalf("predownload job failed: %+v", result)
	}
	if string(stored) != string(payload) || mode != 0o400 {
		t.Fatalf("content store mismatch: body=%q mode=%#o", stored, mode)
	}
}

func TestPredownloadDigestMismatchStopsBeforeBuildkit(t *testing.T) {
	ex, runner, _ := newPredownloadExecutor(t, strings.Repeat("0", 64))
	snapshot := mintSnapshot(t, ex, "sess-1", map[string]string{"Dockerfile": "FROM scratch\n"})
	id, err := ex.Submit(context.Background(), spec(snapshot))
	if err != nil {
		t.Fatal(err)
	}
	state := waitTerminal(t, ex, id)
	if state.Status != JobFailed {
		t.Fatalf("digest mismatch must fail the job: %+v", state)
	}
	result, _ := ex.Result(context.Background(), id)
	for _, message := range []string{state.Message, result.Message} {
		if strings.Contains(message, "fixture-secret") || !strings.Contains(message, strings.Repeat("0", 64)) {
			t.Fatalf("error message leaked URL or omitted digest: %q", message)
		}
	}
	for _, argv := range runner.argv() {
		if containsRootlesskit(argv) {
			t.Fatalf("buildkitd started despite digest mismatch: %v", argv)
		}
	}
}

func TestPredownloadHTTPErrorDoesNotLeakURLSecrets(t *testing.T) {
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte("module-v1\n")))
	ex, _, _ := newPredownloadExecutor(t, digest, http.StatusForbidden)
	snapshot := mintSnapshot(t, ex, "sess-1", map[string]string{"Dockerfile": "FROM scratch\n"})
	id, err := ex.Submit(context.Background(), spec(snapshot))
	if err != nil {
		t.Fatal(err)
	}
	state := waitTerminal(t, ex, id)
	if state.Status != JobFailed {
		t.Fatalf("HTTP error must fail the job: %+v", state)
	}
	result, _ := ex.Result(context.Background(), id)
	for _, message := range []string{state.Message, result.Message} {
		if strings.Contains(message, "fixture-secret") || !strings.Contains(message, digest) {
			t.Fatalf("HTTP error leaked URL or omitted digest: %q", message)
		}
	}
}

func TestPredownloadWritesOCILayoutBeforeBuild(t *testing.T) {
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte("module-v1\n")))
	ex, runner, _ := newPredownloadExecutor(t, digest)
	ex.cfg.Predownloads = nil
	f := newOCIFixture(t)
	ex.cfg.EgressProxy = f.proxy(t)
	ex.cfg.OCIImages = []OCIImageSpec{{Reference: "golang", Manifest: f.manifest, Config: f.config, Layers: f.layers}}
	snapshot := mintSnapshot(t, ex, "sess-1", map[string]string{"Dockerfile": "FROM scratch\n"})
	var index []byte
	runner.onRootlesskit = func() {
		matches, _ := filepath.Glob(filepath.Join(ex.cfg.RootDir, "jobs", "*", "oci-images", f.manifest.SHA256, "index.json"))
		if len(matches) != 1 {
			t.Errorf("OCI index missing before buildctl: %v", matches)
			return
		}
		index, _ = os.ReadFile(matches[0])
	}
	id, err := ex.Submit(context.Background(), spec(snapshot))
	if err != nil {
		t.Fatal(err)
	}
	if state := waitTerminal(t, ex, id); state.Status != JobSucceeded {
		result, _ := ex.Result(context.Background(), id)
		t.Fatalf("OCI build job failed: %+v", result)
	}
	bound := false
	for _, argv := range runner.argv() {
		if contains(argv, "--oci-layout") && contains(argv, "context:golang=oci-layout:golang@sha256:"+f.manifest.SHA256) && contains(argv, "build-arg:GOLANG_IMAGE=golang") {
			bound = true
		}
	}
	if !bound {
		t.Fatal("verified OCI image must be bound to the offline BuildKit frontend")
	}
	if !strings.Contains(string(index), f.manifest.SHA256) {
		t.Fatalf("OCI index does not reference manifest: %s", index)
	}
}

func TestPredownloadConfigRequiresProxy(t *testing.T) {
	cfg := DefaultConfig(t.TempDir())
	cfg.Presets = map[string]Preset{"test": testPreset()}
	cfg.Prober = &fakeProber{}
	cfg.CandidateImage = func(snapshotID, jobID string) string { return "candidate/" + jobID }
	cfg.Predownloads = []PreloadArtifact{{URL: "https://example.com/mod", SHA256: strings.Repeat("a", 64)}}
	if _, err := NewExecutor(cfg); err == nil {
		t.Fatal("Predownloads without EgressProxy must be rejected")
	}
}

func TestOCIImagesConfigRequiresProxy(t *testing.T) {
	cfg := DefaultConfig(t.TempDir())
	cfg.Presets = map[string]Preset{"test": testPreset()}
	cfg.Prober = &fakeProber{}
	cfg.CandidateImage = func(snapshotID, jobID string) string { return "candidate/" + jobID }
	artifact := PreloadArtifact{URL: "https://example.com/mod", SHA256: strings.Repeat("a", 64)}
	cfg.OCIImages = []OCIImageSpec{{Manifest: artifact, Config: artifact}}
	if _, err := NewExecutor(cfg); err == nil {
		t.Fatal("OCIImages without EgressProxy must be rejected")
	}
}

func TestOfflineModuleFiles(t *testing.T) {
	const name = "github.com/jackc/pgx/v5/@v/v5.13.0.zip"
	const base = "https://proxy.golang.org/"
	for _, raw := range []string{base + "../" + name, base + name + "?signature=private", "https://private.invalid/" + name, base + "other"} {
		if modulePath(PreloadArtifact{URL: raw}) != "" {
			t.Fatalf("unexpected file exposed: %s", raw)
		}
	}
	dir := t.TempDir()
	for _, sub := range []string{"context", "content"} {
		if err := os.Mkdir(filepath.Join(dir, sub), 0700); err != nil {
			t.Fatal(err)
		}
	}
	data := []byte("fixture")
	digest := fmt.Sprintf("%x", sha256.Sum256(data))
	if err := os.WriteFile(filepath.Join(dir, "content", digest), data, 0400); err != nil {
		t.Fatal(err)
	}
	e := &Executor{cfg: Config{Predownloads: []PreloadArtifact{{URL: base + name, SHA256: digest}}}}
	if err := e.predownloadStage(&job{dir: dir}); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(filepath.Join(dir, "context", ".shipmate-goproxy", name))
	if err != nil || string(body) != string(data) {
		t.Fatalf("missing offline module: %v", err)
	}
	if err := e.predownloadStage(&job{dir: dir}); err == nil {
		t.Fatal("existing proxy path must be rejected")
	}
}

func TestPipWheelName(t *testing.T) {
	const base = "https://files.pythonhosted.org/packages/"
	const wheel = "flask-3.1.0-py3-none-any.whl"
	for raw, want := range map[string]string{
		base + "a/b/" + wheel: wheel,
		"https://pypi.tuna.tsinghua.edu.cn/packages/Flask-3.1.tar.gz": "Flask-3.1.tar.gz",
		"https://mirrors.aliyun.com/pypi/a_1.whl":                     "a_1.whl",
		"https://mirrors.cloud.tencent.com/pypi/a.whl":                "a.whl",
		"https://pypi.org/a.tar.gz":                                   "a.tar.gz",
		"https://files.pythonhosted.org.invalid/a.whl":                "",
		"http://pypi.org/a.whl":                                       "",
		base + wheel + "?signature=x":                                 "",
		base + wheel + "#hash":                                        "",
		base + "../" + wheel:                                          "",
		base + "a..b.whl":                                             "",
		base + "a%2Fb.whl":                                            "",
		base + "a%5Cb.whl":                                            "",
		base + "a%20b.whl":                                            "",
		base + ".hidden.whl":                                          "",
		base + "a.zip":                                                "",
		base + "a.py":                                                 "",
	} {
		if got := pipWheelName(PreloadArtifact{URL: raw}); got != want {
			t.Errorf("pipWheelName(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestNpmTarballName(t *testing.T) {
	const base = "https://registry.npmjs.org/"
	const mirror = "https://registry.npmmirror.com/npm/"
	const pkg = "pkg/-/pkg-1.0.0.tgz"
	for raw, want := range map[string]string{
		base + pkg:                 "pkg-1.0.0.tgz",
		base + "@scope/" + pkg:     "scope__pkg-1.0.0.tgz",
		mirror + pkg:               "pkg-1.0.0.tgz",
		mirror + "@a.b_c-1/" + pkg: "a.b_c-1__pkg-1.0.0.tgz",
		"https://mirrors.cloud.tencent.com/npm/" + pkg:    "pkg-1.0.0.tgz",
		"https://mirrors.huaweicloud.com/repo/npm/" + pkg: "pkg-1.0.0.tgz",
		"https://private.invalid/" + pkg:                  "",
		"http://registry.npmjs.org/" + pkg:                "",
		base + pkg + "?signature=x":                       "",
		base + pkg + "#hash":                              "",
		mirror + "../" + pkg:                              "",
		base + "%2e%2e/" + pkg:                            "",
		base + "@bad%20scope/" + pkg:                      "",
		base + "@scope/-/pkg.tgz":                         "",
		base + "pkg/pkg.tgz":                              "",
		base + "pkg/-/pkg.tar.gz":                         "",
		base + "pkg/-/pkg..tgz":                           "",
		base + "pkg/-/.pkg.tgz":                           "",
	} {
		if got := npmTarballName(PreloadArtifact{URL: raw}); got != want {
			t.Errorf("npmTarballName(%q) = %q, want %q", raw, got, want)
		}
	}
}

func checkCachedArtifact(t *testing.T, cachePath, target string, want []byte) {
	t.Helper()
	info, err := os.Lstat(cachePath)
	if err != nil {
		t.Fatal(err)
	}
	jobInfo, err := os.Lstat(target)
	if err != nil {
		t.Fatal(err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o400 || !os.SameFile(info, jobInfo) {
		t.Fatalf("expected read-only cache hard link: %v %v", info, jobInfo)
	}
	if body, err := os.ReadFile(target); err != nil || string(body) != string(want) {
		t.Fatalf("unexpected target %q: %v", body, err)
	}
}

func TestPredownloadVerifiedCache(t *testing.T) {
	const name = "example.org/pkg/@v/v1.0.0.mod"
	body := []byte("module example.org/pkg\n")
	artifact := PreloadArtifact{URL: "https://proxy.golang.org/" + name, SHA256: fmt.Sprintf("%x", sha256.Sum256(body))}
	upstream := &stubRegistryTransport{responses: map[string]stubRegistryResponse{
		"/" + name: {status: http.StatusOK, body: body},
	}}
	cfg := DefaultConfig(t.TempDir())
	if cfg.PreloadCacheDir != filepath.Join(cfg.RootDir, "preload-cache") {
		t.Fatalf("cache dir = %q", cfg.PreloadCacheDir)
	}
	proxy, err := NewEgressProxy(EgressProxyConfig{
		AllowedHosts: []string{"proxy.golang.org"}, MaxResponseBytes: 1024, Transport: upstream,
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg.EgressProxy = proxy
	cfg.Predownloads = []PreloadArtifact{artifact}
	cachePath := filepath.Join(cfg.PreloadCacheDir, artifact.SHA256)
	run := func(wantCalls int32) {
		t.Helper()
		dir := t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, "context"), 0o700); err != nil {
			t.Fatal(err)
		}
		e := &Executor{cfg: cfg}
		if err := e.predownloadStage(&job{dir: dir, ctx: context.Background()}); err != nil {
			t.Fatal(err)
		}
		if got := upstream.calls.Swap(0); got != wantCalls {
			t.Fatalf("upstream calls = %d, want %d", got, wantCalls)
		}
		checkCachedArtifact(t, cachePath, filepath.Join(dir, "content", artifact.SHA256), body)
		checkCachedArtifact(t, cachePath, filepath.Join(dir, "context", ".shipmate-goproxy", name), body)
	}
	run(1)
	run(0)
	if info, err := os.Stat(cfg.PreloadCacheDir); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("cache permissions = %v, %v", info, err)
	}
	if err := writePreloadArtifact(cachePath, []byte(strings.Repeat("x", len(body)))); err != nil {
		t.Fatal(err)
	}
	run(1)
	run(0)
	valid := filepath.Join(t.TempDir(), "valid")
	if err := os.Rename(cachePath, valid); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(valid, cachePath); err != nil {
		t.Fatal(err)
	}
	run(1)
	if err := os.Remove(cachePath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(cachePath, 0o700); err != nil {
		t.Fatal(err)
	}
	run(1)
}

func TestPredownloadIncompleteStreamIsNotCached(t *testing.T) {
	cfg := DefaultConfig(t.TempDir())
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte("abc")))
	cfg.Predownloads = []PreloadArtifact{{URL: "https://mirror.example/pkg", SHA256: digest}}
	proxy, err := NewEgressProxy(EgressProxyConfig{
		AllowedHosts: []string{"mirror.example"}, MaxResponseBytes: 1024,
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			resp := httptest.NewRecorder()
			resp.Header().Set("Content-Length", "6")
			_, _ = resp.WriteString("abc")
			return resp.Result(), nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg.EgressProxy = proxy
	e := &Executor{cfg: cfg}
	dir := t.TempDir()
	if err := e.predownloadStage(&job{dir: dir, ctx: context.Background()}); err == nil || !strings.Contains(err.Error(), "transfer failed") {
		t.Fatalf("short read error = %v", err)
	}
	for _, path := range []string{cfg.PreloadCacheDir, filepath.Join(dir, "content")} {
		if entries, err := os.ReadDir(path); err != nil || len(entries) != 0 {
			t.Fatalf("partial files in %s: %v %v", path, entries, err)
		}
	}
}

func TestPreloadCopyUsesVerifiedFileAfterReplacement(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "entry")
	if err := writePreloadArtifact(path, []byte("original")); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := writePreloadArtifact(path, []byte("replaced")); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "target")
	if err := linkOrCopyPreload(f, target); err != nil {
		t.Fatal(err)
	}
	if body, err := os.ReadFile(target); err != nil || string(body) != "original" {
		t.Fatalf("copied replacement: %q %v", body, err)
	}
	if info, err := os.Stat(target); err != nil || info.Mode().Perm() != 0o400 {
		t.Fatalf("copy mode: %v %v", info, err)
	}
}
