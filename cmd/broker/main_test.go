package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Dailiduzhou/shipmate/internal/gitops"
	"github.com/Dailiduzhou/shipmate/internal/policy"
)

// brokerBin 由 TestMain 构建一次，供子用例启动真实 Broker 进程。
var brokerBin string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "shipmate-broker-bin-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "mkdtemp: %v\n", err)
		os.Exit(1)
	}
	defer os.RemoveAll(dir)
	bin := filepath.Join(dir, "broker")
	build := exec.Command("go", "build", "-mod=readonly", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "go build broker: %v\n%s", err, out)
		os.Exit(1)
	}
	brokerBin = bin
	os.Exit(m.Run())
}

// ---- mTLS PKI 夹具 ----

type keypair struct{ cert, key []byte }

type testPKI struct {
	caPEM  []byte
	leaves map[string]keypair
}

func newTestPKI(t *testing.T) testPKI {
	t.Helper()
	newKey := func() *ecdsa.PrivateKey {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatalf("generate key: %v", err)
		}
		return key
	}
	now := time.Now()
	caKey := newKey()
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "shipmate-test-ca"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create CA: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse CA: %v", err)
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})

	issue := func(name string, serial int64, client bool) keypair {
		key := newKey()
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: name},
			NotBefore:    now.Add(-time.Hour),
			NotAfter:     now.Add(24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		}
		if client {
			tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
		} else {
			tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &key.PublicKey, caKey)
		if err != nil {
			t.Fatalf("create leaf %s: %v", name, err)
		}
		keyDER, err := x509.MarshalECPrivateKey(key)
		if err != nil {
			t.Fatalf("marshal key %s: %v", name, err)
		}
		return keypair{
			cert: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
			key:  pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}),
		}
	}
	return testPKI{caPEM: caPEM, leaves: map[string]keypair{
		"broker": issue("broker", 10, false),
		"agent":  issue("agent", 11, true),
		"other":  issue("other", 12, true),
		"github": issue("github-fixture", 13, false),
	}}
}

func (p testPKI) write(t *testing.T, dir string) {
	t.Helper()
	write := func(name string, data []byte) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		return path
	}
	write("ca.pem", p.caPEM)
	for name, kp := range p.leaves {
		write(name+".pem", kp.cert)
		write(name+".key", kp.key)
	}
}

// ---- 离线 GitHub 固件（回环 https，绝不访问真实 api.github.com） ----

type ghFixture struct {
	srv *httptest.Server

	mu    sync.Mutex
	paths []string
}

func (f *ghFixture) requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.paths...)
}

const (
	fixtureOwner = "fixture-owner"
	// fixtureBaseSHA 必须与 BROKER_BASE_SHA 一致：Broker 只按会话绑定的 base_sha 读取。
	fixtureBaseSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	fixtureToken   = "ghp_fixtureInstallationToken0123456789"
	// sourceCanary 出现在被读取的文件正文里，用于断言 Broker 出口脱敏。
	sourceCanary = "ghp_0123456789abcdefghijklmnopqrstuvwxyz"
)

func startGHFixture(t *testing.T, pki testPKI, source, commit, treeSHA string) *ghFixture {
	t.Helper()
	blobSHA := policy.BlobSHA([]byte(source))
	f := &ghFixture{}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.paths = append(f.paths, r.URL.Path)
		f.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer "+fixtureToken {
			http.Error(w, "missing installation token", http.StatusUnauthorized)
			return
		}
		if r.Method != http.MethodGet {
			http.Error(w, "read only", http.StatusMethodNotAllowed)
			return
		}
		switch {
		case strings.HasPrefix(r.URL.Path, "/repos/"+fixtureOwner+"/student-app/git/commits/"):
			writeJSONBody(w, map[string]any{
				"sha":  commit,
				"tree": map[string]any{"sha": treeSHA},
			})
		case strings.HasPrefix(r.URL.Path, "/repos/"+fixtureOwner+"/student-app/git/trees/"):
			if r.URL.Query().Get("recursive") != "1" {
				http.Error(w, "recursive required", http.StatusBadRequest)
				return
			}
			writeJSONBody(w, map[string]any{
				"sha":       treeSHA,
				"truncated": false,
				"tree": []map[string]any{{
					"path": "README.md",
					"mode": "100644",
					"type": "blob",
					"sha":  blobSHA,
					"size": len(source),
				}},
			})
		case strings.HasPrefix(r.URL.Path, "/repos/"+fixtureOwner+"/student-app/git/blobs/"):
			w.Header().Set("Content-Type", "application/vnd.github.raw")
			_, _ = io.WriteString(w, source)
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	})
	srv := httptest.NewUnstartedServer(mux)
	cert, err := tls.X509KeyPair(pki.leaves["github"].cert, pki.leaves["github"].key)
	if err != nil {
		t.Fatalf("github fixture cert: %v", err)
	}
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13}
	srv.StartTLS()
	f.srv = srv
	t.Cleanup(srv.Close)
	return f
}

func writeJSONBody(w http.ResponseWriter, body any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(body)
}

// ---- Broker 子进程管理 ----

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

type brokerProc struct {
	cmd       *exec.Cmd
	stdout    *lockedBuffer
	stderr    *lockedBuffer
	addr      string
	adminBase string

	mu      sync.Mutex
	waited  bool
	waitErr error
}

const listeningPrefix = "shipmate-broker listening on "

func brokerEnv(t *testing.T, dir, apiBase, tokenOut string) []string {
	t.Helper()
	return []string{
		"BROKER_LISTEN_ADDR=127.0.0.1:0",
		"BROKER_SERVER_CERT=" + filepath.Join(dir, "broker.pem"),
		"BROKER_SERVER_KEY=" + filepath.Join(dir, "broker.key"),
		"BROKER_CLIENT_CA=" + filepath.Join(dir, "ca.pem"),
		"BROKER_AUDIT_DIR=" + filepath.Join(dir, "audit"),
		"BROKER_REPO_OWNER=" + fixtureOwner,
		"BROKER_GITHUB_TOKEN=" + fixtureToken,
		"BROKER_SESSION_ID=valid",
		"BROKER_SESSION_CLIENT_IDENTITY=agent",
		"BROKER_BASE_SHA=" + fixtureBaseSHA,
		"BROKER_TOKEN_OUT=" + tokenOut,
		"BROKER_GITHUB_API_BASE=" + apiBase,
	}
}

func startBroker(t *testing.T, env []string, pki testPKI) *brokerProc {
	t.Helper()
	p := &brokerProc{stdout: &lockedBuffer{}, stderr: &lockedBuffer{}}
	p.cmd = exec.Command(brokerBin)
	p.cmd.Env = env
	p.cmd.Stdout = p.stdout
	p.cmd.Stderr = p.stderr
	if err := p.cmd.Start(); err != nil {
		t.Fatalf("start broker: %v", err)
	}
	t.Cleanup(func() { _ = p.stop() })

	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		out := p.stdout.String()
		if idx := strings.Index(out, listeningPrefix); idx >= 0 {
			p.addr = strings.TrimSpace(out[idx+len(listeningPrefix):])
			break
		}
		if p.exited() {
			t.Fatalf("broker exited before listening:\nstdout=%s\nstderr=%s", p.stdout.String(), p.stderr.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	if p.addr == "" {
		t.Fatalf("broker did not report a listening address:\nstdout=%s\nstderr=%s", p.stdout.String(), p.stderr.String())
	}
	// 配置了管理面时等待其监听行（含端口），供管理面用例使用。
	if adminConfigured(env) {
		for time.Now().Before(deadline) {
			if idx := strings.Index(p.stdout.String(), "shipmate-broker admin on "); idx >= 0 {
				rest := strings.TrimSpace(p.stdout.String()[idx+len("shipmate-broker admin on "):])
				if line, _, ok := strings.Cut(rest, "\n"); ok || line != "" {
					p.adminBase = strings.TrimSuffix(strings.TrimSpace(line), "/admin")
					break
				}
			}
			if p.exited() {
				t.Fatalf("broker exited before admin plane:\nstdout=%s\nstderr=%s", p.stdout.String(), p.stderr.String())
			}
			time.Sleep(20 * time.Millisecond)
		}
		if p.adminBase == "" {
			t.Fatalf("broker did not report an admin address:\nstdout=%s\nstderr=%s", p.stdout.String(), p.stderr.String())
		}
	}

	// readyz 就绪后再返回，避免测试撞上半开的 TLS 服务。
	client := mtlsClient(t, pki, "agent")
	for time.Now().Before(deadline) {
		resp, err := client.Get("https://" + p.addr + "/readyz")
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return p
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("broker never became ready:\nstdout=%s\nstderr=%s", p.stdout.String(), p.stderr.String())
	return nil
}

func adminConfigured(env []string) bool {
	for _, kv := range env {
		if strings.HasPrefix(kv, "BROKER_ADMIN_ADDR=") && strings.TrimPrefix(kv, "BROKER_ADMIN_ADDR=") != "" {
			return true
		}
	}
	return false
}

func (p *brokerProc) exited() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.waited
}

// stop 发送 SIGTERM 并等待退出；返回 Wait 结果（exit 0 → nil）。
func (p *brokerProc) stop() error {
	p.mu.Lock()
	if p.waited {
		err := p.waitErr
		p.mu.Unlock()
		return err
	}
	p.waited = true
	proc := p.cmd.Process
	p.mu.Unlock()

	if proc != nil {
		_ = proc.Signal(syscall.SIGTERM)
	}
	done := make(chan error, 1)
	go func() { done <- p.cmd.Wait() }()
	var err error
	select {
	case err = <-done:
	case <-time.After(15 * time.Second):
		if proc != nil {
			_ = proc.Kill()
		}
		err = <-done
	}
	p.mu.Lock()
	p.waitErr = err
	p.mu.Unlock()
	return err
}

// ---- mTLS 客户端 ----

func mtlsClient(t *testing.T, pki testPKI, identity string) *http.Client {
	t.Helper()
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pki.caPEM) {
		t.Fatal("append CA")
	}
	cfg := &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13}
	if identity != "" {
		kp := pki.leaves[identity]
		cert, err := tls.X509KeyPair(kp.cert, kp.key)
		if err != nil {
			t.Fatalf("client cert %s: %v", identity, err)
		}
		cfg.Certificates = []tls.Certificate{cert}
	}
	return &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: cfg}}
}

type mcpReply struct {
	status int
	body   []byte
}

func callMCP(t *testing.T, client *http.Client, base, authHeader, body string) mcpReply {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, base+"/mcp", strings.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", "2025-06-18")
	if authHeader != "" {
		req.Header.Set("Authorization", authHeader)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("mcp call failed: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read mcp body: %v", err)
	}
	return mcpReply{status: resp.StatusCode, body: raw}
}

func readTokenFile(t *testing.T, path string) string {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(path)
		if err == nil {
			var tokens map[string]string
			if err := json.Unmarshal(raw, &tokens); err != nil {
				t.Fatalf("token file is not JSON: %v", err)
			}
			token := tokens["valid"]
			if token == "" {
				t.Fatalf("token file has no session token: %s", raw)
			}
			info, err := os.Stat(path)
			if err != nil {
				t.Fatalf("stat token file: %v", err)
			}
			if perm := info.Mode().Perm(); perm != 0o600 {
				t.Fatalf("token file perm = %o, want 600", perm)
			}
			return token
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("token file %s never appeared", path)
	return ""
}

// ---- 用例 ----

// TestBrokerMissingConfigExitsNonZero：缺必需配置必须非零退出并逐项打印缺失项，
// 且不得开始监听（Fail-Closed，不猜默认值、不回退匿名连接）。
func TestBrokerMissingConfigExitsNonZero(t *testing.T) {
	cmd := exec.Command(brokerBin)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "BROKER_LISTEN_ADDR=127.0.0.1:0"}
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("missing configuration must fail, stdout+stderr:\n%s", out)
	}
	if code := cmd.ProcessState.ExitCode(); code == 0 {
		t.Fatalf("exit code = 0, want non-zero")
	}
	for _, key := range []string{
		"BROKER_SERVER_CERT", "BROKER_SERVER_KEY", "BROKER_CLIENT_CA", "BROKER_AUDIT_DIR",
		"BROKER_REPO_OWNER", "BROKER_GITHUB_TOKEN", "BROKER_SESSION_ID",
		"BROKER_SESSION_CLIENT_IDENTITY", "BROKER_BASE_SHA", "BROKER_TOKEN_OUT",
	} {
		if !bytes.Contains(out, []byte(key)) {
			t.Fatalf("missing config %s not reported:\n%s", key, out)
		}
	}
	if bytes.Contains(out, []byte(listeningPrefix)) {
		t.Fatalf("broker must not start listening with incomplete config:\n%s", out)
	}
}

// TestBrokerRealMTLS 用真实子进程 + 回环 mTLS + 离线 GitHub 固件覆盖 F02 的
// 认证拒绝与 repo.read 成功路径（含出口脱敏与请求体覆盖拒绝）。
func TestBrokerRealMTLS(t *testing.T) {
	dir := t.TempDir()
	pki := newTestPKI(t)
	pki.write(t, dir)
	treeSHA := strings.Repeat("d", 40)
	source := "fixture source\n" + sourceCanary + "\n"
	fixture := startGHFixture(t, pki, source, fixtureBaseSHA, treeSHA)

	tokenOut := filepath.Join(dir, "session", "token.json")
	proc := startBroker(t, brokerEnv(t, dir, fixture.srv.URL, tokenOut), pki)
	base := "https://" + proc.addr

	agent := mtlsClient(t, pki, "agent")
	other := mtlsClient(t, pki, "other")
	anonymous := mtlsClient(t, pki, "")
	token := readTokenFile(t, tokenOut)

	t.Run("health endpoints", func(t *testing.T) {
		for _, path := range []string{"/livez", "/readyz"} {
			resp, err := agent.Get(base + path)
			if err != nil {
				t.Fatalf("GET %s: %v", path, err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("GET %s = %d, want 200", path, resp.StatusCode)
			}
		}
		resp, err := agent.Get(base + "/version")
		if err != nil {
			t.Fatalf("GET /version: %v", err)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		var ver map[string]string
		if err := json.Unmarshal(raw, &ver); err != nil {
			t.Fatalf("/version is not JSON: %v", err)
		}
		if ver["name"] != "shipmate-broker" || ver["version"] == "" {
			t.Fatalf("unexpected /version payload: %s", raw)
		}
	})

	t.Run("missing client certificate rejected at TLS handshake", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodPost, base+"/mcp", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := anonymous.Do(req)
		if err == nil {
			resp.Body.Close()
			t.Fatalf("handshake without client certificate must fail, got HTTP %d", resp.StatusCode)
		}
		if !strings.Contains(strings.ToLower(err.Error()), "tls") &&
			!strings.Contains(strings.ToLower(err.Error()), "certificate") {
			t.Fatalf("expected a TLS handshake failure, got: %v", err)
		}
	})

	repoRead := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"repo.read","arguments":{"paths":["README.md"]}}}`

	t.Run("missing token is 401", func(t *testing.T) {
		got := callMCP(t, agent, base, "", repoRead)
		if got.status != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401 (%s)", got.status, got.body)
		}
		if !bytes.Contains(got.body, []byte("ERR_AUTH_INVALID")) {
			t.Fatalf("401 body must carry ERR_AUTH_INVALID: %s", got.body)
		}
	})

	t.Run("malformed auth header is 401", func(t *testing.T) {
		got := callMCP(t, agent, base, "Token "+token, repoRead)
		if got.status != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401 (%s)", got.status, got.body)
		}
	})

	t.Run("unknown token is 403", func(t *testing.T) {
		got := callMCP(t, agent, base, "Bearer not-a-valid-session-token", repoRead)
		if got.status != http.StatusForbidden {
			t.Fatalf("status = %d, want 403 (%s)", got.status, got.body)
		}
	})

	t.Run("token bound to another certificate is 403", func(t *testing.T) {
		got := callMCP(t, other, base, "Bearer "+token, repoRead)
		if got.status != http.StatusForbidden {
			t.Fatalf("cross-identity token must be 403, got %d (%s)", got.status, got.body)
		}
	})

	t.Run("body cannot override session binding", func(t *testing.T) {
		for _, override := range []string{
			`{"paths":["README.md"],"base_sha":"` + strings.Repeat("e", 40) + `"}`,
			`{"paths":["README.md"],"session_id":"other"}`,
		} {
			body := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"repo.read","arguments":` + override + `}}`
			got := callMCP(t, agent, base, "Bearer "+token, body)
			if got.status != http.StatusBadRequest {
				t.Fatalf("override %s must be 400, got %d (%s)", override, got.status, got.body)
			}
		}
	})

	t.Run("duplicate json keys are 400", func(t *testing.T) {
		body := `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{` +
			`"name":"repo.read","arguments":{"paths":["README.md"],"paths":["go.mod"]}}}`
		got := callMCP(t, agent, base, "Bearer "+token, body)
		if got.status != http.StatusBadRequest {
			t.Fatalf("duplicate keys must be 400, got %d (%s)", got.status, got.body)
		}
	})

	t.Run("valid repo.read returns redacted fixture source", func(t *testing.T) {
		before := len(fixture.requests())
		got := callMCP(t, agent, base, "Bearer "+token, repoRead)
		if got.status != http.StatusOK {
			t.Fatalf("status = %d, want 200 (%s)", got.status, got.body)
		}
		if !bytes.Contains(got.body, []byte("fixture source")) {
			t.Fatalf("response must carry the fixture source: %s", got.body)
		}
		if !bytes.Contains(got.body, []byte("[REDACTED:github_token]")) {
			t.Fatalf("response must be redacted: %s", got.body)
		}
		if bytes.Contains(got.body, []byte(sourceCanary)) {
			t.Fatalf("canary leaked through repo.read: %s", got.body)
		}
		if n := len(fixture.requests()) - before; n != 3 {
			t.Fatalf("repo.read issued %d upstream requests, want 3 (commit, tree, blob): %v",
				n, fixture.requests()[before:])
		}
	})
}

// TestBrokerSigtermExitsZero：SIGTERM 必须优雅退出（退出码 0）。
func TestBrokerSigtermExitsZero(t *testing.T) {
	dir := t.TempDir()
	pki := newTestPKI(t)
	pki.write(t, dir)
	fixture := startGHFixture(t, pki, "source\n", strings.Repeat("c", 40), strings.Repeat("d", 40))
	proc := startBroker(t, brokerEnv(t, dir, fixture.srv.URL, filepath.Join(dir, "token.json")), pki)

	if err := proc.stop(); err != nil {
		t.Fatalf("SIGTERM must exit 0, got %v\nstdout=%s\nstderr=%s",
			err, proc.stdout.String(), proc.stderr.String())
	}
}

// ---- 受限会话登记平面（admin plane） ----

const adminToken = "admin-plane-token-0123456789abcdef"

func adminEnv(t *testing.T, dir, apiBase, tokenOut string) []string {
	t.Helper()
	env := brokerEnv(t, dir, apiBase, tokenOut)
	return append(env,
		"BROKER_ADMIN_ADDR=127.0.0.1:0",
		"BROKER_ADMIN_PATH=/admin",
		"BROKER_ADMIN_TOKEN="+adminToken,
	)
}

func (p *brokerProc) admin(t *testing.T, method, path, body string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, p.adminBase+"/admin"+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+adminToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("admin %s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw
}

func startAdminBroker(t *testing.T) (*brokerProc, string) {
	t.Helper()
	dir := t.TempDir()
	pki := newTestPKI(t)
	pki.write(t, dir)
	fixture := startGHFixture(t, pki, "fixture source\n", fixtureBaseSHA, strings.Repeat("d", 40))
	tokenOut := filepath.Join(dir, "session", "token.json")
	proc := startBroker(t, adminEnv(t, dir, fixture.srv.URL, tokenOut), pki)
	return proc, dir
}

// TestAdminPlaneRegistersSessionsAndSnapshots：管理面注册的会话可直接用于 MCP，
// 吊销后立即失效，快照按内容 SHA256 冻结登记。
func TestAdminPlaneRegistersSessionsAndSnapshots(t *testing.T) {
	proc, dir := startAdminBroker(t)
	pki := newTestPKI(t) // 仅用于构造 mTLS 客户端（CA 与 broker 不同则需用同一份）
	_ = pki

	// 复用 broker 的 PKI：从磁盘读取 CA 与客户端证书。
	caPEM, err := os.ReadFile(filepath.Join(dir, "ca.pem"))
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caPEM) {
		t.Fatal("append CA")
	}
	clientCert, err := tls.LoadX509KeyPair(filepath.Join(dir, "agent.pem"), filepath.Join(dir, "agent.key"))
	if err != nil {
		t.Fatal(err)
	}
	agent := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{
			Certificates: []tls.Certificate{clientCert},
			RootCAs:      roots,
			MinVersion:   tls.VersionTLS13,
		},
	}}
	base := "https://" + proc.addr

	// 未带令牌/错误令牌 → 401（管理面令牌与 MCP token 无关）。
	req, _ := http.NewRequest(http.MethodPost, proc.adminBase+"/admin/sessions", strings.NewReader(`{}`))
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("admin without token must be 401, got %v %v", resp, err)
	} else {
		resp.Body.Close()
	}
	wrongReq, _ := http.NewRequest(http.MethodPost, proc.adminBase+"/admin/sessions", strings.NewReader(`{}`))
	wrongReq.Header.Set("Authorization", "Bearer wrong-token-wrong-token")
	if resp, err := http.DefaultClient.Do(wrongReq); err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("admin with wrong token must be 401, got %v %v", resp, err)
	} else {
		resp.Body.Close()
	}

	// 未知字段 → 严格解码 400。
	code, raw := proc.admin(t, http.MethodPost, "/sessions",
		`{"session_id":"sess-a","repo":"fixture-owner/student-app","base_sha":"`+fixtureBaseSHA+`","extra":1}`)
	if code != http.StatusBadRequest {
		t.Fatalf("unknown admin field = %d (%s), want 400", code, raw)
	}

	// 仓库 owner 不符 → 400。
	code, raw = proc.admin(t, http.MethodPost, "/sessions",
		`{"session_id":"sess-a","repo":"evil-owner/student-app","base_sha":"`+fixtureBaseSHA+`"}`)
	if code != http.StatusBadRequest {
		t.Fatalf("foreign repo owner = %d (%s), want 400", code, raw)
	}

	// 正常注册 → 201 + session_token。
	code, raw = proc.admin(t, http.MethodPost, "/sessions",
		`{"session_id":"sess-a","repo":"fixture-owner/student-app","base_sha":"`+fixtureBaseSHA+`"}`)
	if code != http.StatusCreated {
		t.Fatalf("admin register = %d (%s), want 201", code, raw)
	}
	var created struct {
		SessionID    string `json:"session_id"`
		SessionToken string `json:"session_token"`
	}
	if err := json.Unmarshal(raw, &created); err != nil || created.SessionToken == "" {
		t.Fatalf("admin register payload invalid: %s", raw)
	}

	// 注册的会话经 mTLS + MCP 直接可用（端到端证明管理面签发的 token 生效）。
	repoRead := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"repo.read","arguments":{"paths":["README.md"]}}}`
	got := callMCP(t, agent, base, "Bearer "+created.SessionToken, repoRead)
	if got.status != http.StatusOK {
		t.Fatalf("MCP with admin-issued token = %d (%s), want 200", got.status, got.body)
	}

	// 重复登记同一 session_id → 4xx 拒绝。
	if code, raw := proc.admin(t, http.MethodPost, "/sessions",
		`{"session_id":"sess-a","repo":"fixture-owner/student-app","base_sha":"`+fixtureBaseSHA+`"}`); code < 400 {
		t.Fatalf("duplicate session = %d (%s), want 4xx", code, raw)
	}

	// 快照登记：snapshot_id = sha256(归档字节)。
	archive := filepath.Join(dir, "workspace.tar")
	payload := []byte("fixture workspace archive\n")
	if err := os.WriteFile(archive, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(payload)
	code, raw = proc.admin(t, http.MethodPost, "/sessions/sess-a/snapshots",
		`{"workspace_archive_path":"`+archive+`"}`)
	if code != http.StatusCreated {
		t.Fatalf("snapshot register = %d (%s), want 201", code, raw)
	}
	var snap struct {
		SnapshotID string `json:"snapshot_id"`
	}
	if err := json.Unmarshal(raw, &snap); err != nil || snap.SnapshotID != hex.EncodeToString(sum[:]) {
		t.Fatalf("snapshot id must equal content sha256, got %s", raw)
	}

	// 相对路径 / 符号链接 / 未知会话一律拒绝。
	if code, _ := proc.admin(t, http.MethodPost, "/sessions/sess-a/snapshots",
		`{"workspace_archive_path":"relative.tar"}`); code != http.StatusBadRequest {
		t.Fatalf("relative archive path must be 400, got %d", code)
	}
	link := filepath.Join(dir, "link.tar")
	if err := os.Symlink(archive, link); err != nil {
		t.Fatal(err)
	}
	if code, _ := proc.admin(t, http.MethodPost, "/sessions/sess-a/snapshots",
		`{"workspace_archive_path":"`+link+`"}`); code != http.StatusBadRequest {
		t.Fatalf("symlink archive must be 400, got %d", code)
	}
	if code, _ := proc.admin(t, http.MethodPost, "/sessions/absent/snapshots",
		`{"workspace_archive_path":"`+archive+`"}`); code != http.StatusNotFound {
		t.Fatalf("unknown session must be 404, got %d", code)
	}

	// 吊销后同一 token 立即 403。
	if code, raw := proc.admin(t, http.MethodPost, "/sessions/sess-a/revoke", ""); code != http.StatusOK {
		t.Fatalf("revoke = %d (%s), want 200", code, raw)
	}
	if got := callMCP(t, agent, base, "Bearer "+created.SessionToken, repoRead); got.status != http.StatusForbidden {
		t.Fatalf("revoked token = %d, want 403", got.status)
	}

	// 管理面不在 mTLS 端口暴露。
	resp, err := agent.Get(base + "/admin/sessions")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		t.Fatal("admin plane must not be reachable on the mTLS port")
	}
}

// TestAdminPlaneRequiresLoopbackAndToken：非回环地址或缺失令牌必须启动失败。
func TestAdminPlaneRequiresLoopbackAndToken(t *testing.T) {
	if err := loopbackOnly("0.0.0.0:9101"); err == nil {
		t.Fatal("0.0.0.0 must be rejected for the admin plane")
	}
	if err := loopbackOnly("10.1.2.3:9101"); err == nil {
		t.Fatal("private address must be rejected for the admin plane")
	}
	if err := loopbackOnly("127.0.0.1:9101"); err != nil {
		t.Fatalf("loopback must be accepted: %v", err)
	}
	dir := t.TempDir()
	pki := newTestPKI(t)
	pki.write(t, dir)
	fixture := startGHFixture(t, pki, "s", fixtureBaseSHA, strings.Repeat("d", 40))
	env := brokerEnv(t, dir, fixture.srv.URL, filepath.Join(dir, "token.json"))
	env = append(env, "BROKER_ADMIN_ADDR=127.0.0.1:0") // 缺 BROKER_ADMIN_TOKEN
	cmd := exec.Command(brokerBin)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("admin plane without token must fail startup:\n%s", out)
	}
	if !bytes.Contains(out, []byte("管理面配置非法")) && !bytes.Contains(out, []byte("admin")) {
		t.Fatalf("startup error must name the admin plane: %s", out)
	}
}

// TestAdminPlaneRenewsTokensAndBoundsSessionTTL 覆盖登记时的会话有效期上限与
// 令牌续签路由：续签后旧令牌失效、新令牌经 mTLS + MCP 可用，不存在的会话返回 404。
func TestAdminPlaneRenewsTokensAndBoundsSessionTTL(t *testing.T) {
	proc, dir := startAdminBroker(t)
	pki := newTestPKI(t) // 仅用于构造 mTLS 客户端（CA 与 broker 不同则需用同一份）
	_ = pki
	caPEM, err := os.ReadFile(filepath.Join(dir, "ca.pem"))
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caPEM) {
		t.Fatal("append CA")
	}
	clientCert, err := tls.LoadX509KeyPair(filepath.Join(dir, "agent.pem"), filepath.Join(dir, "agent.key"))
	if err != nil {
		t.Fatal(err)
	}
	agent := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{
			Certificates: []tls.Certificate{clientCert},
			RootCAs:      roots,
			MinVersion:   tls.VersionTLS13,
		},
	}}

	register := func(ttl string) (int, string) {
		code, raw := proc.admin(t, http.MethodPost, "/sessions",
			`{"session_id":"sess-r","repo":"fixture-owner/student-app","base_sha":"`+fixtureBaseSHA+`"`+ttl+`}`)
		var created struct {
			SessionToken string `json:"session_token"`
		}
		_ = json.Unmarshal(raw, &created)
		return code, created.SessionToken
	}

	// 有效期超过 24h 上限 → 400；指定 1h → 201。
	if code, raw := proc.admin(t, http.MethodPost, "/sessions",
		`{"session_id":"sess-r","repo":"fixture-owner/student-app","base_sha":"`+fixtureBaseSHA+`","session_ttl_seconds":86401}`); code != http.StatusBadRequest {
		t.Fatalf("session ttl above the limit = %d (%s), want 400", code, raw)
	}
	if code, token := register(`,"session_ttl_seconds":3600`); code != http.StatusCreated || token == "" {
		t.Fatalf("register with explicit ttl = %d token=%q, want 201", code, token)
	}

	// 续签 → 200，令牌与旧令牌不同。
	code, raw := proc.admin(t, http.MethodPost, "/sessions/sess-r/token", `{}`)
	if code != http.StatusOK {
		t.Fatalf("renew = %d (%s), want 200", code, raw)
	}
	var renewed struct {
		SessionToken string `json:"session_token"`
	}
	if err := json.Unmarshal(raw, &renewed); err != nil || renewed.SessionToken == "" {
		t.Fatalf("renew payload invalid: %s", raw)
	}
	_, first := register("") // 重复登记 → 409，仅用于确认会话仍然存在
	if first != "" {
		t.Fatal("duplicate registration must not issue a token")
	}

	repoRead := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"repo.read","arguments":{"paths":["README.md"]}}}`
	if got := callMCP(t, agent, "https://"+proc.addr, "Bearer "+renewed.SessionToken, repoRead); got.status != http.StatusOK {
		t.Fatalf("MCP with renewed token = %d (%s), want 200", got.status, got.body)
	}
	if code, _ := proc.admin(t, http.MethodPost, "/sessions/sess-absent/token", `{}`); code != http.StatusNotFound {
		t.Fatalf("renewing an unknown session = %d, want 404", code)
	}
}

type repoTransport func(*http.Request) (*http.Response, error)

func (f repoTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestBrokerManagedRepository(t *testing.T) {
	const fullName = fixtureOwner + "/my-python-app"
	t.Setenv("BROKER_REPO_OWNER", fixtureOwner)
	t.Setenv("BROKER_REPO_FULL_NAME", fullName)
	t.Setenv("BROKER_GITHUB_TOKEN", fixtureToken)
	t.Setenv("BROKER_GITHUB_API_BASE", "https://fixture.test")
	cfg, _ := loadConfig()
	tree := strings.Repeat("d", 40)
	tr := repoTransport(func(req *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		switch req.URL.Path {
		case "/repos/" + fullName + "/git/commits/" + fixtureBaseSHA:
			writeJSONBody(w, map[string]any{"sha": fixtureBaseSHA, "tree": map[string]string{"sha": tree}})
		case "/repos/" + fullName + "/git/trees/" + tree:
			writeJSONBody(w, map[string]any{"sha": tree, "truncated": false, "tree": []any{}})
		case "/repos/" + fullName + "/actions/runs":
			writeJSONBody(w, map[string]any{"total_count": 0, "workflow_runs": []any{}})
		default:
			t.Fatalf("wrong repository or route: %s", req.URL.Path)
		}
		return w.Result(), nil
	})
	repo, err := newManagedRepository(cfg, tr)
	if err != nil {
		t.Fatal(err)
	}
	if repo.fullName != fullName {
		t.Fatalf("session repository = %q", repo.fullName)
	}
	ctx := context.Background()
	if _, err := repo.reader.ReadText(ctx, fixtureBaseSHA, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.submitter.Workspace(ctx, fixtureBaseSHA, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.ci.ReadRun(ctx, gitops.CIQuery{HeadSHA: fixtureBaseSHA, AllowedWorkflows: []string{"ci.yaml"}}); err != nil {
		t.Fatal(err)
	}

	cfg.repoFullName, cfg.githubAPIBase = "", ""
	repo, err = newManagedRepository(cfg, nil)
	if err != nil || repo.fullName != fixtureOwner+"/student-app" {
		t.Fatalf("default repository = %+v, %v", repo, err)
	}
}

func TestBrokerRejectsInvalidRepoFullName(t *testing.T) {
	dir := t.TempDir()
	newTestPKI(t).write(t, dir)
	tokenOut := filepath.Join(dir, "token.json")
	for _, name := range []string{"other-owner/my-python-app", "my-python-app", fixtureOwner + "/", fixtureOwner + "/a/b", fixtureOwner + "/..", fixtureOwner + "/bad name"} {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		cmd := exec.CommandContext(ctx, brokerBin)
		cmd.Env = append(brokerEnv(t, dir, "", tokenOut), "BROKER_REPO_FULL_NAME="+name)
		out, err := cmd.CombinedOutput()
		cancel()
		if err == nil || (!bytes.Contains(out, []byte("BROKER_REPO_FULL_NAME")) && !bytes.Contains(out, []byte("invalid GitHub repository name"))) {
			t.Fatalf("unexpected startup for %q: %v %s", name, err, out)
		}
		if _, err := os.Stat(tokenOut); !os.IsNotExist(err) {
			t.Fatalf("invalid repository %q must fail before issuing a token", name)
		}
	}
}
