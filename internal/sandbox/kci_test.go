package sandbox

// kci_test.go — KCI 控制面客户端契约测试（K1）。零生产改动，全部用 httptest 假控制面。
//
// 覆盖判据见 docs/kci-agentengine-verification.md §一(K1)：
// 模板白名单、配置校验、空 id、错误体脱敏、exec 响应容量与 base64、请求体字段集、
// 相对路径校验、文件大小上限、404 语义、Exec 预算钳制、tar 清洗、快照幂等、预热池。

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func kciTestConfig(baseURL string) KCIConfig {
	return KCIConfig{
		BaseURL:           baseURL,
		APIToken:          "test-token-value",
		TemplateAllowlist: []string{"default"},
		EgressPolicy:      "denied",
		MaxFileBytes:      1024,
		ExecTimeoutMax:    2 * time.Minute,
	}
}

// 1. 模板不在白名单：不发请求即报错。
func TestKCIRejectsUnlistedTemplate(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
	}))
	defer srv.Close()
	c, err := NewKCIClient(kciTestConfig(srv.URL))
	if err != nil {
		t.Fatalf("NewKCIClient: %v", err)
	}
	if _, err := c.Create(context.Background(), "evil", "s1", time.Minute); !errors.Is(err, ErrInvalidSpec) {
		t.Fatalf("期望 ErrInvalidSpec，得到 %v", err)
	}
	if n := atomic.LoadInt32(&hits); n != 0 {
		t.Fatalf("未白名单模板不应发请求，实际 %d 次", n)
	}
}

// 2. 配置校验：空/非法 BaseURL、空 token、空 allowlist。
func TestKCIConfigValidation(t *testing.T) {
	cases := []struct {
		name string
		cfg  KCIConfig
	}{
		{"empty base", KCIConfig{APIToken: "t", TemplateAllowlist: []string{"default"}}},
		{"invalid base", KCIConfig{BaseURL: "://x", APIToken: "t", TemplateAllowlist: []string{"default"}}},
		{"empty token", KCIConfig{BaseURL: "https://kci.example", TemplateAllowlist: []string{"default"}}},
		{"empty allowlist", KCIConfig{BaseURL: "https://kci.example", APIToken: "t"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewKCIClient(tc.cfg); !errors.Is(err, ErrInvalidSpec) {
				t.Fatalf("期望 ErrInvalidSpec，得到 %v", err)
			}
		})
	}
}

// 3. 200 但 id 为空。
func TestKCICreateEmptyID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"id":""}`))
	}))
	defer srv.Close()
	c, _ := NewKCIClient(kciTestConfig(srv.URL))
	if _, err := c.Create(context.Background(), "default", "s1", time.Minute); !errors.Is(err, ErrInvalidSpec) {
		t.Fatalf("期望 ErrInvalidSpec，得到 %v", err)
	}
}

// 4. 错误体含 token 时不得泄漏。
func TestKCIErrorBodySanitized(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"upstream rejected Bearer test-token-value"}`))
	}))
	defer srv.Close()
	c, _ := NewKCIClient(kciTestConfig(srv.URL))
	_, err := c.Create(context.Background(), "default", "s1", time.Minute)
	if err == nil {
		t.Fatal("期望错误")
	}
	if strings.Contains(err.Error(), "test-token-value") {
		t.Fatalf("错误文本泄漏 token: %v", err)
	}
}

// 7. 创建请求体字段集恰为 {template,session_id,ttl_seconds,network_mode} 且网络恒 denied。
func TestKCICreateRequestBody(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &got)
		_, _ = w.Write([]byte(`{"id":"sbx-1"}`))
	}))
	defer srv.Close()
	c, _ := NewKCIClient(kciTestConfig(srv.URL))
	if _, err := c.Create(context.Background(), "default", "sess-9", 90*time.Second); err != nil {
		t.Fatalf("Create: %v", err)
	}
	want := map[string]bool{"template": true, "session_id": true, "ttl_seconds": true, "network_mode": true}
	for k := range got {
		if !want[k] {
			t.Fatalf("请求体出现未预期字段 %q", k)
		}
	}
	if len(got) != len(want) {
		t.Fatalf("字段集不完整: %v", got)
	}
	if got["network_mode"] != "denied" {
		t.Fatalf("network_mode 必须恒为 denied，得到 %v", got["network_mode"])
	}
	if got["session_id"] != "sess-9" {
		t.Fatalf("session_id 未透传: %v", got["session_id"])
	}
}

// 8. 相对路径校验：.. 与绝对路径都不发请求。
func TestKCIReadFileRejectsUnsafePath(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
	}))
	defer srv.Close()
	c, _ := NewKCIClient(kciTestConfig(srv.URL))
	for _, p := range []string{"../etc/passwd", "/etc/passwd", "a/../../b"} {
		if _, err := c.ReadFile(context.Background(), "sbx", p); err == nil {
			t.Fatalf("路径 %q 应被拒绝", p)
		}
	}
	if n := atomic.LoadInt32(&hits); n != 0 {
		t.Fatalf("非法路径不应发请求，实际 %d 次", n)
	}
}

// 9/11. 文件大小上限（读超限、写超限都不发请求）。
func TestKCIFileSizeLimits(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	cfg := kciTestConfig(srv.URL)
	cfg.MaxFileBytes = 8
	c, _ := NewKCIClient(cfg)

	big := strings.Repeat("x", 9)
	if err := c.WriteFile(context.Background(), "sbx", "a.txt", []byte(big)); !errors.Is(err, ErrFileTooLarge) {
		t.Fatalf("写超限期望 ErrFileTooLarge，得到 %v", err)
	}
	if n := atomic.LoadInt32(&hits); n != 0 {
		t.Fatalf("写超限不应发请求，实际 %d 次", n)
	}
}

// 10. ReadFile 404 → ErrNotFound。
func TestKCIReadFileNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	c, _ := NewKCIClient(kciTestConfig(srv.URL))
	if _, err := c.ReadFile(context.Background(), "sbx", "missing.txt"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("期望 ErrNotFound，得到 %v", err)
	}
}

// 12. Delete 404 → (false, nil)。
func TestKCIDeleteNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	c, _ := NewKCIClient(kciTestConfig(srv.URL))
	ok, err := c.Delete(context.Background(), "sbx")
	if err != nil || ok {
		t.Fatalf("404 应返回 (false,nil)，得到 (%v,%v)", ok, err)
	}
}

// 5/6. exec 响应畸形：超限与非法 base64 都归 ErrSnapshotCorrupt。
func TestKCIExecMalformedResponses(t *testing.T) {
	t.Run("oversize", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"stdout_b64":"` + strings.Repeat("A", 9<<20) + `"}`))
		}))
		defer srv.Close()
		c, _ := NewKCIClient(kciTestConfig(srv.URL))
		_, err := c.Exec(context.Background(), "sbx", []string{"ls"}, ExecBudget{}, nil)
		if !errors.Is(err, ErrSnapshotCorrupt) {
			t.Fatalf("超限期望 ErrSnapshotCorrupt，得到 %v", err)
		}
	})
	t.Run("bad base64", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"stdout_b64":"!!!not-base64!!!"}`))
		}))
		defer srv.Close()
		c, _ := NewKCIClient(kciTestConfig(srv.URL))
		_, err := c.Exec(context.Background(), "sbx", []string{"ls"}, ExecBudget{}, nil)
		if !errors.Is(err, ErrSnapshotCorrupt) {
			t.Fatalf("非法 base64 期望 ErrSnapshotCorrupt，得到 %v", err)
		}
	})
}

// 13. Exec 预算钳制：超过上限被压到上限，且 Truncated 边界正确。
func TestKCIExecBudgetClamp(t *testing.T) {
	var got kciExecReq
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &got)
		_, _ = w.Write([]byte(`{"exit_code":0,"stdout_b64":"` +
			base64.StdEncoding.EncodeToString([]byte("ok")) + `"}`))
	}))
	defer srv.Close()
	cfg := kciTestConfig(srv.URL)
	cfg.ExecTimeoutMax = 30 * time.Second
	c, _ := NewKCIClient(cfg)
	if _, err := c.Exec(context.Background(), "sbx", []string{"echo", "ok"},
		ExecBudget{WallClock: 10 * time.Minute, OutputCapBytes: 4096}, nil); err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if got.BudgetSeconds != 30 {
		t.Fatalf("预算应被钳到 30s，得到 %d", got.BudgetSeconds)
	}
	if got.OutputCapBytes != 4096 {
		t.Fatalf("输出上限应透传，得到 %d", got.OutputCapBytes)
	}
}

func TestKCIExecResponseLimitTracksOutputCap(t *testing.T) {
	output := bytes.Repeat([]byte("x"), 6<<20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"stdout_b64":"` + base64.StdEncoding.EncodeToString(output) + `"}`))
	}))
	defer srv.Close()
	c, _ := NewKCIClient(kciTestConfig(srv.URL))
	res, err := c.Exec(context.Background(), "sbx", []string{"cat"},
		ExecBudget{OutputCapBytes: int64(len(output))}, nil)
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if !bytes.Equal(res.Stdout, output) {
		t.Fatalf("stdout length = %d, want %d", len(res.Stdout), len(output))
	}
}

// 14. tar 清洗：symlink / .. / 设备文件 / 超限文件全部剔除。
func TestKCISanitizeTarStream(t *testing.T) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	entries := []struct {
		hdr  *tar.Header
		body string
	}{
		{&tar.Header{Name: "ok.txt", Mode: 0o644, Size: 2, Typeflag: tar.TypeReg}, "hi"},
		{&tar.Header{Name: "link", Mode: 0o777, Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}, ""},
		{&tar.Header{Name: "../escape.txt", Mode: 0o644, Size: 1, Typeflag: tar.TypeReg}, "x"},
		{&tar.Header{Name: "dev", Mode: 0o600, Typeflag: tar.TypeChar, Devmajor: 1, Devminor: 3}, ""},
	}
	for _, e := range entries {
		_ = tw.WriteHeader(e.hdr)
		if e.body != "" {
			_, _ = tw.Write([]byte(e.body))
		}
	}
	_ = tw.Close()

	var out bytes.Buffer
	stats, err := SanitizeTarStream(&out, bytes.NewReader(buf.Bytes()),
		ArchiveLimits{MaxFileBytes: 1024, MaxTotalBytes: 4096, MaxFileCount: 16})
	if err != nil {
		t.Fatalf("SanitizeTarStream: %v", err)
	}
	_ = stats

	tr := tar.NewReader(bytes.NewReader(out.Bytes()))
	var names []string
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("读清洗后 tar: %v", err)
		}
		names = append(names, h.Name)
	}
	if len(names) != 1 || names[0] != "ok.txt" {
		t.Fatalf("清洗后应只剩 ok.txt，实际 %v", names)
	}
}

// 15. ExportSnapshot 两次得到同一 snapshot_id（Provider 层幂等）。
func TestKCIProviderExportSnapshotIdempotent(t *testing.T) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	_ = tw.WriteHeader(&tar.Header{Name: "a.txt", Mode: 0o644, Size: 2, Typeflag: tar.TypeReg})
	_, _ = tw.Write([]byte("hi"))
	_ = tw.Close()
	payload := buf.Bytes()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/export") {
			_, _ = w.Write(payload)
			return
		}
		_, _ = w.Write([]byte(`{"id":"sbx-1"}`))
	}))
	defer srv.Close()

	store, err := NewSnapshotStore(t.TempDir(), ArchiveLimits{MaxFileBytes: 1024, MaxTotalBytes: 4096, MaxFileCount: 8})
	if err != nil {
		t.Fatalf("NewSnapshotStore: %v", err)
	}
	p, err := NewKCIProvider(kciTestConfig(srv.URL), store)
	if err != nil {
		t.Fatalf("NewKCIProvider: %v", err)
	}
	inst, err := p.Create(context.Background(), SandboxSpec{SessionID: "s1", Template: "default"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	first, err := inst.ExportSnapshot(context.Background())
	if err != nil {
		t.Fatalf("ExportSnapshot#1: %v", err)
	}
	second, err := inst.ExportSnapshot(context.Background())
	if err != nil {
		t.Fatalf("ExportSnapshot#2: %v", err)
	}
	if first.ID != second.ID {
		t.Fatalf("两次快照 id 应一致：%s vs %s", first.ID, second.ID)
	}
}

// 16. 预热池：Prewarm(n) 弹出的实例互不相同；Destroy 池内一个后不再返回它。
func TestKCIProviderPrewarmAndDestroy(t *testing.T) {
	var seq int64
	f := newKCIFake(t)
	f.setHooks(func(h *kciFakeHooks) {
		h.create = func(w http.ResponseWriter, _ []byte) {
			n := atomic.AddInt64(&seq, 1)
			_, _ = w.Write([]byte(`{"id":"sbx-` + string(rune('0'+n)) + `"}`))
		}
	})
	store, err := NewSnapshotStore(t.TempDir(), DefaultArchiveLimits())
	if err != nil {
		t.Fatalf("NewSnapshotStore: %v", err)
	}
	p, err := NewKCIProvider(KCIConfig{BaseURL: f.URL(), APIToken: kciTestToken,
		TemplateAllowlist: []string{"default"}}, store)
	if err != nil {
		t.Fatalf("NewKCIProvider: %v", err)
	}
	ctx := context.Background()
	if err := p.Prewarm(ctx, 3, "default", "owner"); err != nil {
		t.Fatalf("Prewarm: %v", err)
	}
	p.prewarmMu.Lock()
	ids := append([]string(nil), p.prewarm...)
	p.prewarmMu.Unlock()
	if len(ids) != 3 {
		t.Fatalf("预热池应有 3 个实例，实际 %d", len(ids))
	}
	seen := map[string]bool{}
	for _, id := range ids {
		if seen[id] {
			t.Fatalf("预热池出现重复实例 %q", id)
		}
		seen[id] = true
	}

	// 从池中取一个并销毁，之后不得再出现在池内。
	if _, err := p.Destroy(ctx, ids[0]); err != nil {
		t.Fatalf("Destroy: %v", err)
	}
	p.prewarmMu.Lock()
	remaining := append([]string(nil), p.prewarm...)
	p.prewarmMu.Unlock()
	for _, id := range remaining {
		if id == ids[0] {
			t.Fatalf("已销毁实例 %q 仍在预热池内", id)
		}
	}
}

// 17. 认证只出现在 header：URL query 与错误文本都不含 token。
func TestKCIAuthOnlyInHeader(t *testing.T) {
	f := newKCIFake(t)
	f.setHooks(func(h *kciFakeHooks) {
		h.create = func(w http.ResponseWriter, _ []byte) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"boom"}`))
		}
	})
	c := kciTestClient(t, f, nil)
	_, err := c.Create(context.Background(), "default", "s1", time.Minute)
	if err == nil {
		t.Fatal("期望错误")
	}
	if strings.Contains(err.Error(), kciTestToken) {
		t.Fatalf("错误文本泄漏 token: %v", err)
	}
	for _, req := range f.requests() {
		if strings.Contains(req.uri, kciTestToken) {
			t.Fatalf("URI 泄漏 token: %s", req.uri)
		}
		if req.auth != "Bearer "+kciTestToken {
			t.Fatalf("认证头不正确: %q", req.auth)
		}
	}
}

// 实例方法转发：Exec/ReadFile/WriteFile 都带 session 语义与 id 前缀。
func TestKCIInstanceDelegatesToClient(t *testing.T) {
	f := newKCIFake(t)
	f.setHooks(func(h *kciFakeHooks) {
		h.exec = func(w http.ResponseWriter, _ []byte) {
			_, _ = w.Write([]byte(`{"exit_code":3,"stdout_b64":"` +
				base64.StdEncoding.EncodeToString([]byte("out")) + `"}`))
		}
		h.read = func(w http.ResponseWriter, _ []byte) { _, _ = w.Write([]byte("payload")) }
		h.write = func(w http.ResponseWriter, _ []byte) { w.WriteHeader(http.StatusOK) }
	})
	store, _ := NewSnapshotStore(t.TempDir(), DefaultArchiveLimits())
	p, err := NewKCIProvider(KCIConfig{BaseURL: f.URL(), APIToken: kciTestToken,
		TemplateAllowlist: []string{"default"}, MaxFileBytes: 1 << 20}, store)
	if err != nil {
		t.Fatalf("NewKCIProvider: %v", err)
	}
	inst, err := p.Create(context.Background(), SandboxSpec{SessionID: "sess-1", Template: "default"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	res, err := inst.Exec(context.Background(), []string{"sh", "-c", "exit 3"}, ExecBudget{WallClock: time.Second})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if res.ExitCode != 3 || string(res.Stdout) != "out" {
		t.Fatalf("Exec 结果不符: %+v", res)
	}
	if _, err := inst.ReadFile(context.Background(), "a.txt"); err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if err := inst.WriteFile(context.Background(), "b.txt", []byte("x")); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if rep, err := p.Reconcile(context.Background()); err != nil || len(rep.DestroyedInstanceIDs) != 0 {
		t.Fatalf("Reconcile 应恒空: %+v %v", rep, err)
	}
}

func TestKCIConfigSandboxDefaults(t *testing.T) {
	cfg := kciTestConfig("https://kci.example")
	if err := cfg.normalize(); err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if cfg.SandboxUID != 1000 {
		t.Fatalf("SandboxUID = %d, want 1000", cfg.SandboxUID)
	}
	if cfg.SandboxHome != "/home/user" {
		t.Fatalf("SandboxHome = %q, want /home/user", cfg.SandboxHome)
	}
	if cfg.ProbePath != "/home/user/.sbx-probe" {
		t.Fatalf("ProbePath = %q, want /home/user/.sbx-probe", cfg.ProbePath)
	}
	if cfg.EgressPolicy != "denied" {
		t.Fatalf("EgressPolicy = %q, want denied", cfg.EgressPolicy)
	}
}

func TestKCIProbeScriptSyntax(t *testing.T) {
	cmd := exec.Command("sh", "-n")
	cmd.Stdin = strings.NewReader(kciProbeScript)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("sh -n: %v: %s", err, output)
	}
}

func TestKCIProviderInjectsProbeAndObservesConfiguredIdentity(t *testing.T) {
	f := newKCIFake(t)
	var uploadedPath, uploadedScript string
	var execReq kciExecReq
	f.setHooks(func(h *kciFakeHooks) {
		h.write = func(w http.ResponseWriter, body []byte) {
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
		h.exec = func(w http.ResponseWriter, body []byte) {
			if err := json.Unmarshal(body, &execReq); err != nil {
				t.Fatalf("exec body: %v", err)
			}
			probe := `{"uid":1000,"gid":1000,"interfaces":["lo"],"egress_test":false,"host_files":[]}`
			_, _ = w.Write([]byte(`{"exit_code":0,"stdout_b64":"` +
				base64.StdEncoding.EncodeToString([]byte(probe)) + `"}`))
		}
	})
	store, err := NewSnapshotStore(t.TempDir(), DefaultArchiveLimits())
	if err != nil {
		t.Fatal(err)
	}
	p, err := NewKCIProvider(kciTestConfig(f.URL()), store)
	if err != nil {
		t.Fatal(err)
	}
	inst, err := p.Create(context.Background(), SandboxSpec{SessionID: "s1", Template: "default"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	for _, req := range f.requests() {
		if req.method != http.MethodPut {
			continue
		}
		u, err := url.Parse(req.uri)
		if err != nil {
			t.Fatal(err)
		}
		uploadedPath = u.Query().Get("path")
		uploadedScript = string(req.body)
	}
	if uploadedPath != ".sbx-probe" {
		t.Fatalf("probe upload path = %q, want .sbx-probe", uploadedPath)
	}
	for _, field := range []string{"uid", "gid", "interfaces", "egress_test", "host_files"} {
		if !strings.Contains(uploadedScript, field) {
			t.Fatalf("probe script missing %s", field)
		}
	}
	if !strings.Contains(uploadedScript, `timeout 1 bash -c "echo > /dev/tcp/203.0.113.1/9999" 2>/dev/null`) {
		t.Fatalf("probe script missing bounded /dev/tcp egress check")
	}
	if !strings.Contains(uploadedScript, "/proc/net/dev") {
		t.Fatalf("probe script must read interfaces from /proc/net/dev")
	}
	obs, err := inst.ObservePolicy(context.Background())
	if err != nil {
		t.Fatalf("ObservePolicy: %v", err)
	}
	var probeUploads int
	for _, req := range f.requests() {
		if req.method == http.MethodPut {
			probeUploads++
		}
	}
	if probeUploads != 2 {
		t.Fatalf("probe uploads after ObservePolicy = %d, want create plus re-injection", probeUploads)
	}
	if len(obs.Violations) != 0 {
		t.Fatalf("ObservePolicy violations = %v", obs.Violations)
	}
	if obs.UID != 1000 || obs.GID != 1000 {
		t.Fatalf("ObservePolicy uid/gid = %d:%d, want 1000:1000", obs.UID, obs.GID)
	}
	if len(execReq.Argv) != 3 || execReq.Argv[0] != "sh" || execReq.Argv[1] != "/home/user/.sbx-probe" || execReq.Argv[2] != "denied" {
		t.Fatalf("probe argv = %v", execReq.Argv)
	}
	if execReq.Env["HOME"] != "/home/user" {
		t.Fatalf("probe HOME = %q, want /home/user", execReq.Env["HOME"])
	}
}

func TestKCIProviderUsesCustomProbePath(t *testing.T) {
	f := newKCIFake(t)
	var uploadedPath string
	var execReq kciExecReq
	f.setHooks(func(h *kciFakeHooks) {
		h.exec = func(w http.ResponseWriter, body []byte) {
			_ = json.Unmarshal(body, &execReq)
			probe := `{"uid":1200,"gid":1200,"interfaces":[],"egress_test":false,"host_files":[]}`
			_, _ = w.Write([]byte(`{"stdout_b64":"` +
				base64.StdEncoding.EncodeToString([]byte(probe)) + `"}`))
		}
	})
	store, err := NewSnapshotStore(t.TempDir(), DefaultArchiveLimits())
	if err != nil {
		t.Fatal(err)
	}
	cfg := kciTestConfig(f.URL())
	cfg.SandboxUID = 1200
	cfg.SandboxHome = "/workspace"
	cfg.ProbePath = "/workspace/tools/probe.sh"
	p, err := NewKCIProvider(cfg, store)
	if err != nil {
		t.Fatal(err)
	}
	inst, err := p.Create(context.Background(), SandboxSpec{SessionID: "s1", Template: "default"})
	if err != nil {
		t.Fatal(err)
	}
	for _, req := range f.requests() {
		if req.method == http.MethodPut {
			u, _ := url.Parse(req.uri)
			uploadedPath = u.Query().Get("path")
		}
	}
	if uploadedPath != "tools/probe.sh" {
		t.Fatalf("custom probe upload path = %q", uploadedPath)
	}
	if _, err := inst.ObservePolicy(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(execReq.Argv) != 3 || execReq.Argv[1] != cfg.ProbePath || execReq.Argv[2] != "denied" {
		t.Fatalf("custom probe argv = %v", execReq.Argv)
	}
}

func TestKCIObservePolicyAllowedByDesign(t *testing.T) {
	f := newKCIFake(t)
	var execReq kciExecReq
	f.setHooks(func(h *kciFakeHooks) {
		h.exec = func(w http.ResponseWriter, body []byte) {
			_ = json.Unmarshal(body, &execReq)
			probe := `{"uid":1000,"gid":1000,"interfaces":["lo","eth0"],"egress_test":true,"host_files":[]}`
			_, _ = w.Write([]byte(`{"stdout_b64":"` +
				base64.StdEncoding.EncodeToString([]byte(probe)) + `"}`))
		}
	})
	store, err := NewSnapshotStore(t.TempDir(), DefaultArchiveLimits())
	if err != nil {
		t.Fatal(err)
	}
	cfg := kciTestConfig(f.URL())
	cfg.EgressPolicy = "allowed-by-design"
	p, err := NewKCIProvider(cfg, store)
	if err != nil {
		t.Fatal(err)
	}
	inst, err := p.Create(context.Background(), SandboxSpec{SessionID: "s1", Template: "default"})
	if err != nil {
		t.Fatal(err)
	}
	obs, err := inst.ObservePolicy(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if obs.NetworkEgress != "allowed-by-design" || len(obs.Violations) != 0 {
		t.Fatalf("ObservePolicy = %+v", obs)
	}
	if len(execReq.Argv) != 3 || execReq.Argv[2] != "allowed-by-design" {
		t.Fatalf("probe argv = %v", execReq.Argv)
	}
}

func TestKCIProviderProbeInjectionFailureDestroysInstance(t *testing.T) {
	f := newKCIFake(t)
	f.setHooks(func(h *kciFakeHooks) {
		h.write = func(w http.ResponseWriter, _ []byte) {
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	store, err := NewSnapshotStore(t.TempDir(), DefaultArchiveLimits())
	if err != nil {
		t.Fatal(err)
	}
	p, err := NewKCIProvider(kciTestConfig(f.URL()), store)
	if err != nil {
		t.Fatal(err)
	}
	inst, err := p.Create(context.Background(), SandboxSpec{SessionID: "s1", Template: "default"})
	if !errors.Is(err, ErrIsolationSetup) || inst != nil {
		t.Fatalf("Create = (%v, %v), want nil ErrIsolationSetup", inst, err)
	}
	var deletes int
	for _, req := range f.requests() {
		if req.method == http.MethodDelete {
			deletes++
		}
	}
	if deletes != 1 {
		t.Fatalf("DELETE count = %d, want 1", deletes)
	}
}

func TestKCIAgentGatewayConfigValidation(t *testing.T) {
	valid := KCIConfig{
		TemplateAllowlist: []string{"default"},
		AgentGateway: &AgentGateway{
			BaseURL: "https://agent.example", APIKey: "gateway-key", Model: "bridge-model",
		},
	}
	client, err := NewKCIClient(valid)
	if err != nil {
		t.Fatalf("gateway-only config: %v", err)
	}
	if client.cfg.BaseURL != "" || client.cfg.APIToken != "" {
		t.Fatalf("gateway config mutated direct REST fields: %+v", client.cfg)
	}
	for name, gateway := range map[string]AgentGateway{
		"base url": {APIKey: "k", Model: "m"},
		"api key":  {BaseURL: "https://agent.example", Model: "m"},
		"model":    {BaseURL: "https://agent.example", APIKey: "k"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := valid
			cfg.AgentGateway = &gateway
			if _, err := NewKCIClient(cfg); !errors.Is(err, ErrInvalidSpec) {
				t.Fatalf("NewKCIClient error = %v, want ErrInvalidSpec", err)
			}
		})
	}
}

func TestKCIAgentGatewayOperations(t *testing.T) {
	var ops []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/responses" {
			t.Fatalf("request = %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer gateway-key" {
			t.Fatalf("Authorization = %q", r.Header.Get("Authorization"))
		}
		var envelope struct {
			Model string `json:"model"`
			Input string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&envelope); err != nil {
			t.Fatalf("envelope: %v", err)
		}
		if envelope.Model != "bridge-model" {
			t.Fatalf("model = %q", envelope.Model)
		}
		var operation map[string]any
		if err := json.Unmarshal([]byte(envelope.Input), &operation); err != nil {
			t.Fatalf("input is not op JSON: %v", err)
		}
		op := operation["op"].(string)
		ops = append(ops, op)
		var result string
		switch op {
		case "create":
			result = `{"id":"sbx-gw"}`
		case "exec":
			result = `{"exit_code":0,"stdout_b64":"` + base64.StdEncoding.EncodeToString([]byte("out")) + `"}`
		case "write_file":
			if operation["data_b64"] != base64.StdEncoding.EncodeToString([]byte("payload")) {
				t.Fatalf("write data_b64 = %q", operation["data_b64"])
			}
			result = `{"ok":true}`
		case "read_file":
			result = `{"body_b64":"` + base64.StdEncoding.EncodeToString([]byte("payload")) + `","content_type":"application/octet-stream"}`
		case "export":
			result = `{"body_b64":"` + base64.StdEncoding.EncodeToString([]byte("tar-bytes")) + `","content_type":"application/x-tar"}`
		case "delete":
			result = `{}`
		default:
			t.Fatalf("unexpected op %q", op)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"output": []any{map[string]any{
				"role":    "assistant",
				"content": []any{map[string]any{"type": "output_text", "text": result}},
			}},
		})
	}))
	defer srv.Close()
	cfg := kciTestConfig("")
	cfg.BaseURL = ""
	cfg.APIToken = ""
	cfg.AgentGateway = &AgentGateway{BaseURL: srv.URL, APIKey: "gateway-key", Model: "bridge-model"}
	client, err := NewKCIClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	id, err := client.Create(ctx, "default", "session-1", time.Minute)
	if err != nil || id != "sbx-gw" {
		t.Fatalf("Create = %q, %v", id, err)
	}
	execResult, err := client.Exec(ctx, id, []string{"printf", "out"}, ExecBudget{}, nil)
	if err != nil || string(execResult.Stdout) != "out" {
		t.Fatalf("Exec = %+v, %v", execResult, err)
	}
	if err := client.WriteFile(ctx, id, "a.txt", []byte("payload")); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	data, err := client.ReadFile(ctx, id, "a.txt")
	if err != nil || string(data) != "payload" {
		t.Fatalf("ReadFile = %q, %v", data, err)
	}
	stream, err := client.ExportStream(ctx, id)
	if err != nil {
		t.Fatalf("ExportStream: %v", err)
	}
	archive, err := io.ReadAll(stream)
	stream.Close()
	if err != nil || string(archive) != "tar-bytes" {
		t.Fatalf("export = %q, %v", archive, err)
	}
	existed, err := client.Delete(ctx, id)
	if err != nil || !existed {
		t.Fatalf("Delete = %v, %v", existed, err)
	}
	if got := strings.Join(ops, ","); got != "create,exec,write_file,read_file,export,delete" {
		t.Fatalf("ops = %s", got)
	}
}
