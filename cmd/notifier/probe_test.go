package main

// probe_test.go — 主机巡检告警（OPS02）：磁盘/Inode 超限与 TLS 证书临期必达。

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"io"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"
)

func TestProbeDiskAndInodeThresholdsAlert(t *testing.T) {
	cfg := testConfig(t)
	cfg.Probe.DiskPaths = []string{"/data"}
	cfg.Probe.DiskThresholdPct = 80
	cfg.Probe.InodeThresholdPct = 80
	cfg.Probe.TLSEndpoints = nil

	fake := func(path string) (int, int, error) {
		if path != "/data" {
			t.Errorf("unexpected path %s", path)
		}
		return 91, 65, nil
	}
	rec := &recordingChannel{}
	al, _ := newTestAlerter(t, rec)
	results, err := ProbeOnce(context.Background(), cfg, al, fake)
	if err != nil {
		t.Fatal(err)
	}
	if rec.count() != 1 {
		t.Fatalf("alerts = %d want 1 (only disk exceeded)", rec.count())
	}
	a := rec.deliveries()[0]
	if a.ErrCode != ErrHostDiskUsageHigh || a.Severity != "P2_WARN" {
		t.Fatalf("alert code=%s sev=%s", a.ErrCode, a.Severity)
	}
	if a.RunbookPath != "student-ops/runbooks/ERR_HOST_DISK_USAGE_HIGH.md" {
		t.Fatalf("runbook = %s", a.RunbookPath)
	}
	unhealthy := 0
	for _, r := range results {
		if !r.Healthy {
			unhealthy++
		}
	}
	if unhealthy != 1 {
		t.Fatalf("unhealthy = %d want 1", unhealthy)
	}

	// inode 单独超限场景。
	rec2 := &recordingChannel{}
	al2, _ := newTestAlerter(t, rec2)
	_, err = ProbeOnce(context.Background(), cfg, al2, func(path string) (int, int, error) {
		return 40, 85, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if rec2.count() != 1 || rec2.deliveries()[0].ErrCode != ErrHostInodeUsageHigh {
		t.Fatalf("inode alert missing: count=%d", rec2.count())
	}

	// 全部健康：零告警。
	rec3 := &recordingChannel{}
	al3, _ := newTestAlerter(t, rec3)
	if _, err := ProbeOnce(context.Background(), cfg, al3, func(path string) (int, int, error) { return 20, 30, nil }); err != nil {
		t.Fatal(err)
	}
	if rec3.count() != 0 {
		t.Fatalf("healthy probe must not alert, got %d", rec3.count())
	}
}

// startTLSListener 启动一张剩余有效期 days 天自签证书的 TLS 监听。
func startTLSListener(t *testing.T, days float64) net.Listener {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(42),
		Subject:      pkix.Name{CommonName: "student.example.com"},
		DNSNames:     []string{"student.example.com"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Duration(days * 24 * float64(time.Hour))),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				tc := c.(*tls.Conn)
				_ = tc.SetDeadline(time.Now().Add(2 * time.Second))
				if tc.Handshake() == nil {
					_, _ = io.Copy(io.Discard, tc)
				}
			}(c)
		}
	}()
	return ln
}

func TestProbeTLSCertExpiryAlerts(t *testing.T) {
	ln := startTLSListener(t, 10) // 剩余 10 天 < 14 天阈值
	cfg := testConfig(t)
	cfg.Probe.DiskPaths = []string{"/"}
	cfg.Probe.TLSEndpoints = []string{ln.Addr().String()}

	rec := &recordingChannel{}
	al, _ := newTestAlerter(t, rec)
	healthyStatfs := func(path string) (int, int, error) { return 10, 10, nil }
	_, err := ProbeOnce(context.Background(), cfg, al, healthyStatfs)
	if err != nil {
		t.Fatal(err)
	}
	if rec.count() < 1 {
		t.Fatalf("TLS expiring alert missing")
	}
	var found bool
	for _, a := range rec.deliveries() {
		if a.ErrCode == ErrTLSCertExpiring {
			found = true
			if !strings.Contains(a.Summary, "days remaining") {
				t.Fatalf("summary = %s", a.Summary)
			}
		}
	}
	if !found {
		t.Fatalf("no ERR_TLS_CERT_EXPIRING alert. %v", rec.deliveries())
	}
}

func TestTLSDaysRemainingHealthyCert(t *testing.T) {
	ln := startTLSListener(t, 90)
	days, err := TLSDaysRemaining(context.Background(), ln.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if days < 89 || days > 90 {
		t.Fatalf("days = %f", days)
	}
}
