package sandbox

// kci_fake_test.go — KCI 假控制面夹具（K1 用）：记录请求、可注入 hook。
//
// 说明：kci_materialize_test.go 依赖本夹具（newKCIFake / kciTestClient / kciTestToken）。

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

const kciTestToken = "test-token-value"

type kciReq struct {
	method string
	uri    string
	body   []byte
	auth   string
}

type kciFakeHooks struct {
	create func(w http.ResponseWriter, body []byte)
	exec   func(w http.ResponseWriter, body []byte)
	write  func(w http.ResponseWriter, body []byte)
	read   func(w http.ResponseWriter, body []byte)
	remove func(w http.ResponseWriter, body []byte)
	export func(w http.ResponseWriter, body []byte)
}

type kciFake struct {
	mu     sync.Mutex
	reqs   []kciReq
	hooks  kciFakeHooks
	server *httptest.Server
}

func newKCIFake(t *testing.T) *kciFake {
	t.Helper()
	f := &kciFake{}
	f.server = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.server.Close)
	return f
}

func (f *kciFake) setHooks(fn func(h *kciFakeHooks)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(&f.hooks)
}

func (f *kciFake) requests() []kciReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]kciReq, len(f.reqs))
	copy(out, f.reqs)
	return out
}

func (f *kciFake) URL() string { return f.server.URL }

func (f *kciFake) handle(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.reqs = append(f.reqs, kciReq{method: r.Method, uri: r.RequestURI,
		body: body, auth: r.Header.Get("Authorization")})
	hooks := f.hooks
	f.mu.Unlock()

	path := r.URL.Path
	switch {
	case r.Method == http.MethodPost && path == "/v1/sandboxes":
		if hooks.create != nil {
			hooks.create(w, body)
			return
		}
		_, _ = w.Write([]byte(`{"id":"sbx-1"}`))
	case r.Method == http.MethodPost && len(path) > 5 && path[len(path)-5:] == "/exec":
		if hooks.exec != nil {
			hooks.exec(w, body)
			return
		}
		_, _ = w.Write([]byte(`{"exit_code":0}`))
	case r.Method == http.MethodPut:
		if hooks.write != nil {
			hooks.write(w, body)
			return
		}
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodGet && len(path) > 5 && path[len(path)-7:] == "/export":
		if hooks.export != nil {
			hooks.export(w, body)
			return
		}
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodGet:
		if hooks.read != nil {
			hooks.read(w, body)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	case r.Method == http.MethodDelete:
		if hooks.remove != nil {
			hooks.remove(w, body)
			return
		}
		w.WriteHeader(http.StatusOK)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// kciTestClient 返回指向假控制面的客户端；cfg 非空时在其基础上改。
func kciTestClient(t *testing.T, f *kciFake, mutate func(*KCIConfig)) *KCIClient {
	t.Helper()
	cfg := KCIConfig{
		BaseURL:           f.URL(),
		APIToken:          kciTestToken,
		TemplateAllowlist: []string{"default"},
		MaxFileBytes:      1 << 20,
		ExecTimeoutMax:    2 * time.Minute,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	c, err := NewKCIClient(cfg)
	if err != nil {
		t.Fatalf("NewKCIClient: %v", err)
	}
	return c
}
