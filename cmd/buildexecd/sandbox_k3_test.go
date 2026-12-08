package main

// sandbox_k3_test.go — K3 判据：远程物化（RemoteMaterializer）与 file 路由。
//
// 假 KCI 控制面以内存文件表承担 create/file/exec/export/delete 五个端点；
// buildexecd 以真实 unix socket 启动，请求经 main_test.go 的 harness.do 发送。

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Dailiduzhou/shipmate/internal/builder"
	"github.com/Dailiduzhou/shipmate/internal/sandbox"
)

// ---- 假 KCI 控制面（互斥锁保护内存文件表与注入状态） ----

type k3CreateBody struct {
	Template    string `json:"template"`
	SessionID   string `json:"session_id"`
	TTLSeconds  int64  `json:"ttl_seconds"`
	NetworkMode string `json:"network_mode"`
}

type k3FakePlane struct {
	srv *httptest.Server

	mu        sync.Mutex
	nextID    int
	files     map[string]map[string][]byte // kci id → rel path → content
	creates   []k3CreateBody
	deletes   []string
	puts      int // PUT 请求总数（含被注入失败的请求）
	putFailAt int // 第 N 次 PUT 注入 500；0 表示不注入
}

func newK3FakePlane(t *testing.T) *k3FakePlane {
	t.Helper()
	f := &k3FakePlane{files: map[string]map[string][]byte{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *k3FakePlane) serve(w http.ResponseWriter, r *http.Request) {
	rest, under := strings.CutPrefix(r.URL.Path, "/v1/sandboxes")
	if !under {
		http.NotFound(w, r)
		return
	}
	if rest == "" && r.Method == http.MethodPost {
		body, _ := io.ReadAll(r.Body)
		var create k3CreateBody
		if err := json.Unmarshal(body, &create); err != nil {
			http.Error(w, "bad create body", http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.nextID++
		id := fmt.Sprintf("kci-%d", f.nextID)
		f.creates = append(f.creates, create)
		f.files[id] = map[string][]byte{}
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, fmt.Sprintf(`{"id":%q}`, id))
		return
	}
	parts := strings.Split(strings.TrimPrefix(rest, "/"), "/")
	switch {
	case len(parts) == 2 && parts[1] == "file" && r.Method == http.MethodPut:
		data, _ := io.ReadAll(r.Body)
		rel := r.URL.Query().Get("path")
		f.mu.Lock()
		f.puts++
		fail := f.putFailAt > 0 && f.puts == f.putFailAt
		table, ok := f.files[parts[0]]
		if ok && !fail {
			table[rel] = data
		}
		f.mu.Unlock()
		switch {
		case !ok:
			http.NotFound(w, r)
		case fail:
			http.Error(w, "injected put failure", http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusOK)
		}
	case len(parts) == 2 && parts[1] == "file" && r.Method == http.MethodGet:
		f.mu.Lock()
		data, ok := f.files[parts[0]][r.URL.Query().Get("path")]
		f.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(data)
	case len(parts) == 2 && parts[1] == "exec" && r.Method == http.MethodPost:
		probe := `{"uid":1000,"gid":1000,"interfaces":["lo"],"egress_test":false,"host_files":[],"errors":[]}`
		writeJSON(w, http.StatusOK, map[string]any{
			"exit_code":   0,
			"signal":      "",
			"stdout_b64":  base64.StdEncoding.EncodeToString([]byte(probe)),
			"stderr_b64":  "",
			"truncated":   false,
			"timed_out":   false,
			"duration_ms": 1,
		})
	case len(parts) == 2 && parts[1] == "export" && r.Method == http.MethodPost:
		f.mu.Lock()
		table, ok := f.files[parts[0]]
		names := make([]string, 0, len(table))
		for name := range table {
			names = append(names, name)
		}
		sort.Strings(names)
		contents := make(map[string][]byte, len(names))
		for _, name := range names {
			contents[name] = append([]byte(nil), table[name]...)
		}
		f.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		tw := tar.NewWriter(w)
		for _, name := range names {
			if name == ".sbx-probe" {
				continue
			}
			data := contents[name]
			hdr := &tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(data))}
			if err := tw.WriteHeader(hdr); err != nil {
				return
			}
			if _, err := tw.Write(data); err != nil {
				return
			}
		}
		_ = tw.Close()
	case len(parts) == 1 && r.Method == http.MethodDelete:
		f.mu.Lock()
		f.deletes = append(f.deletes, parts[0])
		delete(f.files, parts[0])
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	default:
		http.NotFound(w, r)
	}
}

func (f *k3FakePlane) snapshot() (creates []k3CreateBody, deletes []string, puts int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]k3CreateBody(nil), f.creates...),
		append([]string(nil), f.deletes...), f.puts
}

func (f *k3FakePlane) putCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.puts
}

func (f *k3FakePlane) setPutFailAt(n int) {
	f.mu.Lock()
	f.putFailAt = n
	f.mu.Unlock()
}

func (f *k3FakePlane) table(id string) map[string][]byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string][]byte, len(f.files[id]))
	for name, data := range f.files[id] {
		out[name] = append([]byte(nil), data...)
	}
	return out
}

func (f *k3FakePlane) workspaceTable(id string) map[string][]byte {
	out := f.table(id)
	delete(out, ".sbx-probe")
	return out
}

// ---- 守护端装配（真实 unix socket + 现有 harness.do） ----

// startKCIHarness 以假控制面装配真实的 kci 后端守护端；tune 在监听前调整
// 平面状态（保证不与请求处理并发写）。
func startKCIHarness(t *testing.T, plane *k3FakePlane, tune ...func(*sandboxPlane)) *harness {
	t.Helper()
	// unix socket 路径受 104 字节限制：用短目录前缀而非 t.TempDir()。
	dir, err := os.MkdirTemp("", "bex-k3-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sessions := filepath.Join(dir, "sessions.json")
	body, err := json.Marshal(map[string]string{
		"sess-1": sessToken1, "sess-2": sessToken2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sessions, body, 0o600); err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(dir, "kci-token")
	if err := os.WriteFile(tokenFile, []byte(kciTokenCanary+"\n"), 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(tokenFile, 0o400); err != nil {
		t.Fatal(err)
	}
	cfg := config{
		socketPath:   filepath.Join(dir, "run", "buildexecd.sock"),
		stateDir:     filepath.Join(dir, "state"),
		auditDir:     filepath.Join(dir, "audit"),
		sessionsFile: sessions,
		presetName:   "test",
		preset: builder.Preset{
			Name: "test", Platform: "linux/amd64",
			PostgresRef:             "postgres:16@sha256:" + strings.Repeat("a", 64),
			AppPort:                 8080,
			ServeArgs:               []string{"/app/app", "serve"},
			MigrateArgs:             []string{"/app/app", "migrate"},
			ConfigYAML:              "db:\n  host: {{PG_HOST}}\n",
			MigrationsSHA256:        strings.Repeat("b", 64),
			MigrationsTargetVersion: 2,
			VersionFields:           []string{"app_id"},
			ReadyTimeout:            time.Second,
			GracePeriod:             time.Second,
		},
		jobDeadline:  time.Minute,
		reapInterval: time.Hour,
		sandbox: sandboxConfig{
			Backend:      "kci",
			RootDir:      filepath.Join(dir, "sandboxes"),
			KCIBaseURL:   plane.srv.URL,
			KCITokenFile: tokenFile,
			KCITemplates: kciTemplateFlag{"default": {"template-a"}},
		},
	}
	srv, err := newServer(cfg, discardLogger())
	if err != nil {
		t.Fatalf("newServer: %v", err)
	}
	for _, fn := range tune {
		fn(srv.sb)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx) }()

	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(cfg.socketPath); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("socket never appeared")
		}
		time.Sleep(10 * time.Millisecond)
	}
	return &harness{
		srv: srv, socket: cfg.socketPath, cancel: cancel, done: done,
		client: &http.Client{Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", cfg.socketPath)
			},
		}, Timeout: 10 * time.Second},
	}
}

// ---- 归档构造辅助 ----

// k3Archive 从 rel→content 映射生成确定性归档（复用生产 WriteDirArchive）。
func k3Archive(t *testing.T, files map[string]string) []byte {
	t.Helper()
	src := t.TempDir()
	for rel, content := range files {
		full := filepath.Join(src, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var buf bytes.Buffer
	if _, err := sandbox.WriteDirArchive(&buf, src, sandbox.DefaultArchiveLimits()); err != nil {
		t.Fatalf("WriteDirArchive: %v", err)
	}
	return buf.Bytes()
}

type k3TarEntry struct {
	name     string
	typeflag byte
	link     string
	body     []byte
}

func k3Tar(t *testing.T, entries []k3TarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		tf := e.typeflag
		if tf == 0 {
			tf = tar.TypeReg
		}
		hdr := &tar.Header{Name: e.name, Typeflag: tf, Mode: 0o644}
		if tf == tar.TypeReg {
			hdr.Size = int64(len(e.body))
		}
		if e.link != "" {
			hdr.Linkname = e.link
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("write tar header %s: %v", e.name, err)
		}
		if tf == tar.TypeReg {
			if _, err := tw.Write(e.body); err != nil {
				t.Fatalf("write tar body %s: %v", e.name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// k3SnapshotID 计算宿主侧对同归档的确定性快照 id：
// ExtractSanitizedArchive → WriteDirArchive → sha256。
func k3SnapshotID(t *testing.T, archive []byte) string {
	t.Helper()
	dir := t.TempDir()
	archivePath := filepath.Join(dir, "a.tar")
	if err := os.WriteFile(archivePath, archive, 0o600); err != nil {
		t.Fatal(err)
	}
	extracted := filepath.Join(dir, "x")
	if _, err := sandbox.ExtractSanitizedArchive(extracted, archivePath, sandbox.DefaultArchiveLimits()); err != nil {
		t.Fatalf("extract archive: %v", err)
	}
	var buf bytes.Buffer
	if _, err := sandbox.WriteDirArchive(&buf, extracted, sandbox.DefaultArchiveLimits()); err != nil {
		t.Fatalf("re-archive: %v", err)
	}
	sum := sha256.Sum256(buf.Bytes())
	return hex.EncodeToString(sum[:])
}

func k3Registry(t *testing.T, p *sandboxPlane) (map[string]string, map[string]sandbox.Instance) {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	owners := make(map[string]string, len(p.owner))
	for id, sessionID := range p.owner {
		owners[id] = sessionID
	}
	instances := make(map[string]sandbox.Instance, len(p.instances))
	for id, inst := range p.instances {
		instances[id] = inst
	}
	return owners, instances
}

func assertK3ObservationClean(t *testing.T, obs sandbox.PolicyObservation, when string) {
	t.Helper()
	if len(obs.Violations) != 0 {
		t.Fatalf("ObservePolicy %s violations = %v, want none", when, obs.Violations)
	}
	if obs.UID != 1000 || obs.GID != 1000 {
		t.Fatalf("ObservePolicy %s uid/gid = %d:%d, want 1000:1000", when, obs.UID, obs.GID)
	}
	if !obs.DockerSocketAbsent {
		t.Fatalf("ObservePolicy %s reports the docker socket visible", when)
	}
}

// 判据 1/6：100 个根级合法文件 → 201；create 契约（template-a / denied /
// ttl>0）、远端逐文件 sha256 对齐、snapshot 与宿主侧确定性快照一致、
// 物化前后两次 ObservePolicy 干净。
func TestKCIMaterialize(t *testing.T) {
	plane := newK3FakePlane(t)
	h := startKCIHarness(t, plane)
	defer h.close(t)

	files := map[string]string{}
	for i := 0; i < 100; i++ {
		files[fmt.Sprintf("f-%03d.txt", i)] = fmt.Sprintf("payload-%03d:%s", i, strings.Repeat("x", i%7+1))
	}
	archiveBytes := k3Archive(t, files)

	code, raw := h.do(t, http.MethodPost, "/v1/sandboxes", sessToken1, bytes.NewReader(archiveBytes))
	if code != http.StatusCreated {
		t.Fatalf("create = %d: %s", code, raw)
	}
	var created map[string]string
	if err := json.Unmarshal(raw, &created); err != nil {
		t.Fatal(err)
	}
	sandboxID := created["sandbox_id"]
	if sandboxID == "" || created["session_id"] != "sess-1" {
		t.Fatalf("create response = %s, want sandbox_id with session sess-1", raw)
	}

	creates, _, _ := plane.snapshot()
	if len(creates) != 1 {
		t.Fatalf("control plane saw %d create requests, want 1", len(creates))
	}
	if creates[0].Template != "template-a" || creates[0].NetworkMode != "denied" || creates[0].TTLSeconds <= 0 {
		t.Fatalf("create body = %+v, want template-a/denied/ttl>0", creates[0])
	}

	remote := plane.workspaceTable(sandboxID)
	if len(remote) != len(files) {
		t.Fatalf("remote files = %d, want %d", len(remote), len(files))
	}
	for rel, content := range files {
		got, ok := remote[rel]
		if !ok {
			t.Fatalf("remote is missing %s", rel)
		}
		if sha256.Sum256(got) != sha256.Sum256([]byte(content)) {
			t.Fatalf("remote %s sha256 mismatch", rel)
		}
	}

	inst, err := h.srv.sb.instance(sandboxID)
	if err != nil {
		t.Fatalf("plane instance: %v", err)
	}
	obsBefore, err := inst.ObservePolicy(context.Background())
	if err != nil {
		t.Fatalf("ObservePolicy before snapshot: %v", err)
	}
	assertK3ObservationClean(t, obsBefore, "before snapshot")

	code, raw = h.do(t, http.MethodPost, "/v1/sandboxes/"+sandboxID+"/snapshot", sessToken1, strings.NewReader("{}"))
	if code != http.StatusCreated {
		t.Fatalf("snapshot = %d: %s", code, raw)
	}
	var snap map[string]string
	if err := json.Unmarshal(raw, &snap); err != nil {
		t.Fatal(err)
	}
	if want := k3SnapshotID(t, archiveBytes); snap["snapshot_id"] != want {
		t.Fatalf("snapshot_id = %s, want deterministic %s", snap["snapshot_id"], want)
	}

	obsAfter, err := inst.ObservePolicy(context.Background())
	if err != nil {
		t.Fatalf("ObservePolicy after snapshot: %v", err)
	}
	assertK3ObservationClean(t, obsAfter, "after snapshot")
}

// 判据 2：symlink / `../` / 字符设备 / gitlink 归档 → 第一次上传前 400，
// 实例已 DELETE，平面 owner/instances 无残留。
func TestSandboxCreateNegative(t *testing.T) {
	legit := k3TarEntry{name: "ok.txt", body: []byte("legit")}
	cases := []struct {
		name    string
		entries []k3TarEntry
	}{
		{"symlink", []k3TarEntry{{name: "link", typeflag: tar.TypeSymlink, link: "/etc/passwd"}, legit}},
		{"path-escape", []k3TarEntry{{name: "../escape.txt", body: []byte("x")}, legit}},
		{"char-device", []k3TarEntry{{name: "dev", typeflag: tar.TypeChar}, legit}},
		{"gitlink", []k3TarEntry{{name: "sub/.git/config", body: []byte("[core]")}, legit}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plane := newK3FakePlane(t)
			h := startKCIHarness(t, plane)
			defer h.close(t)

			code, raw := h.do(t, http.MethodPost, "/v1/sandboxes", sessToken1, bytes.NewReader(k3Tar(t, tc.entries)))
			if code != http.StatusBadRequest {
				t.Fatalf("create with %s = %d (%s), want 400", tc.name, code, raw)
			}
			if !strings.Contains(string(raw), "forbidden entries") {
				t.Fatalf("create with %s detail = %s, want forbidden-entries rejection", tc.name, raw)
			}
			if got := plane.putCount(); got != 1 {
				t.Fatalf("hostile archive must be rejected before source upload, saw %d PUTs", got)
			}
			creates, deletes, _ := plane.snapshot()
			if len(creates) != 1 {
				t.Fatalf("create requests = %d, want 1", len(creates))
			}
			if len(deletes) != 1 || deletes[0] != "kci-1" {
				t.Fatalf("instance DELETE = %v, want [kci-1]", deletes)
			}
			owners, instances := k3Registry(t, h.srv.sb)
			if len(owners) != 0 || len(instances) != 0 {
				t.Fatalf("plane registry not cleaned: owner=%v instances=%d", owners, len(instances))
			}
		})
	}
}

// 判据 3：第 50 个文件上传失败 → 503；实例销毁 + 登记清空；同 session
// 解除注入后重试得到全新实例。
func TestKCIMaterializeUploadFailure(t *testing.T) {
	plane := newK3FakePlane(t)
	h := startKCIHarness(t, plane)
	defer h.close(t)

	files := map[string]string{}
	for i := 0; i < 60; i++ {
		files[fmt.Sprintf("f-%02d.txt", i)] = fmt.Sprintf("body-%02d", i)
	}
	archiveBytes := k3Archive(t, files)

	plane.setPutFailAt(51)
	code, raw := h.do(t, http.MethodPost, "/v1/sandboxes", sessToken1, bytes.NewReader(archiveBytes))
	if code != http.StatusServiceUnavailable {
		t.Fatalf("create with failing upload = %d (%s), want 503", code, raw)
	}
	if !strings.Contains(string(raw), "ERR_SANDBOX_ISOLATION_UNAVAILABLE") {
		t.Fatalf("create failure body = %s, want ERR_SANDBOX_ISOLATION_UNAVAILABLE", raw)
	}
	if got := plane.putCount(); got != 51 {
		t.Fatalf("upload attempts = %d, want 51 (probe plus 50 source files)", got)
	}
	_, deletes, _ := plane.snapshot()
	if len(deletes) != 1 || deletes[0] != "kci-1" {
		t.Fatalf("failed create must destroy the instance, deletes = %v", deletes)
	}
	owners, instances := k3Registry(t, h.srv.sb)
	if len(owners) != 0 || len(instances) != 0 {
		t.Fatalf("failed create left registry residue: owner=%v instances=%d", owners, len(instances))
	}

	plane.setPutFailAt(0)
	code, raw = h.do(t, http.MethodPost, "/v1/sandboxes", sessToken1, bytes.NewReader(archiveBytes))
	if code != http.StatusCreated {
		t.Fatalf("retry create = %d (%s), want 201", code, raw)
	}
	var created map[string]string
	if err := json.Unmarshal(raw, &created); err != nil {
		t.Fatal(err)
	}
	if created["sandbox_id"] == "" || created["sandbox_id"] == "kci-1" {
		t.Fatalf("retry must bind a fresh instance, got %q", created["sandbox_id"])
	}
	if got := len(plane.workspaceTable(created["sandbox_id"])); got != len(files) {
		t.Fatalf("retried upload files = %d, want %d", got, len(files))
	}
}

// 判据 4：预算对齐 —— 直接 MaterializeFrom 超单文件/超总量/超文件数返回
// ErrFileTooLarge（与本地后端同一错误哨兵）；HTTP PUT 超 MaxFileBytes → 413
// ERR_SANDBOX_FILE_TOO_LARGE，且请求在守护端被拦下、假控制面 PUT 计数不增。
func TestKCIMaterializeBudget(t *testing.T) {
	plane := newK3FakePlane(t)
	// 监听前把上传上限压到 8 字节：超限 PUT 由守护端拦截（Fail-Closed，
	// 不触达远端），且与请求处理无并发写。
	h := startKCIHarness(t, plane, func(p *sandboxPlane) {
		p.limits = sandbox.ArchiveLimits{MaxFileBytes: 8, MaxTotalBytes: 1 << 20, MaxFileCount: 100}
	})
	defer h.close(t)

	code, raw := h.do(t, http.MethodPost, "/v1/sandboxes", sessToken1,
		bytes.NewReader(k3Archive(t, map[string]string{"seed.txt": "seed"})))
	if code != http.StatusCreated {
		t.Fatalf("seed create = %d: %s", code, raw)
	}
	var created map[string]string
	if err := json.Unmarshal(raw, &created); err != nil {
		t.Fatal(err)
	}
	id := created["sandbox_id"]
	inst, err := h.srv.sb.instance(id)
	if err != nil {
		t.Fatalf("plane instance: %v", err)
	}
	rm, ok := inst.(sandbox.RemoteMaterializer)
	if !ok {
		t.Fatalf("kci instance must implement RemoteMaterializer, got %T", inst)
	}

	t.Run("single file over cap", func(t *testing.T) {
		limits := sandbox.ArchiveLimits{MaxFileBytes: 16, MaxTotalBytes: 1 << 20, MaxFileCount: 100}
		src := t.TempDir()
		if err := os.WriteFile(filepath.Join(src, "big.bin"), bytes.Repeat([]byte("x"), 17), 0o644); err != nil {
			t.Fatal(err)
		}
		err := rm.MaterializeFrom(context.Background(), src, limits)
		if !errors.Is(err, sandbox.ErrFileTooLarge) {
			t.Fatalf("MaterializeFrom oversize file err = %v, want ErrFileTooLarge", err)
		}
	})

	t.Run("total over cap", func(t *testing.T) {
		limits := sandbox.ArchiveLimits{MaxFileBytes: 64, MaxTotalBytes: 20, MaxFileCount: 100}
		src := t.TempDir()
		for _, name := range []string{"a.bin", "b.bin"} {
			if err := os.WriteFile(filepath.Join(src, name), bytes.Repeat([]byte("y"), 12), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		err := rm.MaterializeFrom(context.Background(), src, limits)
		if !errors.Is(err, sandbox.ErrFileTooLarge) {
			t.Fatalf("MaterializeFrom over total cap err = %v, want ErrFileTooLarge", err)
		}
	})

	t.Run("file count over cap", func(t *testing.T) {
		limits := sandbox.ArchiveLimits{MaxFileBytes: 64, MaxTotalBytes: 1 << 20, MaxFileCount: 1}
		src := t.TempDir()
		for _, name := range []string{"a.txt", "b.txt"} {
			if err := os.WriteFile(filepath.Join(src, name), []byte("z"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		err := rm.MaterializeFrom(context.Background(), src, limits)
		if !errors.Is(err, sandbox.ErrFileTooLarge) {
			t.Fatalf("MaterializeFrom over file count cap err = %v, want ErrFileTooLarge", err)
		}
	})

	t.Run("http put over cap", func(t *testing.T) {
		putsBefore := plane.putCount()
		body := bytes.Repeat([]byte("z"), 9) // plane.limits.MaxFileBytes == 8
		code, raw := h.do(t, http.MethodPut, "/v1/sandboxes/"+id+"/file?path=big.txt", sessToken1, bytes.NewReader(body))
		if code != http.StatusRequestEntityTooLarge {
			t.Fatalf("oversize PUT = %d (%s), want 413", code, raw)
		}
		if !strings.Contains(string(raw), "ERR_SANDBOX_FILE_TOO_LARGE") {
			t.Fatalf("oversize PUT body = %s, want ERR_SANDBOX_FILE_TOO_LARGE", raw)
		}
		if got := plane.putCount(); got != putsBefore {
			t.Fatalf("rejected PUT must not reach the remote backend, puts %d -> %d", putsBefore, got)
		}
	})
}

// 判据 5：file 路由鉴权/越权/非法路径/不存在/正常读写与审计动作
// （只记动作名，路径与内容不入链）。
func TestSandboxFileRoutes(t *testing.T) {
	plane := newK3FakePlane(t)
	h := startKCIHarness(t, plane)
	defer h.close(t)

	const relPath = "canary-notes.txt"
	const initial = "initial-body-canary-5e1d"
	const updated = "updated-body-canary-9a7c"
	code, raw := h.do(t, http.MethodPost, "/v1/sandboxes", sessToken1,
		bytes.NewReader(k3Archive(t, map[string]string{relPath: initial})))
	if code != http.StatusCreated {
		t.Fatalf("create = %d: %s", code, raw)
	}
	var created map[string]string
	if err := json.Unmarshal(raw, &created); err != nil {
		t.Fatal(err)
	}
	id := created["sandbox_id"]
	filePath := "/v1/sandboxes/" + id + "/file?path=" + url.QueryEscape(relPath)

	if code, raw := h.do(t, http.MethodGet, filePath, "", nil); code != http.StatusUnauthorized {
		t.Fatalf("GET without token = %d (%s), want 401", code, raw)
	}
	if code, raw := h.do(t, http.MethodGet, filePath, sessToken2, nil); code != http.StatusForbidden {
		t.Fatalf("cross-session GET = %d (%s), want 403", code, raw)
	}
	if code, raw := h.do(t, http.MethodPut, filePath, sessToken2, strings.NewReader(updated)); code != http.StatusForbidden {
		t.Fatalf("cross-session PUT = %d (%s), want 403", code, raw)
	}

	escapePath := "/v1/sandboxes/" + id + "/file?path=" + url.QueryEscape("../etc/passwd")
	if code, raw := h.do(t, http.MethodGet, escapePath, sessToken1, nil); code != http.StatusBadRequest {
		t.Fatalf("escape GET = %d (%s), want 400", code, raw)
	}
	if code, raw := h.do(t, http.MethodPut, escapePath, sessToken1, strings.NewReader("x")); code != http.StatusBadRequest {
		t.Fatalf("escape PUT = %d (%s), want 400", code, raw)
	}

	missingPath := "/v1/sandboxes/" + id + "/file?path=missing.txt"
	code, raw = h.do(t, http.MethodGet, missingPath, sessToken1, nil)
	if code != http.StatusNotFound || !strings.Contains(string(raw), "ERR_SANDBOX_NOT_FOUND") {
		t.Fatalf("missing file GET = %d (%s), want 404 ERR_SANDBOX_NOT_FOUND", code, raw)
	}

	// 正常 GET：原始字节精确 + 原始字节响应头。
	req, err := http.NewRequest(http.MethodGet, "http://unix"+filePath, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+sessToken1)
	resp, err := h.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || string(body) != initial {
		t.Fatalf("GET = %d (%q), want 200 exact %q", resp.StatusCode, body, initial)
	}
	if got := resp.Header.Get("Content-Type"); got != "application/octet-stream" {
		t.Fatalf("GET Content-Type = %q, want application/octet-stream", got)
	}
	if got := resp.Header.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("GET Cache-Control = %q, want no-store", got)
	}

	// PUT 后 GET 读到新内容。
	code, raw = h.do(t, http.MethodPut, filePath, sessToken1, strings.NewReader(updated))
	if code != http.StatusOK {
		t.Fatalf("PUT = %d (%s), want 200", code, raw)
	}
	var putResp map[string]string
	if err := json.Unmarshal(raw, &putResp); err != nil {
		t.Fatal(err)
	}
	if putResp["sandbox_id"] != id {
		t.Fatalf("PUT response = %s, want sandbox_id %s", raw, id)
	}
	if code, raw := h.do(t, http.MethodGet, filePath, sessToken1, nil); code != http.StatusOK || string(raw) != updated {
		t.Fatalf("GET after PUT = %d (%q), want 200 %q", code, raw, updated)
	}

	// 审计链：两个动作都在链上，且路径/内容字符串零出现。
	chain, err := os.ReadFile(filepath.Join(h.srv.cfg.auditDir, "audit.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{actionSandboxRead, actionSandboxWrite} {
		if !strings.Contains(string(chain), `"action":"`+action+`"`) {
			t.Fatalf("audit chain missing action %s:\n%s", action, chain)
		}
	}
	for _, secret := range []string{relPath, initial, updated} {
		if strings.Contains(string(chain), secret) {
			t.Fatalf("audit chain leaks path/content %q:\n%s", secret, chain)
		}
	}
}
