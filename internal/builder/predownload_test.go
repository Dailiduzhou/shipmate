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
