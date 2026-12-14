package builder

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

type ociFixture struct {
	manifest  PreloadArtifact
	config    PreloadArtifact
	layers    []PreloadArtifact
	contents  map[string][]byte
	mediaType string
	baseURL   string
}

// stubRegistryResponse 以固定响应模拟上游 Registry，不监听任何端口。
type stubRegistryResponse struct {
	status int
	body   []byte
}

type stubRegistryTransport struct {
	calls     atomic.Int32
	responses map[string]stubRegistryResponse
}

func (s *stubRegistryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	s.calls.Add(1)
	resp, ok := s.responses[req.URL.Path]
	if !ok {
		return &http.Response{
			StatusCode: http.StatusNotFound,
			Body:       io.NopCloser(bytes.NewReader(nil)),
			Header:     make(http.Header),
			Request:    req,
		}, nil
	}
	return &http.Response{
		StatusCode:    resp.status,
		Body:          io.NopCloser(bytes.NewReader(resp.body)),
		Header:        make(http.Header),
		ContentLength: int64(len(resp.body)),
		Request:       req,
	}, nil
}

func newOCIFixture(t *testing.T) *ociFixture {
	t.Helper()
	contents := map[string][]byte{
		"config": []byte(`{"architecture":"amd64","os":"linux"}`),
		"layer1": []byte("layer-one"),
		"layer2": []byte("layer-two"),
	}
	artifact := func(path string, body []byte) PreloadArtifact {
		return PreloadArtifact{URL: "https://127.0.0.1" + path, SHA256: fmt.Sprintf("%x", sha256.Sum256(body))}
	}
	f := &ociFixture{contents: contents, mediaType: "application/vnd.oci.image.manifest.v1+json"}
	f.config = artifact("/config", contents["config"])
	f.layers = []PreloadArtifact{artifact("/layer1", contents["layer1"]), artifact("/layer2", contents["layer2"])}
	f.renderManifest()
	f.manifest = artifact("/manifest", contents["manifest"])
	return f
}

// renderManifest 依据当前 contents 与 layers 重新生成 manifest 与摘要。
func (f *ociFixture) renderManifest() {
	manifest := fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":"sha256:%s","size":%d},"layers":[{"mediaType":"application/vnd.oci.image.layer.v1.tar","digest":"sha256:%s","size":%d},{"mediaType":"application/vnd.oci.image.layer.v1.tar","digest":"sha256:%s","size":%d}]}`,
		f.mediaType, f.config.SHA256, len(f.contents["config"]), f.layers[0].SHA256, len(f.contents["layer1"]), f.layers[1].SHA256, len(f.contents["layer2"]))
	f.contents["manifest"] = []byte(manifest)
	f.manifest.SHA256 = fmt.Sprintf("%x", sha256.Sum256(f.contents["manifest"]))
}

func (f *ociFixture) proxy(t *testing.T) *EgressProxy {
	return f.proxyWithMax(t, 1<<20)
}

func (f *ociFixture) proxyWithMax(t *testing.T, max int64) *EgressProxy {
	t.Helper()
	transport := &stubRegistryTransport{responses: map[string]stubRegistryResponse{}}
	for name, body := range f.contents {
		transport.responses["/"+name] = stubRegistryResponse{status: http.StatusOK, body: body}
	}
	transport.responses["/private/fixture-secret"] = stubRegistryResponse{status: http.StatusOK, body: f.contents["layer2"]}
	f.baseURL = "https://registry.example.com"
	f.manifest.URL = f.baseURL + "/manifest"
	f.config.URL = f.baseURL + "/config"
	f.layers[0].URL = f.baseURL + "/layer1"
	f.layers[1].URL = f.baseURL + "/layer2"
	p, err := NewEgressProxy(EgressProxyConfig{
		AllowedHosts: []string{"registry.example.com"}, MaxResponseBytes: max, Transport: transport,
	})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestWriteOCIImageLayout(t *testing.T) {
	f := newOCIFixture(t)
	dir := t.TempDir()
	if err := WriteOCIImageLayout(context.Background(), dir, OCIImageSpec{
		Manifest: f.manifest, Config: f.config, Layers: f.layers, Reference: "ghcr.io/acme/app@sha256:" + f.manifest.SHA256,
	}, f.proxy(t)); err != nil {
		t.Fatal(err)
	}
	for _, artifact := range append([]PreloadArtifact{f.manifest, f.config}, f.layers...) {
		path := filepath.Join(dir, "blobs", "sha256", artifact.SHA256)
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if fmt.Sprintf("%x", sha256.Sum256(body)) != artifact.SHA256 {
			t.Fatalf("blob %s has wrong digest", artifact.SHA256)
		}
		info, _ := os.Stat(path)
		if info.Mode().Perm() != 0o400 {
			t.Fatalf("blob %s mode=%#o", artifact.SHA256, info.Mode().Perm())
		}
	}
	var index struct {
		SchemaVersion int `json:"schemaVersion"`
		Manifests     []struct {
			MediaType   string            `json:"mediaType"`
			Digest      string            `json:"digest"`
			Size        int               `json:"size"`
			Annotations map[string]string `json:"annotations"`
		} `json:"manifests"`
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "index.json"))
	if err := json.Unmarshal(raw, &index); err != nil {
		t.Fatal(err)
	}
	if index.SchemaVersion != 2 || len(index.Manifests) != 1 {
		t.Fatalf("invalid OCI index: %s", raw)
	}
	entry := index.Manifests[0]
	if entry.MediaType != f.mediaType || entry.Digest != "sha256:"+f.manifest.SHA256 || entry.Size != len(f.contents["manifest"]) {
		t.Fatalf("manifest descriptor mismatch: %+v", entry)
	}
	if entry.Annotations["org.opencontainers.image.ref.name"] == "" {
		t.Fatal("image reference annotation missing")
	}
}

func TestWriteOCIImageLayoutRejectsBadDigestWithoutLeakOrFiles(t *testing.T) {
	f := newOCIFixture(t)
	proxy := f.proxy(t)
	f.layers[1].SHA256 = strings.Repeat("0", 64)
	f.layers[1].URL = f.baseURL + "/private/fixture-secret?signature=fixture-secret"
	dir := t.TempDir()
	err := WriteOCIImageLayout(context.Background(), dir, OCIImageSpec{Manifest: f.manifest, Config: f.config, Layers: f.layers}, proxy)
	if err == nil || !strings.Contains(err.Error(), "digest mismatch") || strings.Contains(err.Error(), "fixture-secret") || !strings.Contains(err.Error(), strings.Repeat("0", 64)) {
		t.Fatalf("bad digest error is unsafe: %v", err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Fatalf("bad digest produced layout files: %v", entries)
	}
}

func TestWriteOCIImageLayoutRejectsMalformedDescriptor(t *testing.T) {
	f := newOCIFixture(t)
	f.contents["manifest"] = []byte(strings.Replace(string(f.contents["manifest"]),
		"application/vnd.oci.image.layer.v1.tar", "application/x-invalid", 1))
	f.manifest.SHA256 = fmt.Sprintf("%x", sha256.Sum256(f.contents["manifest"]))
	dir := t.TempDir()
	err := WriteOCIImageLayout(context.Background(), dir, OCIImageSpec{Manifest: f.manifest, Config: f.config, Layers: f.layers}, f.proxy(t))
	if err == nil || !strings.Contains(err.Error(), "mediaType") {
		t.Fatalf("malformed layer mediaType accepted: %v", err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Fatalf("invalid descriptor produced layout files: %v", entries)
	}
}

func TestWriteOCIImageLayoutRejectsMissingAndNullFields(t *testing.T) {
	for name, mutate := range map[string]func(*ociFixture){
		"null layers": func(f *ociFixture) {
			raw := string(f.contents["manifest"])
			idx := strings.Index(raw, `"layers":`)
			f.contents["manifest"] = []byte(raw[:idx] + `"layers":null}`)
		},
		"case folded layers": func(f *ociFixture) {
			f.contents["manifest"] = []byte(strings.Replace(string(f.contents["manifest"]), `"layers":`, `"Layers":`, 1))
		},
		"missing config size": func(f *ociFixture) {
			marker := fmt.Sprintf(`,"size":%d`, len(f.contents["config"]))
			f.contents["manifest"] = []byte(strings.Replace(string(f.contents["manifest"]), marker, "", 1))
		},
		"negative config size": func(f *ociFixture) {
			marker := fmt.Sprintf(`"size":%d`, len(f.contents["config"]))
			f.contents["manifest"] = []byte(strings.Replace(string(f.contents["manifest"]), marker, `"size":-1`, 1))
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newOCIFixture(t)
			mutate(f)
			f.manifest.SHA256 = fmt.Sprintf("%x", sha256.Sum256(f.contents["manifest"]))
			dir := t.TempDir()
			err := WriteOCIImageLayout(context.Background(), dir, OCIImageSpec{Manifest: f.manifest, Config: f.config, Layers: f.layers}, f.proxy(t))
			if err == nil {
				t.Fatal("malformed manifest was accepted")
			}
			entries, _ := os.ReadDir(dir)
			if len(entries) != 0 {
				t.Fatalf("malformed manifest produced layout files: %v", entries)
			}
		})
	}
}

func TestWriteOCIImageLayoutRejectsExtraLayerWithoutPanic(t *testing.T) {
	f := newOCIFixture(t)
	raw := strings.TrimSuffix(string(f.contents["manifest"]), "]}")
	raw += `,{"mediaType":"application/x-invalid","digest":"sha256:` + strings.Repeat("0", 64) + `","size":1}]}`
	f.contents["manifest"] = []byte(raw)
	f.manifest.SHA256 = fmt.Sprintf("%x", sha256.Sum256(f.contents["manifest"]))
	dir := t.TempDir()
	err := WriteOCIImageLayout(context.Background(), dir, OCIImageSpec{Manifest: f.manifest, Config: f.config, Layers: f.layers}, f.proxy(t))
	if err == nil || !strings.Contains(err.Error(), "layer count mismatch") {
		t.Fatalf("extra layer did not return count mismatch: %v", err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Fatalf("extra layer produced layout files: %v", entries)
	}
}

func TestWriteOCIImageLayoutRejectsManifestBinding(t *testing.T) {
	f := newOCIFixture(t)
	f.contents["manifest"] = []byte(strings.Replace(string(f.contents["manifest"]), f.config.SHA256, strings.Repeat("1", 64), 1))
	f.manifest.SHA256 = fmt.Sprintf("%x", sha256.Sum256(f.contents["manifest"]))
	dir := t.TempDir()
	err := WriteOCIImageLayout(context.Background(), dir, OCIImageSpec{Manifest: f.manifest, Config: f.config, Layers: f.layers}, f.proxy(t))
	if err == nil || !strings.Contains(err.Error(), "binding mismatch") {
		t.Fatalf("manifest binding mismatch accepted: %v", err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Fatalf("invalid manifest produced layout files: %v", entries)
	}
}

func TestWriteOCIImageLayoutStreamsLargeBlob(t *testing.T) {
	f := newOCIFixture(t)
	// 单层超过默认单响应上限 32MiB：流式落盘不应受全量内存缓存限制。
	big := bytes.Repeat([]byte("a"), (33<<20)+1)
	f.contents["layer1"] = big
	f.layers[0].SHA256 = fmt.Sprintf("%x", sha256.Sum256(big))
	f.renderManifest()
	dir := t.TempDir()
	if err := WriteOCIImageLayout(context.Background(), dir, OCIImageSpec{
		Manifest: f.manifest, Config: f.config, Layers: f.layers, Reference: "example",
	}, f.proxyWithMax(t, 64<<20)); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "blobs", "sha256", f.layers[0].SHA256)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != int64(len(big)) {
		t.Fatalf("large blob size=%d want %d", info.Size(), len(big))
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprintf("%x", sha256.Sum256(body)) != f.layers[0].SHA256 {
		t.Fatal("large blob has wrong digest")
	}
}

func TestWriteOCIImageLayoutRejectsSizeMismatch(t *testing.T) {
	f := newOCIFixture(t)
	// manifest 声明的 layer1 size 大于实际内容：流式落盘必须拒绝并零残留。
	marker := fmt.Sprintf(`"size":%d`, len(f.contents["layer1"]))
	f.contents["manifest"] = []byte(strings.Replace(string(f.contents["manifest"]), marker, `"size":999999`, 1))
	f.manifest.SHA256 = fmt.Sprintf("%x", sha256.Sum256(f.contents["manifest"]))
	dir := t.TempDir()
	err := WriteOCIImageLayout(context.Background(), dir, OCIImageSpec{Manifest: f.manifest, Config: f.config, Layers: f.layers}, f.proxy(t))
	if err == nil || !strings.Contains(err.Error(), "size mismatch") {
		t.Fatalf("size mismatch accepted: %v", err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Fatalf("size mismatch produced layout files: %v", entries)
	}
}

func TestWriteOCIImageLayoutVerifiedCache(t *testing.T) {
	f := newOCIFixture(t)
	proxy := f.proxy(t)
	upstream := proxy.client.Transport.(*stubRegistryTransport)
	cache := filepath.Join(t.TempDir(), "cache")
	spec := OCIImageSpec{Manifest: f.manifest, Config: f.config, Layers: f.layers}
	objects := map[string]PreloadArtifact{"manifest": f.manifest, "config": f.config, "layer1": f.layers[0], "layer2": f.layers[1]}
	run := func(wantCalls int32) {
		t.Helper()
		dir := t.TempDir()
		if err := WriteOCIImageLayoutWithCache(context.Background(), dir, spec, proxy, cache); err != nil {
			t.Fatal(err)
		}
		if got := upstream.calls.Swap(0); got != wantCalls {
			t.Fatalf("upstream calls = %d, want %d", got, wantCalls)
		}
		for name, artifact := range objects {
			target := filepath.Join(dir, "blobs", "sha256", artifact.SHA256)
			checkCachedArtifact(t, filepath.Join(cache, artifact.SHA256), target, f.contents[name])
		}
	}
	run(4)
	run(0)
	for name, artifact := range objects {
		bad := bytes.Repeat([]byte("x"), len(f.contents[name]))
		if err := writePreloadArtifact(filepath.Join(cache, artifact.SHA256), bad); err != nil {
			t.Fatal(err)
		}
		run(1)
	}
	run(0)

	// 两层长度相同且均已缓存，交换顺序仍须拒绝。
	spec.Layers = []PreloadArtifact{f.layers[1], f.layers[0]}
	dir := t.TempDir()
	err := WriteOCIImageLayoutWithCache(context.Background(), dir, spec, proxy, cache)
	if err == nil || !strings.Contains(err.Error(), "binding mismatch") || upstream.calls.Load() != 0 {
		t.Fatalf("cached layer binding: err=%v requests=%d", err, upstream.calls.Load())
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("invalid layout left files: %v %v", entries, err)
	}
}

func TestWriteOCIImageLayoutCachedSizeMismatch(t *testing.T) {
	f := newOCIFixture(t)
	marker := fmt.Sprintf(`"size":%d`, len(f.contents["layer1"]))
	f.contents["manifest"] = bytes.Replace(f.contents["manifest"], []byte(marker), []byte(`"size":99`), 1)
	f.manifest.SHA256 = fmt.Sprintf("%x", sha256.Sum256(f.contents["manifest"]))
	proxy := f.proxy(t)
	cache := t.TempDir()
	for name, artifact := range map[string]PreloadArtifact{"manifest": f.manifest, "config": f.config, "layer1": f.layers[0]} {
		if err := writePreloadArtifact(filepath.Join(cache, artifact.SHA256), f.contents[name]); err != nil {
			t.Fatal(err)
		}
	}
	spec := OCIImageSpec{Manifest: f.manifest, Config: f.config, Layers: f.layers}
	err := WriteOCIImageLayoutWithCache(context.Background(), t.TempDir(), spec, proxy, cache)
	if err == nil || !strings.Contains(err.Error(), "size mismatch") {
		t.Fatalf("cached size mismatch accepted: %v", err)
	}
	if calls := proxy.client.Transport.(*stubRegistryTransport).calls.Load(); calls != 1 {
		t.Fatalf("expected one refetch, got %d", calls)
	}
	if _, err := os.Lstat(filepath.Join(cache, f.layers[0].SHA256)); !os.IsNotExist(err) {
		t.Fatalf("wrong-sized layer remained cached: %v", err)
	}
}

func TestConcurrentOCIPreloadCache(t *testing.T) {
	f := newOCIFixture(t)
	proxy := f.proxy(t)
	cache := filepath.Join(t.TempDir(), "cache")
	image := OCIImageSpec{Manifest: f.manifest, Config: f.config, Layers: f.layers}
	e := &Executor{cfg: Config{PreloadCacheDir: cache, OCIImages: []OCIImageSpec{image}, EgressProxy: proxy}}
	run := func(t *testing.T) {
		t.Helper()
		dir := t.TempDir()
		if err := e.predownloadStage(&job{ctx: context.Background(), dir: dir}); err != nil {
			t.Fatal(err)
		}
		for _, artifact := range append([]PreloadArtifact{f.manifest, f.config}, f.layers...) {
			path := filepath.Join(dir, "oci-images", f.manifest.SHA256, "blobs", "sha256", artifact.SHA256)
			data, err := os.ReadFile(path)
			if err != nil || fmt.Sprintf("%x", sha256.Sum256(data)) != artifact.SHA256 {
				t.Fatalf("invalid job blob %s: %v", artifact.SHA256, err)
			}
		}
	}
	t.Run("publish", func(t *testing.T) {
		for i := 0; i < 4; i++ {
			t.Run("job", func(t *testing.T) {
				t.Parallel()
				run(t)
			})
		}
	})
	if entries, err := os.ReadDir(cache); err != nil || len(entries) != 4 {
		t.Fatalf("published entries: %v %v", entries, err)
	}
	upstream := proxy.client.Transport.(*stubRegistryTransport)
	upstream.calls.Store(0)
	run(t)
	if got := upstream.calls.Load(); got != 0 {
		t.Fatalf("warm job made %d requests", got)
	}
}

func TestOCIPreloadCacheCrossDevice(t *testing.T) {
	cache, err := os.MkdirTemp(alternateDeviceDir(t), "shipmate-cache-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(cache)
	f := newOCIFixture(t)
	proxy := f.proxy(t)
	spec := OCIImageSpec{Manifest: f.manifest, Config: f.config, Layers: f.layers}
	for i := 0; i < 2; i++ {
		dir := t.TempDir()
		if err := WriteOCIImageLayoutWithCache(context.Background(), dir, spec, proxy, cache); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "blobs", "sha256", f.layers[0].SHA256)
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o400 {
			t.Fatalf("copied layer mode: %v %v", info, err)
		}
		if data, err := os.ReadFile(path); err != nil || !bytes.Equal(data, f.contents["layer1"]) {
			t.Fatalf("copied layer: %q %v", data, err)
		}
	}
	if got := proxy.client.Transport.(*stubRegistryTransport).calls.Load(); got != 4 {
		t.Fatalf("two jobs made %d requests, want 4", got)
	}
}

func TestParseOCIManifestAnnotations(t *testing.T) {
	valid := []byte(`{
		"schemaVersion": 2,
		"mediaType": "application/vnd.oci.image.manifest.v1+json",
		"config": {"mediaType": "application/vnd.oci.image.config.v1+json", "digest": "sha256:aaa", "size": 10},
		"layers": [{"mediaType": "application/vnd.oci.image.layer.v1.tar+gzip", "digest": "sha256:bbb", "size": 20, "annotations": {"k": "v"}}],
		"annotations": {"org.opencontainers.image.version": "1.27.4-alpine"}
	}`)
	if _, err := parseOCIManifest(valid); err != nil {
		t.Fatalf("standard OCI annotations must be accepted: %v", err)
	}
	invalid := []byte(`{
		"schemaVersion": 2,
		"mediaType": "application/vnd.oci.image.manifest.v1+json",
		"config": {"mediaType": "application/vnd.oci.image.config.v1+json", "digest": "sha256:aaa", "size": 10},
		"layers": [],
		"annotations": {"bad": 123}
	}`)
	if _, err := parseOCIManifest(invalid); err == nil {
		t.Fatalf("non-string annotations must be rejected")
	}
}
