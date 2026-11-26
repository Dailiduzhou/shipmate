package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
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
	cmd    *exec.Cmd
	stdout *lockedBuffer
	stderr *lockedBuffer
	addr   string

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
