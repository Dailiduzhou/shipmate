package acceptance

import (
	"bytes"
	"context"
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
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Dailiduzhou/shipmate/cmd/broker/mcp"
	"github.com/Dailiduzhou/shipmate/internal/audit"
	"github.com/Dailiduzhou/shipmate/internal/auth"
)

const f02Canary = "ghp_0123456789abcdefghijklmnopqrstuvwxyz"

type f02Reader struct {
	base  string
	calls atomic.Int32
}

func (f *f02Reader) ReadText(_ context.Context, base string, paths []string) ([][]byte, error) {
	f.calls.Add(1)
	if base != f.base || len(paths) != 1 || paths[0] != "README.md" {
		return nil, fmt.Errorf("reader received an unbound commit or path")
	}
	return [][]byte{[]byte("fixture source\n" + f02Canary + "\n")}, nil
}

type keypair struct{ cert, key []byte }

func f02PKI(t *testing.T) (caPEM []byte, leaves map[string]keypair) {
	t.Helper()
	newKey := func() *ecdsa.PrivateKey {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		return key
	}
	now := time.Now()
	caKey := newKey()
	ca := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "F02 fixture CA"},
		NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	ca, err = x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	caPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	leaves = make(map[string]keypair)
	for i, name := range []string{"broker", "agent", "other"} {
		key := newKey()
		leaf := &x509.Certificate{
			SerialNumber: big.NewInt(int64(i + 2)), Subject: pkix.Name{CommonName: name},
			NotBefore: ca.NotBefore, NotAfter: ca.NotAfter, KeyUsage: x509.KeyUsageDigitalSignature,
			ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		}
		if name == "broker" {
			leaf.IPAddresses = []net.IP{net.IPv4(127, 0, 0, 1)}
			leaf.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
		}
		der, err := x509.CreateCertificate(rand.Reader, leaf, ca, &key.PublicKey, caKey)
		if err != nil {
			t.Fatal(err)
		}
		keyDER, err := x509.MarshalECPrivateKey(key)
		if err != nil {
			t.Fatal(err)
		}
		leaves[name] = keypair{
			pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
			pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}),
		}
	}
	return caPEM, leaves
}

func TestF02Local(t *testing.T) {
	ca, leaves := f02PKI(t)
	work := t.TempDir()
	put := func(name string, data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(work, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	put("ca.pem", ca)
	for _, name := range []string{"agent", "other"} {
		put(name+".pem", leaves[name].cert)
		put(name+".key", leaves[name].key)
	}
	base := strings.Repeat("a", 40)
	sessions := auth.NewRegistry(auth.Defaults{RateBurst: 32})
	now := time.Now()
	sessions.SetClock(func() time.Time { return now })
	tokens := map[string]string{}
	for _, name := range []string{"valid", "revoked", "expired"} {
		spec := auth.SessionSpec{SessionID: name, ClientIdentity: "agent", BaseSHA: base}
		if name == "expired" {
			spec.TokenTTL = time.Second
		}
		_, token, err := sessions.Register(spec)
		if err != nil {
			t.Fatal(err)
		}
		tokens[name] = token
	}
	sessions.Revoke("revoked")
	now = now.Add(2 * time.Second)
	data, err := json.Marshal(tokens)
	if err != nil {
		t.Fatal(err)
	}
	put("tokens.json", data)
	chain := filepath.Join(work, "audit.jsonl")
	ledger, err := audit.Open(audit.Options{ChainPath: chain})
	if err != nil {
		t.Fatal(err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = ledger.Close()
		}
	}()
	reader := &f02Reader{base: base}
	server := httptest.NewUnstartedServer(mcp.NewHandler(sessions, ledger, reader))
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.TLS, err = auth.NewServerTLSConfig(leaves["broker"].cert, leaves["broker"].key, ca)
	if err != nil {
		t.Fatal(err)
	}
	server.StartTLS()
	defer server.Close()

	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, python, "-B", "fixtures/f02_adapter.py", server.URL, work)
	keyLog := filepath.Join(work, "tls-keylog")
	cmd.Env = []string{"PYTHONPATH=" + root, "PYTHONNOUSERSITE=1", "SSLKEYLOGFILE=" + keyLog}
	output, runErr := cmd.CombinedOutput()
	if _, err := os.Stat(keyLog); !os.IsNotExist(err) {
		t.Fatalf("the adapter must not write TLS keys: %v", err)
	}
	chainBytes, err := os.ReadFile(chain)
	if err != nil {
		t.Fatal(err)
	}
	secrets := []string{f02Canary, strings.Repeat("Z", 43), "-----BEGIN", "fixture source"}
	for _, token := range tokens {
		secrets = append(secrets, token)
	}
	for _, secret := range secrets {
		if bytes.Contains(chainBytes, []byte(secret)) || bytes.Contains(output, []byte(secret)) {
			t.Fatal("local evidence contains a credential or source body")
		}
	}
	if runErr != nil {
		t.Fatalf("adapter integration failed: %v\n%s", runErr, output)
	}
	t.Logf("adapter integration:\n%s", output)
	if calls := reader.calls.Load(); calls != 1 {
		t.Fatalf("repository reader ran %d times; want one positive read", calls)
	}
	report, err := ledger.VerifyChain()
	if err != nil || !report.OK || report.Records != 14 {
		t.Fatalf("expected 2 success and 12 rejection audit records: %+v %v", report, err)
	}
	phases := map[string]int{}
	for _, line := range bytes.Split(bytes.TrimSpace(chainBytes), []byte{'\n'}) {
		var record audit.Record
		if err := json.Unmarshal(line, &record); err != nil || record.Action != "repo.read" || len(record.Payload) != 0 {
			t.Fatal("unexpected audit record")
		}
		phases[record.Phase]++
	}
	if phases["intent"] != 1 || phases["result"] != 1 || phases["rejected"] != 12 {
		t.Fatalf("unexpected audit phases: %v", phases)
	}
	if err := ledger.Close(); err != nil {
		t.Fatal(err)
	}
	closed = true
	leaf, err := tls.X509KeyPair(leaves["agent"].cert, leaves["agent"].key)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(ca)
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{Certificates: []tls.Certificate{leaf}, RootCAs: roots, MinVersion: tls.VersionTLS13},
	}}
	defer client.CloseIdleConnections()
	const call = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"repo.read","arguments":{"paths":["README.md"]}}}`
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/mcp", strings.NewReader(call))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+tokens["valid"])
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", "2025-06-18")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var problem struct{ Code string }
	if err := json.NewDecoder(resp.Body).Decode(&problem); err != nil || resp.StatusCode != http.StatusServiceUnavailable ||
		problem.Code != audit.ErrCodeAuditUnavailable || reader.calls.Load() != 1 {
		t.Fatalf("unavailable audit must fail closed before reader: HTTP %d code=%q err=%v", resp.StatusCode, problem.Code, err)
	}
	t.Log("unavailable audit: HTTP 503; reader not called")
}
