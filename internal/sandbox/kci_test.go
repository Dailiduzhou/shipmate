package sandbox

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// kciTestToken 是假控制面认得的唯一凭据值；所有断言按它的子串出现与否判定泄露。
const kciTestToken = "kci-canary-7f3d9a1c-4b2e"

// kciDefaultExecJSON 是假控制面的默认 exec 响应（stdout "hi"，两条正常观测）。
const kciDefaultExecJSON = `{"exit_code":0,"stdout_b64":"aGk=","stderr_b64":"","truncated":false,"timed_out":false,"duration_ms":5,"violations":["net=denied","uid=10001"]}`

// ---- 假 KCI 控制面（17 条判据共用；hook 与请求记录同锁，-race 无竞态） ----

type kciFakeReq struct {
	method string
	path   string
	uri    string
	auth   string
	body   []byte
}

type kciFakeHooks struct {
	create func(w http.ResponseWriter, body []byte)
	exec   func(w http.ResponseWriter, body []byte)
	read   func(w http.ResponseWriter)
	write  func(w http.ResponseWriter, body []byte)
	export func(w http.ResponseWriter)
	delete func(w http.ResponseWriter, id string)
}

type kciFake struct {
	t          *testing.T
	srv        *httptest.Server
	defaultTar []byte

	mu     sync.Mutex
	reqs   []kciFakeReq
	nextID int
	hooks  kciFakeHooks
}

func newKCIFake(t *testing.T) *kciFake {
	t.Helper()
	f := &kciFake{t: t, defaultTar: kciTarBytes(t, []kciTarEntry{{name: "hello.txt", body: []byte("hello")}})}
	f.srv = httptest.NewServer(f)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *kciFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.reqs = append(f.reqs, kciFakeReq{
		method: r.Method,
		path:   r.URL.Path,
		uri:    r.URL.RequestURI(),
		auth:   r.Header.Get("Authorization"),
		body:   body,
	})
	hooks := f.hooks
	tarBytes := f.defaultTar
	f.mu.Unlock()

	rest, under := strings.CutPrefix(r.URL.Path, "/v1/sandboxes")
	if !under {
		http.NotFound(w, r)
		return
	}
	if rest == "" && r.Method == http.MethodPost {
		if hooks.create != nil {
			hooks.create(w, body)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":%q}`, f.newID())
		return
	}
	parts := strings.Split(strings.TrimPrefix(rest, "/"), "/")
	switch {
	case len(parts) == 1 && r.Method == http.MethodDelete:
		if hooks.delete != nil {
			hooks.delete(w, parts[0])
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case len(parts) == 2 && r.Method == http.MethodPost && parts[1] == "exec":
		if hooks.exec != nil {
			hooks.exec(w, body)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, kciDefaultExecJSON)
	case len(parts) == 2 && r.Method == http.MethodGet && parts[1] == "file":
		if hooks.read != nil {
			hooks.read(w)
			return
		}
		_, _ = io.WriteString(w, "file-body")
	case len(parts) == 2 && r.Method == http.MethodPut && parts[1] == "file":
		if hooks.write != nil {
			hooks.write(w, body)
			return
		}
		w.WriteHeader(http.StatusOK)
	case len(parts) == 2 && r.Method == http.MethodPost && parts[1] == "export":
		if hooks.export != nil {
			hooks.export(w)
			return
		}
		_, _ = w.Write(tarBytes)
	default:
		http.NotFound(w, r)
	}
}

func (f *kciFake) newID() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	return fmt.Sprintf("sbx-%d", f.nextID)
}

func (f *kciFake) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.reqs)
}

func (f *kciFake) requests() []kciFakeReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]kciFakeReq(nil), f.reqs...)
}

func (f *kciFake) setHooks(mut func(*kciFakeHooks)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	mut(&f.hooks)
}

// ---- tar 构造辅助（超限条目以零字节流式灌入，避免大块内存驻留） ----

type kciTarEntry struct {
	name     string
	typeflag byte
	link     string
	body     []byte
	size     int64 // 仅 TypeReg 且 body==nil 时生效：以零字节流填充
}

func writeKCITar(w io.Writer, entries []kciTarEntry) error {
	tw := tar.NewWriter(w)
	for _, e := range entries {
		tf := e.typeflag
		if tf == 0 {
			tf = tar.TypeReg
		}
		hdr := &tar.Header{Name: e.name, Typeflag: tf, Mode: 0o644}
		if tf == tar.TypeReg {
			hdr.Size = e.size
			if e.body != nil {
				hdr.Size = int64(len(e.body))
			}
		}
		if e.link != "" {
			hdr.Linkname = e.link
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if tf != tar.TypeReg {
			continue
		}
		if e.body != nil {
			if _, err := tw.Write(e.body); err != nil {
				return err
			}
			continue
		}
		if _, err := io.CopyN(tw, kciZeroReader{}, hdr.Size); err != nil {
			return err
		}
	}
	return tw.Close()
}

type kciZeroReader struct{}

func (kciZeroReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 0
	}
	return len(p), nil
}

func kciTarBytes(t *testing.T, entries []kciTarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := writeKCITar(&buf, entries); err != nil {
		t.Fatalf("build tar: %v", err)
	}
	return buf.Bytes()
}

// ---- 配置/客户端/Provider 构造辅助 ----

func kciTestConfig(f *kciFake) KCIConfig {
	return KCIConfig{
		BaseURL:           f.srv.URL,
		APIToken:          kciTestToken,
		TemplateAllowlist: []string{"tpl-a"},
	}
}

func kciTestClient(t *testing.T, f *kciFake, mutate func(*KCIConfig)) *KCIClient {
	t.Helper()
	cfg := kciTestConfig(f)
	if mutate != nil {
		mutate(&cfg)
	}
	c, err := NewKCIClient(cfg)
	if err != nil {
		t.Fatalf("NewKCIClient: %v", err)
	}
	return c
}

func kciTestProvider(t *testing.T, f *kciFake, mutate func(*KCIConfig)) (*KCIProvider, *SnapshotStore) {
	t.Helper()
	cfg := kciTestConfig(f)
	if mutate != nil {
		mutate(&cfg)
	}
	store, err := NewSnapshotStore(t.TempDir(), DefaultArchiveLimits())
	if err != nil {
		t.Fatalf("NewSnapshotStore: %v", err)
	}
	p, err := NewKCIProvider(cfg, store)
	if err != nil {
		t.Fatalf("NewKCIProvider: %v", err)
	}
	return p, store
}

func kciDecodeBody(t *testing.T, req kciFakeReq) map[string]any {
	t.Helper()
	var payload map[string]any
	if err := json.Unmarshal(req.body, &payload); err != nil {
		t.Fatalf("decode %s %s body: %v", req.method, req.path, err)
	}
	return payload
}

func kciLastExecReq(t *testing.T, reqs []kciFakeReq) kciFakeReq {
	t.Helper()
	var out kciFakeReq
	found := false
	for _, req := range reqs {
		if req.method == http.MethodPost && strings.HasSuffix(req.path, "/exec") {
			out, found = req, true
		}
	}
	if !found {
		t.Fatal("no exec request recorded")
	}
	return out
}

func kciPoolIDs(p *KCIProvider) []string {
	p.prewarmMu.Lock()
	defer p.prewarmMu.Unlock()
	return append([]string(nil), p.prewarm...)
}

// kciArchiveContent 读取落库归档的全部条目（目录条目内容为空串）。
func kciArchiveContent(t *testing.T, path string) map[string]string {
	t.Helper()
	fh, err := os.Open(path)
	if err != nil {
		t.Fatalf("open archive %s: %v", path, err)
	}
	defer fh.Close()
	tr := tar.NewReader(fh)
	out := map[string]string{}
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("read archive %s: %v", path, err)
		}
		if hdr.Typeflag == tar.TypeReg {
			data, err := io.ReadAll(tr)
			if err != nil {
				t.Fatalf("read archive entry %s: %v", hdr.Name, err)
			}
			out[hdr.Name] = string(data)
			continue
		}
		out[hdr.Name] = ""
	}
	return out
}

// 判据 1：模板不在白名单 → ErrInvalidSpec 且控制面零请求。
func TestKCICreateRejectsUnallowlistedTemplate(t *testing.T) {
	f := newKCIFake(t)
	c := kciTestClient(t, f, nil)
	if _, err := c.Create(context.Background(), "tpl-b", "sess-x", time.Minute); !errors.Is(err, ErrInvalidSpec) {
		t.Fatalf("Create(tpl-b) err = %v, want ErrInvalidSpec", err)
	}
	if got := f.count(); got != 0 {
		t.Fatalf("control plane saw %d requests, want 0", got)
	}
}

// 判据 2：BaseURL 空/非法、APIToken 空、allowlist 空 → NewKCIClient 返回 ErrInvalidSpec。
func TestKCIConfigValidation(t *testing.T) {
	base := func() KCIConfig {
		return KCIConfig{BaseURL: "http://127.0.0.1:1", APIToken: "t0ken", TemplateAllowlist: []string{"tpl-a"}}
	}
	bad := []struct {
		name   string
		mutate func(*KCIConfig)
	}{
		{"empty base url", func(c *KCIConfig) { c.BaseURL = "" }},
		{"invalid base url", func(c *KCIConfig) { c.BaseURL = "://not-a-uri" }},
		{"empty api token", func(c *KCIConfig) { c.APIToken = "" }},
		{"empty template allowlist", func(c *KCIConfig) { c.TemplateAllowlist = nil }},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base()
			tc.mutate(&cfg)
			if _, err := NewKCIClient(cfg); !errors.Is(err, ErrInvalidSpec) {
				t.Fatalf("NewKCIClient err = %v, want ErrInvalidSpec", err)
			}
		})
	}

	t.Run("trailing slash trimmed", func(t *testing.T) {
		cfg := base()
		cfg.BaseURL = "http://127.0.0.1:1/"
		c, err := NewKCIClient(cfg)
		if err != nil {
			t.Fatalf("NewKCIClient: %v", err)
		}
		if c.cfg.BaseURL != "http://127.0.0.1:1" {
			t.Fatalf("BaseURL = %q, want trimmed", c.cfg.BaseURL)
		}
	})

	t.Run("provider requires store", func(t *testing.T) {
		if _, err := NewKCIProvider(base(), nil); !errors.Is(err, ErrInvalidSpec) {
			t.Fatalf("NewKCIProvider(nil store) err = %v, want ErrInvalidSpec", err)
		}
	})

	t.Run("provider rejects invalid config", func(t *testing.T) {
		cfg := base()
		cfg.APIToken = ""
		store, err := NewSnapshotStore(t.TempDir(), DefaultArchiveLimits())
		if err != nil {
			t.Fatalf("NewSnapshotStore: %v", err)
		}
		if _, err := NewKCIProvider(cfg, store); !errors.Is(err, ErrInvalidSpec) {
			t.Fatalf("NewKCIProvider err = %v, want ErrInvalidSpec", err)
		}
	})
}

// 判据 3：200 但 id 为空 → ErrInvalidSpec。
func TestKCICreateRejectsEmptyID(t *testing.T) {
	f := newKCIFake(t)
	f.setHooks(func(h *kciFakeHooks) {
		h.create = func(w http.ResponseWriter, body []byte) {
			_, _ = io.WriteString(w, `{"id":""}`)
		}
	})
	c := kciTestClient(t, f, nil)
	if _, err := c.Create(context.Background(), "tpl-a", "sess-x", time.Minute); !errors.Is(err, ErrInvalidSpec) {
		t.Fatalf("Create err = %v, want ErrInvalidSpec", err)
	}
}

// Create 收到 3xx 不跟随重定向（CheckRedirect 恒返回 ErrUseLastResponse）。
func TestKCICreateRejectsRedirect(t *testing.T) {
	f := newKCIFake(t)
	f.setHooks(func(h *kciFakeHooks) {
		h.create = func(w http.ResponseWriter, body []byte) {
			w.Header().Set("Location", "/v1/sandboxes/elsewhere")
			w.WriteHeader(http.StatusFound)
		}
	})
	c := kciTestClient(t, f, nil)
	_, err := c.Create(context.Background(), "tpl-a", "sess-x", time.Minute)
	if err == nil || !strings.Contains(err.Error(), "http 302") {
		t.Fatalf("Create err = %v, want http 302", err)
	}
	if got := f.count(); got != 1 {
		t.Fatalf("control plane saw %d requests, want 1 (redirect must not be followed)", got)
	}
}

// Create 收到 200 但 JSON 畸形 → ErrSchemaStrict。
func TestKCICreateRejectsMalformedBody(t *testing.T) {
	f := newKCIFake(t)
	f.setHooks(func(h *kciFakeHooks) {
		h.create = func(w http.ResponseWriter, body []byte) {
			_, _ = io.WriteString(w, `{"id":"sbx-x"`)
		}
	})
	c := kciTestClient(t, f, nil)
	if _, err := c.Create(context.Background(), "tpl-a", "sess-x", time.Minute); !errors.Is(err, ErrSchemaStrict) {
		t.Fatalf("Create err = %v, want ErrSchemaStrict", err)
	}
}

// 判据 4：500 响应体回显 Bearer token → 错误文本不含 token。
func TestKCIErrorTextRedactsToken(t *testing.T) {
	f := newKCIFake(t)
	f.setHooks(func(h *kciFakeHooks) {
		h.create = func(w http.ResponseWriter, body []byte) {
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprintf(w, "rejected header Authorization: Bearer %s", kciTestToken)
		}
	})
	c := kciTestClient(t, f, nil)
	_, err := c.Create(context.Background(), "tpl-a", "sess-x", time.Minute)
	if err == nil {
		t.Fatal("Create err = nil, want upstream 500 error")
	}
	if strings.Contains(err.Error(), kciTestToken) {
		t.Fatalf("error text leaks token: %q", err.Error())
	}
	if !strings.Contains(err.Error(), "[REDACTED]") {
		t.Fatalf("error text missing redaction marker: %q", err.Error())
	}
}

// 判据 5：exec 响应体 > 8 MiB → DecodeStrict 拒绝且 ErrSnapshotCorrupt 可匹配。
func TestKCIExecOversizeBodyRejected(t *testing.T) {
	f := newKCIFake(t)
	f.setHooks(func(h *kciFakeHooks) {
		h.exec = func(w http.ResponseWriter, body []byte) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.CopyN(w, kciZeroReader{}, (8<<20)+1)
		}
	})
	c := kciTestClient(t, f, nil)
	_, err := c.Exec(context.Background(), "sbx-1", []string{"true"}, ExecBudget{WallClock: time.Second, OutputCapBytes: 16}, nil)
	if !errors.Is(err, ErrSnapshotCorrupt) {
		t.Fatalf("Exec err = %v, want ErrSnapshotCorrupt", err)
	}
	if !errors.Is(err, ErrSchemaStrict) {
		t.Fatalf("Exec err = %v, want ErrSchemaStrict chain kept", err)
	}
}

// 判据 6：stdout_b64 / stderr_b64 非法 base64 → ErrSnapshotCorrupt。
func TestKCIExecMalformedBase64Rejected(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"stdout", `{"stdout_b64":"%%%bad-stdout%%%","stderr_b64":""}`},
		{"stderr", `{"stdout_b64":"aGk=","stderr_b64":"%%%bad-stderr"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newKCIFake(t)
			payload := tc.body
			f.setHooks(func(h *kciFakeHooks) {
				h.exec = func(w http.ResponseWriter, body []byte) {
					_, _ = io.WriteString(w, payload)
				}
			})
			c := kciTestClient(t, f, nil)
			_, err := c.Exec(context.Background(), "sbx-1", []string{"true"}, ExecBudget{WallClock: time.Second, OutputCapBytes: 16}, nil)
			if !errors.Is(err, ErrSnapshotCorrupt) {
				t.Fatalf("Exec err = %v, want ErrSnapshotCorrupt", err)
			}
		})
	}
}

// 判据 7：创建请求体键集恰为 {template,session_id,ttl_seconds,network_mode} 且 network_mode=denied。
func TestKCICreateRequestShape(t *testing.T) {
	f := newKCIFake(t)
	c := kciTestClient(t, f, nil)
	if _, err := c.Create(context.Background(), "tpl-a", "sess-x", 90*time.Second); err != nil {
		t.Fatalf("Create: %v", err)
	}
	var create kciFakeReq
	found := 0
	for _, req := range f.requests() {
		if req.method == http.MethodPost && req.path == "/v1/sandboxes" {
			create, found = req, found+1
		}
	}
	if found != 1 {
		t.Fatalf("create requests = %d, want 1", found)
	}
	payload := kciDecodeBody(t, create)
	want := map[string]any{
		"template":     "tpl-a",
		"session_id":   "sess-x",
		"ttl_seconds":  float64(90),
		"network_mode": "denied",
	}
	if len(payload) != len(want) {
		t.Fatalf("create body keys = %v, want exactly %v", payload, want)
	}
	for k, v := range want {
		got, ok := payload[k]
		if !ok || got != v {
			t.Fatalf("create body[%q] = %v (present=%v), want %v", k, got, ok, v)
		}
	}
}

// 判据 8：相对/绝对逃逸路径 → ErrRelPathEscape 且控制面零请求。
func TestKCIReadFileRelPathEscapeRejected(t *testing.T) {
	f := newKCIFake(t)
	c := kciTestClient(t, f, nil)
	for _, p := range []string{"../etc/passwd", "/etc/passwd"} {
		if _, err := c.ReadFile(context.Background(), "sbx-1", p); !errors.Is(err, ErrRelPathEscape) {
			t.Fatalf("ReadFile(%q) err = %v, want ErrRelPathEscape", p, err)
		}
	}
	if got := f.count(); got != 0 {
		t.Fatalf("control plane saw %d requests, want 0", got)
	}
}

// 判据 9：ReadFile 返回 MaxFileBytes+1 字节 → ErrFileTooLarge。
func TestKCIReadFileTooLarge(t *testing.T) {
	f := newKCIFake(t)
	f.setHooks(func(h *kciFakeHooks) {
		h.read = func(w http.ResponseWriter) {
			_, _ = w.Write(bytes.Repeat([]byte("x"), 65))
		}
	})
	c := kciTestClient(t, f, func(cfg *KCIConfig) { cfg.MaxFileBytes = 64 })
	if _, err := c.ReadFile(context.Background(), "sbx-1", "big.txt"); !errors.Is(err, ErrFileTooLarge) {
		t.Fatalf("ReadFile err = %v, want ErrFileTooLarge", err)
	}
}

// 判据 10：ReadFile 404 → ErrNotFound。
func TestKCIReadFileNotFound(t *testing.T) {
	f := newKCIFake(t)
	f.setHooks(func(h *kciFakeHooks) {
		h.read = func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusNotFound)
		}
	})
	c := kciTestClient(t, f, nil)
	if _, err := c.ReadFile(context.Background(), "sbx-1", "missing.txt"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ReadFile err = %v, want ErrNotFound", err)
	}
}

// ReadFile 非 404 非 200 → 带状态码的直接错误。
func TestKCIReadFileUnexpectedStatus(t *testing.T) {
	f := newKCIFake(t)
	f.setHooks(func(h *kciFakeHooks) {
		h.read = func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	c := kciTestClient(t, f, nil)
	_, err := c.ReadFile(context.Background(), "sbx-1", "x.txt")
	if err == nil || !strings.Contains(err.Error(), "http 500") {
		t.Fatalf("ReadFile err = %v, want http 500", err)
	}
}

// 判据 11：WriteFile 数据超 MaxFileBytes → ErrFileTooLarge 且控制面零请求。
func TestKCIWriteFileTooLarge(t *testing.T) {
	f := newKCIFake(t)
	c := kciTestClient(t, f, func(cfg *KCIConfig) { cfg.MaxFileBytes = 64 })
	if err := c.WriteFile(context.Background(), "sbx-1", "big.txt", make([]byte, 65)); !errors.Is(err, ErrFileTooLarge) {
		t.Fatalf("WriteFile err = %v, want ErrFileTooLarge", err)
	}
	if got := f.count(); got != 0 {
		t.Fatalf("control plane saw %d requests, want 0", got)
	}

	f.setHooks(func(h *kciFakeHooks) {
		h.write = func(w http.ResponseWriter, body []byte) {
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	if err := c.WriteFile(context.Background(), "sbx-1", "ok.txt", []byte("x")); err == nil || !strings.Contains(err.Error(), "http 500") {
		t.Fatalf("WriteFile err = %v, want http 500", err)
	}
}

// 判据 12：Delete 404 → (false, nil)；KCIProvider.Destroy 未存在实例 → ErrNotFound。
func TestKCIDeleteNotFound(t *testing.T) {
	f := newKCIFake(t)
	f.setHooks(func(h *kciFakeHooks) {
		h.delete = func(w http.ResponseWriter, id string) {
			w.WriteHeader(http.StatusNotFound)
		}
	})
	ctx := context.Background()
	c := kciTestClient(t, f, nil)
	existed, err := c.Delete(ctx, "ghost")
	if err != nil || existed {
		t.Fatalf("Delete(404) = (%v, %v), want (false, nil)", existed, err)
	}

	p, _ := kciTestProvider(t, f, nil)
	res, err := p.Destroy(ctx, "ghost")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("Provider.Destroy err = %v, want ErrNotFound", err)
	}
	if res.VerifiedZeroState {
		t.Fatal("Provider.Destroy reported zero-state for nonexistent instance")
	}
	if rep, rerr := p.Reconcile(ctx); rerr != nil || len(rep.DestroyedInstanceIDs) != 0 {
		t.Fatalf("Reconcile = %+v, %v", rep, rerr)
	}

	f.setHooks(func(h *kciFakeHooks) {
		h.delete = func(w http.ResponseWriter, id string) {
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	if _, err := c.Delete(ctx, "boom"); err == nil || !strings.Contains(err.Error(), "http 500") {
		t.Fatalf("Delete err = %v, want http 500", err)
	}
	if res, err := p.Destroy(ctx, "boom"); err == nil || len(res.Failures) != 1 {
		t.Fatalf("Provider.Destroy(500) = %+v, %v", res, err)
	}

	inst, err := p.Create(ctx, SandboxSpec{SessionID: "sess-del", Template: "tpl-a", TTL: time.Minute})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := inst.Destroy(ctx); err == nil {
		t.Fatal("Instance.Destroy(500) err = nil, want delete failure")
	}
	f.setHooks(func(h *kciFakeHooks) {
		h.delete = func(w http.ResponseWriter, id string) {
			w.WriteHeader(http.StatusNotFound)
		}
	})
	if _, err := inst.Destroy(ctx); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Instance.Destroy(404) err = %v, want ErrNotFound", err)
	}
}

// 判据 13a：Exec 的 WallClock 超 ExecTimeoutMax → budget_seconds 钳到上限。
func TestKCIExecBudgetClamp(t *testing.T) {
	f := newKCIFake(t)
	c := kciTestClient(t, f, func(cfg *KCIConfig) { cfg.ExecTimeoutMax = 5 * time.Second })
	ctx := context.Background()

	if _, err := c.Exec(ctx, "sbx-1", []string{"true"}, ExecBudget{WallClock: time.Hour, OutputCapBytes: 64}, nil); err != nil {
		t.Fatalf("Exec: %v", err)
	}
	payload := kciDecodeBody(t, kciLastExecReq(t, f.requests()))
	if payload["budget_seconds"] != float64(5) {
		t.Fatalf("budget_seconds = %v, want 5 (clamped to ExecTimeoutMax)", payload["budget_seconds"])
	}
	if payload["output_cap_bytes"] != float64(64) {
		t.Fatalf("output_cap_bytes = %v, want 64", payload["output_cap_bytes"])
	}

	// WallClock<=0 同样钳到上限；OutputCapBytes<=0 回落默认预算。
	if _, err := c.Exec(ctx, "sbx-1", []string{"true"}, ExecBudget{}, nil); err != nil {
		t.Fatalf("Exec default budget: %v", err)
	}
	payload = kciDecodeBody(t, kciLastExecReq(t, f.requests()))
	if payload["budget_seconds"] != float64(5) {
		t.Fatalf("default budget_seconds = %v, want 5", payload["budget_seconds"])
	}
	if payload["output_cap_bytes"] != float64(DefaultExecBudget().OutputCapBytes) {
		t.Fatalf("default output_cap_bytes = %v, want %d", payload["output_cap_bytes"], DefaultExecBudget().OutputCapBytes)
	}
}

// 判据 13b：Truncated 的 >= 边界（恰等于 OutputCapBytes 为 true，小于为 false）。
func TestKCIExecTruncatedBoundary(t *testing.T) {
	f := newKCIFake(t)
	c := kciTestClient(t, f, nil)
	ctx := context.Background()
	setOutputs := func(stdout, stderr string) {
		payload, err := json.Marshal(map[string]any{
			"exit_code":  0,
			"stdout_b64": base64.StdEncoding.EncodeToString([]byte(stdout)),
			"stderr_b64": base64.StdEncoding.EncodeToString([]byte(stderr)),
			"truncated":  false,
			"timed_out":  false,
		})
		if err != nil {
			t.Fatalf("marshal exec payload: %v", err)
		}
		f.setHooks(func(h *kciFakeHooks) {
			h.exec = func(w http.ResponseWriter, body []byte) {
				_, _ = w.Write(payload)
			}
		})
	}

	// stdout 4 + stderr 4 == cap 8 → Truncated。
	setOutputs("abcd", "efgh")
	res, err := c.Exec(ctx, "sbx-1", []string{"true"}, ExecBudget{WallClock: time.Second, OutputCapBytes: 8}, nil)
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if !res.Truncated {
		t.Fatalf("Truncated = false at exact OutputCapBytes boundary, want true")
	}
	if res.TimedOut {
		t.Fatal("TimedOut = true, want false")
	}

	// stdout 3 + stderr 2 < cap 8 → 不截断。
	setOutputs("abc", "de")
	res, err = c.Exec(ctx, "sbx-1", []string{"true"}, ExecBudget{WallClock: time.Second, OutputCapBytes: 8}, nil)
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if res.Truncated {
		t.Fatalf("Truncated = true below OutputCapBytes boundary, want false")
	}
}

// 判据 14：导出流含 symlink / ".." / 字符设备 / 超限文件 + 合法文件 → 全剔除且落库只含合法文件。
func TestKCIExportSanitizesHostileTar(t *testing.T) {
	f := newKCIFake(t)
	limits := DefaultArchiveLimits()
	f.setHooks(func(h *kciFakeHooks) {
		h.export = func(w http.ResponseWriter) {
			err := writeKCITar(w, []kciTarEntry{
				{name: "link", typeflag: tar.TypeSymlink, link: "/etc/passwd"},
				{name: "../escape.txt", body: []byte("x")},
				{name: "dev", typeflag: tar.TypeChar},
				{name: "big.bin", size: limits.MaxFileBytes + 1},
				{name: "keep/ok.txt", body: []byte("legit")},
			})
			if err != nil {
				f.t.Errorf("fake export stream: %v", err)
			}
		}
	})
	p, store := kciTestProvider(t, f, nil)
	ctx := context.Background()
	inst, err := p.Create(ctx, SandboxSpec{SessionID: "sess-dirty", Template: "tpl-a", TTL: time.Minute})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	ref, err := inst.ExportSnapshot(ctx)
	if err != nil {
		t.Fatalf("ExportSnapshot: %v", err)
	}

	wantSkips := map[string]string{
		"link":          "symlink-or-special",
		"../escape.txt": "path-escape",
		"dev":           "symlink-or-special",
		"big.bin":       "oversize-file",
	}
	gotSkips := map[string]string{}
	for _, s := range ref.Skipped {
		gotSkips[s.Path] = s.Reason
	}
	for path, reason := range wantSkips {
		if gotSkips[path] != reason {
			t.Fatalf("Skipped[%q] = %q, want %q (all skipped: %v)", path, gotSkips[path], reason, ref.Skipped)
		}
	}
	if ref.FileCount != 1 {
		t.Fatalf("FileCount = %d, want 1", ref.FileCount)
	}

	entries := kciArchiveContent(t, filepath.Join(store.Paths(), ref.ID+".tar"))
	if len(entries) != 2 {
		t.Fatalf("archive entries = %v, want exactly {keep/, keep/ok.txt}", entries)
	}
	if _, ok := entries["keep/"]; !ok {
		t.Fatalf("archive missing dir entry keep/: %v", entries)
	}
	if got, ok := entries["keep/ok.txt"]; !ok || got != "legit" {
		t.Fatalf("archive keep/ok.txt = %q (present=%v), want \"legit\"", got, ok)
	}
}

// 判据 15：同一实例两次 ExportSnapshot（服务端返回相同归档）→ snapshot_id 相同。
func TestKCIExportSnapshotDeterministic(t *testing.T) {
	f := newKCIFake(t)
	archive := kciTarBytes(t, []kciTarEntry{{name: "a.txt", body: []byte("A")}})
	f.setHooks(func(h *kciFakeHooks) {
		h.export = func(w http.ResponseWriter) {
			_, _ = w.Write(archive)
		}
	})
	p, store := kciTestProvider(t, f, nil)
	ctx := context.Background()
	inst, err := p.Create(ctx, SandboxSpec{SessionID: "sess-det", Template: "tpl-a", TTL: time.Minute})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	ref1, err := inst.ExportSnapshot(ctx)
	if err != nil {
		t.Fatalf("ExportSnapshot #1: %v", err)
	}
	ref2, err := inst.ExportSnapshot(ctx)
	if err != nil {
		t.Fatalf("ExportSnapshot #2: %v", err)
	}
	if ref1.ID != ref2.ID {
		t.Fatalf("snapshot ids differ: %s != %s", ref1.ID, ref2.ID)
	}
	if _, err := os.Stat(filepath.Join(store.Paths(), ref1.ID+".tar")); err != nil {
		t.Fatalf("archive not stored: %v", err)
	}

	// 导出端点非 200 → 直接错误，不登记。
	f.setHooks(func(h *kciFakeHooks) {
		h.export = func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusBadGateway)
		}
	})
	if _, err := inst.ExportSnapshot(ctx); err == nil || !strings.Contains(err.Error(), "http 502") {
		t.Fatalf("ExportSnapshot err = %v, want http 502", err)
	}
}

// 判据 16：Prewarm(3) 后 Destroy 池中一个 → 不再出现在池内，后续 Create 不返回它。
func TestKCIPrewarmPoolDestroy(t *testing.T) {
	f := newKCIFake(t)
	// BaseURL 带尾斜杠，顺带覆盖 Provider 的归一化裁剪。
	p, _ := kciTestProvider(t, f, func(cfg *KCIConfig) { cfg.BaseURL += "/" })
	ctx := context.Background()
	if err := p.Prewarm(ctx, 3, "tpl-a", "sess-pool"); err != nil {
		t.Fatalf("Prewarm: %v", err)
	}
	pool := kciPoolIDs(p)
	if len(pool) != 3 {
		t.Fatalf("prewarm pool = %v, want 3 instances", pool)
	}

	destroyed := pool[1]
	res, err := p.Destroy(ctx, destroyed)
	if err != nil {
		t.Fatalf("Destroy(%s): %v", destroyed, err)
	}
	if res.InstanceID != destroyed || !res.VerifiedZeroState {
		t.Fatalf("Destroy result = %+v, want id %s verified zero-state", res, destroyed)
	}
	if got := kciPoolIDs(p); len(got) != 2 || contains(got, destroyed) {
		t.Fatalf("prewarm pool after destroy = %v, want destroyed id %s absent", got, destroyed)
	}

	for _, want := range []string{pool[0], pool[2]} {
		inst, err := p.Create(ctx, SandboxSpec{SessionID: "sess-pool", Template: "tpl-a", TTL: time.Minute})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		if inst.ID() != want {
			t.Fatalf("Create returned %s, want pool head %s", inst.ID(), want)
		}
		if inst.ID() == destroyed {
			t.Fatalf("Create returned destroyed id %s", destroyed)
		}
	}

	deleted := false
	for _, req := range f.requests() {
		if req.method == http.MethodDelete && req.path == "/v1/sandboxes/"+destroyed {
			deleted = true
		}
	}
	if !deleted {
		t.Fatalf("no DELETE recorded for %s", destroyed)
	}

	// 模板不在白名单时 Prewarm 立即失败。
	if err := p.Prewarm(ctx, 1, "tpl-nope", "sess-pool"); !errors.Is(err, ErrInvalidSpec) {
		t.Fatalf("Prewarm(tpl-nope) err = %v, want ErrInvalidSpec", err)
	}
}

// 判据 17：全流程令牌只出现在 Authorization 头，URL / 错误文本 / Violations 零泄露。
func TestKCIFullFlowTokenContainment(t *testing.T) {
	f := newKCIFake(t)
	p, _ := kciTestProvider(t, f, nil)
	ctx := context.Background()
	inst, err := p.Create(ctx, SandboxSpec{SessionID: "sess-full", Template: "tpl-a", TTL: time.Minute})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if inst.SessionID() != "sess-full" {
		t.Fatalf("SessionID = %q, want sess-full", inst.SessionID())
	}

	if got, err := inst.ReadFile(ctx, "notes.txt"); err != nil || string(got) != "file-body" {
		t.Fatalf("ReadFile = (%q, %v), want (file-body, nil)", got, err)
	}
	if err := inst.WriteFile(ctx, "notes.txt", []byte("data")); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	res, err := inst.Exec(ctx, []string{"true"}, ExecBudget{WallClock: time.Second, OutputCapBytes: 128})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if string(res.Stdout) != "hi" {
		t.Fatalf("Exec stdout = %q, want hi", res.Stdout)
	}
	if len(res.Violations) != 2 {
		t.Fatalf("Exec violations = %v, want 2 observation entries", res.Violations)
	}
	for _, v := range res.Violations {
		if strings.Contains(v, kciTestToken) {
			t.Fatalf("violations leak token: %q", v)
		}
	}
	if _, err := inst.ExportSnapshot(ctx); err != nil {
		t.Fatalf("ExportSnapshot: %v", err)
	}

	// 500 且 body 回显 token：错误文本必须不含 token。
	f.setHooks(func(h *kciFakeHooks) {
		h.exec = func(w http.ResponseWriter, body []byte) {
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprintf(w, "upstream echoed Authorization: Bearer %s", kciTestToken)
		}
	})
	_, execErr := inst.Exec(ctx, []string{"true"}, ExecBudget{WallClock: time.Second, OutputCapBytes: 128})
	if execErr == nil {
		t.Fatal("Exec err = nil, want upstream 500 error")
	}
	if strings.Contains(execErr.Error(), kciTestToken) {
		t.Fatalf("error text leaks token: %q", execErr.Error())
	}

	if _, err := inst.Destroy(ctx); err != nil {
		t.Fatalf("Destroy: %v", err)
	}

	reqs := f.requests()
	if len(reqs) < 6 {
		t.Fatalf("recorded %d requests, want full flow (>=6)", len(reqs))
	}
	wantAuth := "Bearer " + kciTestToken
	for _, req := range reqs {
		if req.auth != wantAuth {
			t.Fatalf("%s %s Authorization = %q, want %q", req.method, req.uri, req.auth, wantAuth)
		}
		if strings.Contains(req.uri, kciTestToken) {
			t.Fatalf("token leaked into request URI %q", req.uri)
		}
		if strings.Contains(string(req.body), kciTestToken) {
			t.Fatalf("token leaked into %s %s body", req.method, req.uri)
		}
	}
}

// Exec 拒绝空 argv。
func TestKCIExecRejectsEmptyArgv(t *testing.T) {
	f := newKCIFake(t)
	c := kciTestClient(t, f, nil)
	if _, err := c.Exec(context.Background(), "sbx-1", nil, ExecBudget{}, nil); !errors.Is(err, ErrInvalidSpec) {
		t.Fatalf("Exec(nil argv) err = %v, want ErrInvalidSpec", err)
	}
	if _, err := c.Exec(context.Background(), "sbx-1", []string{""}, ExecBudget{}, nil); !errors.Is(err, ErrInvalidSpec) {
		t.Fatalf("Exec(\"\") err = %v, want ErrInvalidSpec", err)
	}
	if got := f.count(); got != 0 {
		t.Fatalf("control plane saw %d requests, want 0", got)
	}
}

// ObservePolicy 逐分支：干净探针 / 违规探针 / 不可读探针 / Exec 失败。
func TestKCIObservePolicy(t *testing.T) {
	probePayload := func(t *testing.T, rep ProbeReport) string {
		t.Helper()
		line, err := json.Marshal(rep)
		if err != nil {
			t.Fatalf("marshal probe report: %v", err)
		}
		payload, err := json.Marshal(map[string]any{
			"exit_code":  0,
			"stdout_b64": base64.StdEncoding.EncodeToString(line),
			"stderr_b64": "",
		})
		if err != nil {
			t.Fatalf("marshal exec payload: %v", err)
		}
		return string(payload)
	}
	serveExec := func(f *kciFake, payload string) {
		f.setHooks(func(h *kciFakeHooks) {
			h.exec = func(w http.ResponseWriter, body []byte) {
				_, _ = io.WriteString(w, payload)
			}
		})
	}
	createInst := func(t *testing.T, f *kciFake) Instance {
		t.Helper()
		p, _ := kciTestProvider(t, f, nil)
		inst, err := p.Create(context.Background(), SandboxSpec{SessionID: "sess-obs", Template: "tpl-a", TTL: time.Minute})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		return inst
	}

	t.Run("clean probe", func(t *testing.T) {
		f := newKCIFake(t)
		serveExec(f, probePayload(t, ProbeReport{UID: sandboxUID, GID: sandboxGID, Interfaces: []string{"lo"}}))
		obs, err := createInst(t, f).ObservePolicy(context.Background())
		if err != nil {
			t.Fatalf("ObservePolicy: %v", err)
		}
		if obs.Backend != "kci" || obs.NetworkEgress != "denied" {
			t.Fatalf("observation = %+v, want kci/denied", obs)
		}
		if obs.UID != sandboxUID || obs.GID != sandboxGID || !obs.DockerSocketAbsent {
			t.Fatalf("observation identity = %+v", obs)
		}
		if len(obs.Violations) != 0 {
			t.Fatalf("violations = %v, want none", obs.Violations)
		}
	})

	t.Run("dirty probe", func(t *testing.T) {
		f := newKCIFake(t)
		serveExec(f, probePayload(t, ProbeReport{
			UID: 0, GID: 0, EgressTest: true, HostFiles: []string{"/var/run/docker.sock"},
		}))
		obs, err := createInst(t, f).ObservePolicy(context.Background())
		if err != nil {
			t.Fatalf("ObservePolicy: %v", err)
		}
		if obs.NetworkEgress != "alive" || obs.DockerSocketAbsent {
			t.Fatalf("observation = %+v, want alive egress with docker socket visible", obs)
		}
		want := []string{
			"egress-reachable",
			fmt.Sprintf("uid=%d expected %d", 0, sandboxUID),
			"visible:/var/run/docker.sock",
		}
		for _, w := range want {
			if !contains(obs.Violations, w) {
				t.Fatalf("violations = %v, missing %q", obs.Violations, w)
			}
		}
	})

	t.Run("unreadable probe output", func(t *testing.T) {
		f := newKCIFake(t)
		serveExec(f, `{"exit_code":0,"stdout_b64":"bm90LWpzb24=","stderr_b64":""}`)
		obs, err := createInst(t, f).ObservePolicy(context.Background())
		if err != nil {
			t.Fatalf("ObservePolicy: %v", err)
		}
		if !contains(obs.Violations, "probe-output-unreadable") {
			t.Fatalf("violations = %v, want probe-output-unreadable", obs.Violations)
		}
	})

	t.Run("exec error", func(t *testing.T) {
		f := newKCIFake(t)
		f.setHooks(func(h *kciFakeHooks) {
			h.exec = func(w http.ResponseWriter, body []byte) {
				w.WriteHeader(http.StatusInternalServerError)
			}
		})
		if _, err := createInst(t, f).ObservePolicy(context.Background()); err == nil {
			t.Fatal("ObservePolicy err = nil, want exec failure")
		}
	})
}

// 传输层失败分支：控制面不可达时各方法直接报错。
func TestKCITransportErrors(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	ln.Close()
	c, err := NewKCIClient(KCIConfig{
		BaseURL:           "http://" + addr,
		APIToken:          kciTestToken,
		TemplateAllowlist: []string{"tpl-a"},
	})
	if err != nil {
		t.Fatalf("NewKCIClient: %v", err)
	}
	ctx := context.Background()
	if _, err := c.Create(ctx, "tpl-a", "sess", time.Minute); err == nil {
		t.Fatal("Create: want transport error")
	}
	if _, err := c.Exec(ctx, "sbx", []string{"true"}, ExecBudget{WallClock: time.Second, OutputCapBytes: 16}, nil); err == nil {
		t.Fatal("Exec: want transport error")
	}
	if _, err := c.ReadFile(ctx, "sbx", "a.txt"); err == nil {
		t.Fatal("ReadFile: want transport error")
	}
	if err := c.WriteFile(ctx, "sbx", "a.txt", []byte("x")); err == nil {
		t.Fatal("WriteFile: want transport error")
	}
	if _, err := c.ExportStream(ctx, "sbx"); err == nil {
		t.Fatal("ExportStream: want transport error")
	}
	if _, err := c.Delete(ctx, "sbx"); err == nil {
		t.Fatal("Delete: want transport error")
	}
}

// Provider.Create 入参校验分支：缺会话 / 非法 env 键 / 未白名单模板全部零请求拒绝。
func TestKCIProviderCreateValidation(t *testing.T) {
	f := newKCIFake(t)
	p, _ := kciTestProvider(t, f, nil)
	ctx := context.Background()
	if _, err := p.Create(ctx, SandboxSpec{Template: "tpl-a", TTL: time.Minute}); !errors.Is(err, ErrInvalidSpec) {
		t.Fatalf("Create(no session) err = %v, want ErrInvalidSpec", err)
	}
	if _, err := p.Create(ctx, SandboxSpec{SessionID: "s", Template: "tpl-a", Env: map[string]string{"BAD-KEY": "v"}}); !errors.Is(err, ErrInvalidSpec) {
		t.Fatalf("Create(bad env key) err = %v, want ErrInvalidSpec", err)
	}
	if _, err := p.Create(ctx, SandboxSpec{SessionID: "s", Template: "tpl-nope"}); !errors.Is(err, ErrInvalidSpec) {
		t.Fatalf("Create(unallowlisted template) err = %v, want ErrInvalidSpec", err)
	}
	if got := f.count(); got != 0 {
		t.Fatalf("control plane saw %d requests, want 0", got)
	}
}
