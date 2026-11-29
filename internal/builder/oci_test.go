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
	responses map[string]stubRegistryResponse
}

func (s *stubRegistryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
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
