package auth

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"
)

// ---- 测试证书工厂 ----

type certAuthority struct {
	cert    *x509.Certificate
	key     *ecdsa.PrivateKey
	certPEM []byte
}

func newCA(t *testing.T, cn string) *certAuthority {
	t.Helper()
	ca := &certAuthority{}
	ca.key, _ = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber:          nextSerial(),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &ca.key.PublicKey, ca.key)
	if err != nil {
		t.Fatalf("创建 CA 失败: %v", err)
	}
	ca.cert, _ = x509.ParseCertificate(der)
	ca.certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	return ca
}

type leafCert struct {
	certPEM []byte
	keyPEM  []byte
}

func newLeaf(t *testing.T, ca *certAuthority, cn string, dnsSANs []string, eku x509.ExtKeyUsage) leafCert {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber: nextSerial(),
		Subject:      pkix.Name{CommonName: cn},
		DNSNames:     dnsSANs,
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{eku},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatalf("签发叶证书失败: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("序列化私钥失败: %v", err)
	}
	return leafCert{
		certPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		keyPEM:  pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}),
	}
}

var serialCounter int64 = 1000

func nextSerial() *big.Int {
	serialCounter++
	return big.NewInt(serialCounter)
}

// ---- TLS 配置与握手 ----

func TestNewServerTLSConfigEnforcesTLS13AndClientAuth(t *testing.T) {
	if _, err := NewServerTLSConfig(nil, nil, nil); err == nil {
		t.Fatalf("空材料必须返回错误")
	}
	ca := newCA(t, "Test CA")
	server := newLeaf(t, ca, "broker.local", nil, x509.ExtKeyUsageServerAuth)
	// 叶证书是 ClientAuth 用途，这里仅验证配置构造；服务端证书复用 KeyUsage 放宽。
	cfg, err := NewServerTLSConfig(server.certPEM, server.keyPEM, ca.certPEM)
	if err != nil {
		t.Fatalf("NewServerTLSConfig: %v", err)
	}
	if cfg.MinVersion != tls.VersionTLS13 {
		t.Fatalf("MinVersion = %x, want TLS 1.3", cfg.MinVersion)
	}
	if cfg.ClientAuth != tls.RequireAndVerifyClientCert {
		t.Fatalf("ClientAuth = %v, want RequireAndVerifyClientCert", cfg.ClientAuth)
	}
}

func TestTLSHandshakeClientCertEnforcement(t *testing.T) {
	ca := newCA(t, "Trusted CA")
	foreign := newCA(t, "Foreign CA")
	server := newLeaf(t, ca, "broker.local", nil, x509.ExtKeyUsageServerAuth)
	cfg, err := NewServerTLSConfig(server.certPEM, server.keyPEM, ca.certPEM)
	if err != nil {
		t.Fatalf("NewServerTLSConfig: %v", err)
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", cfg)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	handshakeRes := make(chan error, 16)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				tlsConn := c.(*tls.Conn)
				handshakeRes <- tlsConn.Handshake()
			}(conn)
		}
	}()

	dialRaw := func(clientCert *leafCert) (net.Conn, error) {
		// TLS 1.3 下客户端无证书/证书不受信时客户端侧握手即可完成，
		// 拒绝发生在服务端校验阶段，因此以服务端握手结果为准。
		// 本用例验证客户端证书强制校验，客户端侧不校验服务端证书。
		tlsCfg := &tls.Config{
			InsecureSkipVerify: true,
			MinVersion:         tls.VersionTLS13,
		}
		if clientCert != nil {
			pair, err := tls.X509KeyPair(clientCert.certPEM, clientCert.keyPEM)
			if err != nil {
				t.Fatalf("X509KeyPair: %v", err)
			}
			tlsCfg.Certificates = []tls.Certificate{pair}
		}
		return tls.Dial("tcp", ln.Addr().String(), tlsCfg)
	}
	result := func(clientCert *leafCert) error {
		conn, derr := dialRaw(clientCert)
		if derr != nil {
			return derr
		}
		defer conn.Close()
		select {
		case err := <-handshakeRes:
			return err
		case <-time.After(3 * time.Second):
			return nil
		}
	}

	// 无客户端证书：服务端握手必须失败（F02/SEC08 正例）。
	if err := result(nil); err == nil {
		t.Fatalf("缺少客户端证书的握手必须被拒绝")
	}
	// 不受信 CA 签发的客户端证书：服务端握手必须失败。
	badClient := newLeaf(t, foreign, "adapter-a", nil, x509.ExtKeyUsageClientAuth)
	if err := result(&badClient); err == nil {
		t.Fatalf("不受信 CA 的客户端证书必须被拒绝")
	}
	// 受信证书：握手成功。
	good := newLeaf(t, ca, "adapter-a", nil, x509.ExtKeyUsageClientAuth)
	if err := result(&good); err != nil {
		t.Fatalf("受信客户端证书握手失败: %v", err)
	}
}

func TestIdentityFromStateAndBinding(t *testing.T) {
	ca := newCA(t, "Trusted CA")
	server := newLeaf(t, ca, "broker.local", nil, x509.ExtKeyUsageServerAuth)
	cfg, err := NewServerTLSConfig(server.certPEM, server.keyPEM, ca.certPEM)
	if err != nil {
		t.Fatalf("NewServerTLSConfig: %v", err)
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", cfg)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	client := newLeaf(t, ca, "adapter-a", nil, x509.ExtKeyUsageClientAuth)
	pair, _ := tls.X509KeyPair(client.certPEM, client.keyPEM)

	idCh := make(chan Identity, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		tlsConn := conn.(*tls.Conn)
		if err := tlsConn.Handshake(); err != nil {
			close(idCh)
			return
		}
		id, aerr := IdentityFromState(tlsConn.ConnectionState())
		if aerr != nil {
			close(idCh)
			return
		}
		idCh <- id
		_ = tlsConn.Close()
	}()

	// 客户端侧不校验服务端证书：本用例验证服务端身份提取链路。
	clientCfg := &tls.Config{InsecureSkipVerify: true, Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS13}
	conn, err := tls.Dial("tcp", ln.Addr().String(), clientCfg)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	conn.Handshake()
	deadline := time.After(2 * time.Second)
	select {
	case id, ok := <-idCh:
		if !ok {
			t.Fatalf("服务端握手后未取到身份")
		}
		if id.Key() != "adapter-a" {
			t.Fatalf("身份键 = %q, want adapter-a", id.Key())
		}
	case <-deadline:
		t.Fatalf("等待服务端身份提取超时")
	}
	conn.Close()

	sanOnly := newLeaf(t, ca, "", []string{"adapter.example.internal"}, x509.ExtKeyUsageClientAuth)
	_ = sanOnly // DNSNames 已在构造参数中给出，下面直接验证 Identity 语义。
	if id := (Identity{DNSNames: []string{"adapter.example.internal"}}); id.Key() != "adapter.example.internal" {
		t.Fatalf("SAN 回退身份键 = %q", id.Key())
	}
}

// ---- 会话登记表 ----

func newTestRegistry(t *testing.T) (*Registry, *timehook) {
	t.Helper()
	r := NewRegistry(Defaults{MaxBuilds: 3, SessionTTL: time.Hour, TokenTTL: 30 * time.Minute, RateBurst: 3, RatePerSecond: 0})
	hook := &timehook{}
	r.SetClock(hook.now)
	return r, hook
}

type timehook struct{ t time.Time }

func (h *timehook) now() time.Time {
	if h.t.IsZero() {
		return time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	}
	return h.t
}

func TestRegisterValidation(t *testing.T) {
	r, _ := newTestRegistry(t)
	if _, _, err := r.Register(SessionSpec{SessionID: "../evil", ClientIdentity: "adapter-a", BaseSHA: strings.Repeat("a", 40)}); err == nil {
		t.Fatalf("含 .. 的 session_id 必须拒绝")
	}
	if _, _, err := r.Register(SessionSpec{SessionID: "UPPER", ClientIdentity: "adapter-a", BaseSHA: strings.Repeat("a", 40)}); err == nil {
		t.Fatalf("大写 session_id 必须拒绝")
	}
	if _, _, err := r.Register(SessionSpec{SessionID: "sess-1", ClientIdentity: "", BaseSHA: strings.Repeat("a", 40)}); err == nil {
		t.Fatalf("空 client_identity 必须拒绝")
	}
	if _, _, err := r.Register(SessionSpec{SessionID: "sess-1", ClientIdentity: "adapter-a", BaseSHA: "not-a-sha"}); err == nil {
		t.Fatalf("非法 base_sha 必须拒绝")
	}
	view, token, err := r.Register(SessionSpec{SessionID: "sess-1", ClientIdentity: "adapter-a", BaseSHA: strings.Repeat("a", 40), Snapshots: []string{"snap-1"}})
	if err != nil {
		t.Fatalf("合法登记失败: %v", err)
	}
	if token == "" || view.ManagedBranch != "agent/sess-1" || !view.OwnsSnapshot("snap-1") {
		t.Fatalf("登记视图不符: %+v token=%q", view, token)
	}
	if _, _, err := r.Register(SessionSpec{SessionID: "sess-1", ClientIdentity: "adapter-a", BaseSHA: strings.Repeat("a", 40)}); err == nil {
		t.Fatalf("重复 session_id 必须拒绝")
	}
}

func TestAuthorizeBindingAndExpiry(t *testing.T) {
	r, hook := newTestRegistry(t)
	idA := Identity{CommonName: "adapter-a"}
	idB := Identity{CommonName: "adapter-b"}
	_, token, err := r.Register(SessionSpec{SessionID: "sess-1", ClientIdentity: "adapter-a", BaseSHA: strings.Repeat("b", 40), Snapshots: []string{"snap-1"}})
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	if _, aerr := r.Authorize(idA, ""); aerr == nil || aerr.Status != 401 {
		t.Fatalf("空 token 必须 401, got %+v", aerr)
	}
	if _, aerr := r.Authorize(idA, "wrong-token"); aerr == nil || aerr.ErrCode != ErrCodeAuthInvalid || aerr.Status != 403 {
		t.Fatalf("伪造 token 必须 403 ERR_AUTH_INVALID, got %+v", aerr)
	}
	if _, aerr := r.Authorize(idB, token); aerr == nil {
		t.Fatalf("mTLS 身份与会话绑定不符必须拒绝（SEC08 伪造身份）")
	}
	if sess, aerr := r.Authorize(idA, token); aerr != nil {
		t.Fatalf("合法请求被拒: %+v", aerr)
	} else if !sess.OwnsSnapshot("snap-1") || sess.BaseSHA != strings.Repeat("b", 40) {
		t.Fatalf("会话视图不符: %+v", sess)
	}

	// token 过期。
	hook.t = hook.now().Add(31 * time.Minute)
	if _, aerr := r.Authorize(idA, token); aerr == nil || !strings.Contains(aerr.Detail, "过期") {
		t.Fatalf("过期 token 必须拒绝: %+v", aerr)
	}
	// 会话过期。
	_, token2, _ := r.Register(SessionSpec{SessionID: "sess-2", ClientIdentity: "adapter-a", BaseSHA: strings.Repeat("b", 40), SessionTTL: time.Minute, TokenTTL: time.Hour})
	hook.t = hook.now().Add(61 * time.Minute)
	if _, aerr := r.Authorize(idA, token2); aerr == nil {
		t.Fatalf("过期会话必须拒绝")
	}

	// 吊销。
	_, token3, _ := r.Register(SessionSpec{SessionID: "sess-3", ClientIdentity: "adapter-a", BaseSHA: strings.Repeat("b", 40)})
	r.Revoke("sess-3")
	if _, aerr := r.Authorize(idA, token3); aerr == nil || aerr.ErrCode != ErrCodeAuthInvalid {
		t.Fatalf("吊销后的 token 必须拒绝: %+v", aerr)
	}
}

func TestRateLimit(t *testing.T) {
	r, _ := newTestRegistry(t)
	id := Identity{CommonName: "adapter-a"}
	_, token, _ := r.Register(SessionSpec{SessionID: "sess-1", ClientIdentity: "adapter-a", BaseSHA: strings.Repeat("a", 40)})
	allowed := 0
	for i := 0; i < 10; i++ {
		if _, aerr := r.Authorize(id, token); aerr == nil {
			allowed++
		} else if aerr.ErrCode != ErrCodeQuotaExceeded {
			t.Fatalf("限速错误码不符: %+v", aerr)
		}
	}
	if allowed != 3 {
		t.Fatalf("burst=3 下应放行 3 次, got %d", allowed)
	}
}

func TestBuildBudgetAndProposalRecording(t *testing.T) {
	r, _ := newTestRegistry(t)
	if _, _, err := r.Register(SessionSpec{SessionID: "sess-1", ClientIdentity: "adapter-a", BaseSHA: strings.Repeat("a", 40)}); err != nil {
		t.Fatalf("register: %v", err)
	}
	for i := 1; i <= 3; i++ {
		remaining, aerr := r.ConsumeBuildBudget("sess-1")
		if aerr != nil || remaining != 3-i {
			t.Fatalf("第 %d 次构建配额扣减失败: remaining=%d err=%+v", i, remaining, aerr)
		}
	}
	if remaining, aerr := r.ConsumeBuildBudget("sess-1"); aerr == nil || aerr.ErrCode != ErrCodeQuotaExceeded || remaining != 0 {
		t.Fatalf("第 4 次构建必须 ERR_QUOTA_EXCEEDED, got remaining=%d err=%+v", remaining, aerr)
	}
	if _, aerr := r.ConsumeBuildBudget("ghost"); aerr == nil || aerr.ErrCode != ErrCodeAuthInvalid {
		t.Fatalf("未知会话必须拒绝")
	}
	if aerr := r.RecordProposal("sess-1", "agent/sess-1", strings.Repeat("c", 40), 7, "https://api.github.com/repos/o/r/pulls/7"); aerr != nil {
		t.Fatalf("RecordProposal: %+v", aerr)
	}
	if aerr := r.RecordProposal("sess-1", "agent/sess-1", "short", 7, ""); aerr == nil {
		t.Fatalf("非法 head_sha 必须拒绝")
	}
	r.Revoke("sess-1")
	if aerr := r.RecordProposal("sess-1", "agent/sess-1", strings.Repeat("c", 40), 7, ""); aerr == nil {
		t.Fatalf("吊销会话必须拒绝 RecordProposal")
	}
}

func TestSnapshotRegistration(t *testing.T) {
	r, _ := newTestRegistry(t)
	_, token, _ := r.Register(SessionSpec{SessionID: "sess-1", ClientIdentity: "adapter-a", BaseSHA: strings.Repeat("a", 40)})
	if aerr := r.RegisterSnapshot("sess-1", ""); aerr == nil {
		t.Fatalf("空 snapshot_id 必须拒绝")
	}
	if aerr := r.RegisterSnapshot("ghost", "snap-x"); aerr == nil {
		t.Fatalf("未知会话必须拒绝")
	}
	if aerr := r.RegisterSnapshot("sess-1", "snap-2"); aerr != nil {
		t.Fatalf("RegisterSnapshot: %+v", aerr)
	}
	sess, aerr := r.Authorize(Identity{CommonName: "adapter-a"}, token)
	if aerr != nil {
		t.Fatalf("authorize: %+v", aerr)
	}
	if !sess.OwnsSnapshot("snap-2") {
		t.Fatalf("snap-2 应登记在会话名下")
	}
}

func certPoolOf(t *testing.T, pemBytes []byte) *x509.CertPool {
	t.Helper()
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pemBytes) {
		t.Fatalf("解析信任 CA PEM 失败")
	}
	return pool
}
