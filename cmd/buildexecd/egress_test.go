package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Dailiduzhou/shipmate/internal/builder"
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

func TestLoadConfigOCIImageAndAssembly(t *testing.T) {
	digest := strings.Repeat("a", 64)
	spec := map[string]any{
		"manifest":  map[string]string{"url": "https://example.com/manifest", "sha256": digest},
		"config":    map[string]string{"url": "https://example.com/config", "sha256": digest},
		"layers":    []map[string]string{{"url": "https://example.com/layer", "sha256": digest}},
		"reference": "example",
	}
	raw, _ := json.Marshal(spec)
	path := filepath.Join(t.TempDir(), "image.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig([]string{
		"-egress-listen", "127.0.0.1:0", "-egress-allow-host", "example.com",
		"-oci-image", path,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.predownloads) != 0 || len(cfg.ociImages) != 1 {
		t.Fatalf("OCI spec not loaded: %+v", cfg.ociImages)
	}
	if err := cfg.validateEgress(); err != nil {
		t.Fatal(err)
	}
	cfg.stateDir = t.TempDir()
	cfg.preset.PostgresRef = "postgres:16@sha256:" + digest
	cfg.preset.MigrationsSHA256 = digest
	exCfg, err := builderExecutorConfig(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if exCfg.EgressProxy == nil || !exCfg.EgressProxy.ForwardAuthorizationEnabled() || !exCfg.EgressProxy.FollowRedirectsEnabled() {
		t.Fatal("executor registry forwarding not assembled")
	}
	if len(exCfg.OCIImages) != 1 || exCfg.OCIImages[0].Manifest.SHA256 != digest {
		t.Fatalf("OCI spec not assembled: %+v", exCfg)
	}
	if len(exCfg.OCIImages[0].Layers) != 1 || exCfg.OCIImages[0].Reference != "example" {
		t.Fatalf("OCI layers/reference not assembled: %+v", exCfg.OCIImages[0])
	}
	if _, err := builder.NewExecutor(exCfg); err != nil {
		t.Fatal(err)
	}
}

func TestLoadConfigOCIImageRejectsDuplicateAndOversize(t *testing.T) {
	digest := strings.Repeat("a", 64)
	valid := `{"manifest":{"url":"https://example.com/m?signature=fixture-secret","sha256":"` + digest + `"},"config":{"url":"https://example.com/c","sha256":"` + digest + `"},"layers":[{"url":"https://example.com/l","sha256":"` + digest + `"}]}`
	cases := map[string]string{
		"top duplicate":            strings.TrimSuffix(valid, "}") + `,"reference":"a","reference":"b"}`,
		"array duplicate":          `{"manifest":{"url":"https://example.com/m","sha256":"` + digest + `"},"config":{"url":"https://example.com/c","sha256":"` + digest + `"},"layers":[{"url":"https://example.com/l","sha256":"` + digest + `","sha256":"` + digest + `"}]}`,
		"oversize second document": valid + strings.Repeat(" ", 1<<20) + "{}",
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "image.json")
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := loadConfig([]string{"-oci-image", path})
			if err == nil {
				t.Fatal("invalid OCI JSON was accepted")
			}
			if strings.Contains(err.Error(), "fixture-secret") {
				t.Fatalf("error leaked fixture content: %v", err)
			}
		})
	}
}

func TestLoadConfigPredownloadRejectsSecretWithoutLeak(t *testing.T) {
	payload := []map[string]string{{
		"url":    "https://example.com/private/module?signature=fixture-secret",
		"sha256": strings.Repeat("x", 64),
	}}
	raw, _ := json.Marshal(payload)
	path := filepath.Join(t.TempDir(), "predownload.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	_, loadErr := loadConfig([]string{"-predownload-file", path})
	if loadErr == nil {
		t.Fatal("invalid digest must fail config parsing")
	}
	if strings.Contains(loadErr.Error(), "fixture-secret") {
		t.Fatalf("config error leaked secret: %q", loadErr)
	}
}

func TestLoadConfigPredownload(t *testing.T) {
	digest := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	payload := []map[string]string{{
		"url":    "https://example.com/mod",
		"sha256": digest,
	}}
	raw, _ := json.Marshal(payload)
	path := filepath.Join(t.TempDir(), "predownload.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig([]string{
		"-egress-listen", "127.0.0.1:0", "-egress-allow-host", "example.com",
		"-predownload-file", path,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.predownloads) != 1 || cfg.predownloads[0].URL != "https://example.com/mod" || cfg.predownloads[0].SHA256 != digest {
		t.Fatalf("predownload file not wired: %+v", cfg.predownloads)
	}
	if err := cfg.validateEgress(); err != nil {
		t.Fatal(err)
	}
}

func TestLoadConfigPredownloadRejectsNon0600(t *testing.T) {
	digest := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	payload := []map[string]string{{"url": "https://example.com/mod", "sha256": digest}}
	raw, _ := json.Marshal(payload)
	path := filepath.Join(t.TempDir(), "predownload.json")
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := loadConfig([]string{
		"-egress-listen", "127.0.0.1:0", "-egress-allow-host", "example.com",
		"-predownload-file", path,
	})
	if err == nil {
		t.Fatal("predownload file with group/other bits must be rejected")
	}
	if !strings.Contains(err.Error(), "must be 0600") {
		t.Fatalf("unexpected error: %q", err)
	}
}

func TestLoadConfigRejectsPredownloadURLOnArgv(t *testing.T) {
	digest := strings.Repeat("a", 64)
	_, err := loadConfig([]string{"-predownload", "https://example.com/mod@sha256:" + digest})
	if err == nil || err.Error() != "invalid command line arguments" {
		t.Fatalf("URL predownload flag must not be accepted on argv: %v", err)
	}
}

func TestValidateEgress(t *testing.T) {
	for name, cfg := range map[string]config{
		"missing listener":             {egressAllowedHosts: hostListFlag{"proxy.golang.org"}},
		"predownload without listener": {predownloads: predownloadFlag{{URL: "https://example.com/mod", SHA256: "a"}}},
		"missing host":                 {egressListen: "127.0.0.1:0", egressMaxResponseBytes: 1024, egressTimeout: time.Minute},
		"public listener":              {egressListen: "0.0.0.0:8080", egressAllowedHosts: hostListFlag{"proxy.golang.org"}, egressMaxResponseBytes: 1024, egressTimeout: time.Minute},
		"hostname listener":            {egressListen: "localhost:8080", egressAllowedHosts: hostListFlag{"proxy.golang.org"}, egressMaxResponseBytes: 1024, egressTimeout: time.Minute},
	} {
		if err := cfg.validateEgress(); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	valid := config{egressListen: "127.0.0.1:0", egressAllowedHosts: hostListFlag{"proxy.golang.org"}, egressMaxResponseBytes: 1024, egressTimeout: time.Minute}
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

func TestEgressTimeoutFlag(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  time.Duration
	}{
		{"", 5 * time.Minute},
		{"90s", 90 * time.Second},
		{"0", 0},
		{"-1s", -time.Second},
	} {
		args := []string{"-egress-listen", "127.0.0.1:0", "-egress-allow-host", "proxy.golang.org"}
		if tc.value != "" {
			args = append(args, "-egress-timeout", tc.value)
		}
		cfg, err := loadConfig(args)
		if err != nil {
			t.Fatal(err)
		}
		cfg.fillDefaults()
		if cfg.egressMaxResponseBytes != 64<<20 || cfg.egressTimeout != tc.want {
			t.Fatalf("flag %q: max=%d timeout=%s", tc.value, cfg.egressMaxResponseBytes, cfg.egressTimeout)
		}
		err = cfg.validateEgress()
		if tc.want <= 0 {
			if err == nil || !strings.Contains(err.Error(), "egress-timeout") {
				t.Fatalf("flag %q: want timeout error, got %v", tc.value, err)
			}
		} else if err != nil {
			t.Fatalf("flag %q: %v", tc.value, err)
		}
	}
}
