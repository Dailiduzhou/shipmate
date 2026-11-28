package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

func TestLoadConfigEgressFlags(t *testing.T) {
	cfg, err := loadConfig([]string{
		"-egress-listen", "127.0.0.1:0",
		"-egress-allow-host", "proxy.golang.org",
		"-egress-allow-host", "ghcr.io",
		"-egress-max-response-bytes", "2048",
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.egressListen != "127.0.0.1:0" || len(cfg.egressAllowedHosts) != 2 || cfg.egressMaxResponseBytes != 2048 {
		t.Fatalf("egress flags not wired: %+v", cfg)
	}
}

func TestLoadConfigPredownload(t *testing.T) {
	digest := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	cfg, err := loadConfig([]string{
		"-egress-listen", "127.0.0.1:0", "-egress-allow-host", "example.com",
		"-predownload", "https://example.com/mod@sha256:" + digest,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.predownloads) != 1 || cfg.predownloads[0].URL != "https://example.com/mod" || cfg.predownloads[0].SHA256 != digest {
		t.Fatalf("predownload flag not wired: %+v", cfg.predownloads)
	}
	if err := cfg.validateEgress(); err != nil {
		t.Fatal(err)
	}
}

func TestValidateEgress(t *testing.T) {
	for name, cfg := range map[string]config{
		"missing listener":             {egressAllowedHosts: hostListFlag{"proxy.golang.org"}},
		"predownload without listener": {predownloads: predownloadFlag{{URL: "https://example.com/mod", SHA256: "a"}}},
		"missing host":                 {egressListen: "127.0.0.1:0", egressMaxResponseBytes: 1024},
		"public listener":              {egressListen: "0.0.0.0:8080", egressAllowedHosts: hostListFlag{"proxy.golang.org"}, egressMaxResponseBytes: 1024},
		"hostname listener":            {egressListen: "localhost:8080", egressAllowedHosts: hostListFlag{"proxy.golang.org"}, egressMaxResponseBytes: 1024},
	} {
		if err := cfg.validateEgress(); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	valid := config{egressListen: "127.0.0.1:0", egressAllowedHosts: hostListFlag{"proxy.golang.org"}, egressMaxResponseBytes: 1024}
	if err := valid.validateEgress(); err != nil {
		t.Fatalf("valid loopback config rejected: %v", err)
	}
}

func TestBuildexecdEgressProxyHTTPSAbsoluteForm(t *testing.T) {
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("tls-ok"))
	}))
	defer upstream.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &server{
		cfg: config{
			egressListen:           "127.0.0.1:0",
			egressAllowedHosts:     hostListFlag{"127.0.0.1"},
			egressMaxResponseBytes: 1024,
		},
		log: slog.Default(),
		// 回环自签名夹具的独立信任配置，不进入生产装配。
		egressTransport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}},
	}
	stop, err := s.startEgress(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	req := httptest.NewRequest(http.MethodGet, upstream.URL, nil)
	var wire bytes.Buffer
	if err := req.WriteProxy(&wire); err != nil {
		t.Fatal(err)
	}
	conn, err := net.Dial("tcp", s.egressAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Write(wire.Bytes()); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "tls-ok" {
		t.Fatalf("HTTPS absolute-form proxy failed: status=%d body=%q", resp.StatusCode, body)
	}
}

func TestBuildexecdEgressProxyLoopbackIntegration(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/pkg" {
			_, _ = w.Write([]byte("ok"))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer upstream.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &server{
		cfg: config{
			egressListen:           "127.0.0.1:0",
			egressAllowedHosts:     hostListFlag{"127.0.0.1"},
			egressMaxResponseBytes: 1024,
		},
		log:             slog.Default(),
		egressTransport: &http.Transport{},
		egressAllowHTTP: true,
	}
	stop, err := s.startEgress(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	proxyURL, err := url.Parse("http://" + s.egressAddr)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	resp, err := client.Get(upstream.URL + "/pkg")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "ok" {
		t.Fatalf("allowlisted proxy request failed: status=%d body=%q", resp.StatusCode, body)
	}
	resp, err = client.Get("http://169.254.169.254/latest/meta-data/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("non-allowlisted host was not rejected: %d", resp.StatusCode)
	}
}
