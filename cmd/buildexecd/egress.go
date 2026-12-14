package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Dailiduzhou/shipmate/internal/builder"
	"github.com/Dailiduzhou/shipmate/internal/sandbox"
)

type predownloadFlag []builder.PreloadArtifact

type hostListFlag []string

func (f *hostListFlag) String() string { return strings.Join(*f, ",") }
func (f *hostListFlag) Set(value string) error {
	value = strings.TrimSpace(value)
	if value == "" {
		return errors.New("egress allow host must not be empty")
	}
	*f = append(*f, value)
	return nil
}

func (c *config) validateEgress() error {
	if c.egressListen == "" && len(c.egressAllowedHosts) > 0 {
		return errors.New("egress-listen is required when egress-allow-host is set")
	}
	if c.egressListen == "" && (len(c.predownloads) > 0 || len(c.ociImages) > 0) {
		return errors.New("egress-listen is required with predownload or OCI images")
	}
	if c.egressListen == "" {
		return nil
	}
	if len(c.egressAllowedHosts) == 0 {
		return errors.New("egress-allow-host is required when egress-listen is set")
	}
	if c.egressMaxResponseBytes <= 0 {
		return errors.New("egress-max-response-bytes must be positive")
	}
	if c.egressTimeout <= 0 {
		return errors.New("egress-timeout must be positive")
	}
	host, _, err := net.SplitHostPort(c.egressListen)
	if err != nil {
		return fmt.Errorf("egress-listen must be host:port: %w", err)
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || !ip.IsLoopback() {
		return errors.New("egress-listen must use a loopback IP literal")
	}
	return nil
}

type ociArtifactJSON struct {
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
}

type ociImageJSON struct {
	Manifest  ociArtifactJSON   `json:"manifest"`
	Config    ociArtifactJSON   `json:"config"`
	Layers    []ociArtifactJSON `json:"layers"`
	Reference string            `json:"reference"`
}

// loadPredownloadFile 从 0600 JSON 文件读取预下载对象列表。URL 与摘要不
// 经过 argv，避免 /proc/<pid>/cmdline 与 systemd unit 泄露临时凭据。
func loadPredownloadFile(path string) ([]builder.PreloadArtifact, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("read predownload file %s: %w", path, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat predownload file %s: %w", path, err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("predownload file %s must be 0600 (actual mode %04o)", path, info.Mode().Perm())
	}
	raw, err := io.ReadAll(io.LimitReader(f, (1<<20)+1))
	if err != nil {
		return nil, fmt.Errorf("read predownload file %s", path)
	}
	if len(raw) > 1<<20 {
		return nil, fmt.Errorf("predownload file %s exceeds 1 MiB", path)
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, fmt.Errorf("parse predownload file %s", path)
	}
	var out []builder.PreloadArtifact
	for _, item := range items {
		obj, err := builder.DecodeExactObject(item, map[string]bool{"url": true, "sha256": true})
		if err != nil {
			return nil, fmt.Errorf("parse predownload file %s", path)
		}
		var artifact builder.PreloadArtifact
		for _, field := range []struct {
			name   string
			target *string
		}{{"url", &artifact.URL}, {"sha256", &artifact.SHA256}} {
			rawField, err := builder.RequiredJSON(obj, field.name)
			if err != nil {
				return nil, fmt.Errorf("parse predownload file %s", path)
			}
			if err := json.Unmarshal(rawField, field.target); err != nil {
				return nil, fmt.Errorf("parse predownload file %s", path)
			}
		}
		if !isLowerHex64(artifact.SHA256) {
			return nil, fmt.Errorf("predownload sha256 must be 64 lowercase hex")
		}
		out = append(out, artifact)
	}
	return out, nil
}

func isLowerHex64(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, c := range value {
		if !strings.ContainsRune("0123456789abcdef", c) {
			return false
		}
	}
	return true
}

func loadOCIImageSpec(path string) (builder.OCIImageSpec, error) {
	var spec builder.OCIImageSpec
	f, err := os.Open(path)
	if err != nil {
		return spec, fmt.Errorf("read OCI image spec %s: %w", path, err)
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, (1<<20)+1))
	if err != nil {
		return spec, fmt.Errorf("read OCI image spec %s", path)
	}
	if len(raw) > 1<<20 {
		return spec, fmt.Errorf("OCI image spec %s exceeds 1 MiB", path)
	}
	if err := validateOCIImageJSON(raw); err != nil {
		return spec, fmt.Errorf("parse OCI image spec %s", path)
	}
	var input ociImageJSON
	if err := json.Unmarshal(raw, &input); err != nil {
		return spec, fmt.Errorf("parse OCI image spec %s", path)
	}
	convert := func(a ociArtifactJSON) builder.PreloadArtifact {
		return builder.PreloadArtifact{URL: a.URL, SHA256: a.SHA256}
	}
	spec.Manifest = convert(input.Manifest)
	spec.Config = convert(input.Config)
	spec.Reference = input.Reference
	for _, layer := range input.Layers {
		spec.Layers = append(spec.Layers, convert(layer))
	}
	return spec, nil
}

func validateOCIImageJSON(raw []byte) error {
	root, err := builder.DecodeExactObject(raw, map[string]bool{
		"manifest": true, "config": true, "layers": true, "reference": true,
	})
	if err != nil {
		return err
	}
	for _, key := range []string{"manifest", "config"} {
		descriptor, err := builder.RequiredJSON(root, key)
		if err != nil {
			return err
		}
		if _, err := builder.DecodeExactObject(descriptor, map[string]bool{"url": true, "sha256": true}); err != nil {
			return err
		}
	}
	rawLayers, err := builder.RequiredJSON(root, "layers")
	if err != nil {
		return err
	}
	var layers []json.RawMessage
	if err := json.Unmarshal(rawLayers, &layers); err != nil {
		return err
	}
	for _, layer := range layers {
		if _, err := builder.DecodeExactObject(layer, map[string]bool{"url": true, "sha256": true}); err != nil {
			return err
		}
	}
	if reference, ok := root["reference"]; ok {
		if _, err := builder.RequiredJSON(root, "reference"); err != nil {
			return err
		}
		var value string
		if err := json.Unmarshal(reference, &value); err != nil {
			return err
		}
	}
	return nil
}

func builderExecutorConfig(cfg config, store *sandbox.SnapshotStore) (builder.Config, error) {
	exCfg := builder.DefaultConfig(filepath.Join(cfg.stateDir, "builder"))
	exCfg.SnapshotStore = store
	exCfg.Presets = map[string]builder.Preset{cfg.presetName: cfg.preset}
	exCfg.JobDeadline = cfg.jobDeadline
	exCfg.BuildkitBinary = cfg.buildkitBinary
	exCfg.BuildctlBinary = cfg.buildctlBinary
	exCfg.DockerBinary = cfg.dockerBinary
	exCfg.Prober = builder.HTTPProber{}
	if len(cfg.predownloads) > 0 || len(cfg.ociImages) > 0 {
		proxy, err := builder.NewEgressProxy(builder.EgressProxyConfig{
			AllowedHosts:         cfg.egressAllowedHosts,
			MaxResponseBytes:     cfg.egressMaxResponseBytes,
			Timeout:              cfg.egressTimeout,
			ForwardAuthorization: true,
			FollowRedirects:      true,
		})
		if err != nil {
			return exCfg, err
		}
		exCfg.EgressProxy = proxy
		exCfg.Predownloads = cfg.predownloads
		exCfg.OCIImages = cfg.ociImages
	}
	exCfg.CandidateImage = func(snapshotID, jobID string) string {
		return "shipmate-build/" + snapshotID[:12] + ":" + jobID[:12]
	}
	return exCfg, nil
}

func (s *server) startEgress(ctx context.Context) (func(), error) {
	if s.cfg.egressListen == "" {
		return func() {}, nil
	}
	proxy, err := builder.NewEgressProxy(builder.EgressProxyConfig{
		AllowedHosts:     s.cfg.egressAllowedHosts,
		MaxResponseBytes: s.cfg.egressMaxResponseBytes,
		Timeout:          s.cfg.egressTimeout,
		AllowHTTP:        s.egressAllowHTTP,
		Transport:        s.egressTransport,
	})
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", s.cfg.egressListen)
	if err != nil {
		return nil, fmt.Errorf("listen egress proxy: %w", err)
	}
	s.egressAddr = ln.Addr().String()
	httpServer := &http.Server{
		Handler:           proxy,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		if err := httpServer.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.log.Warn("egress proxy terminated", "error", err)
		}
	}()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = httpServer.Shutdown(shutdownCtx)
		})
	}
	go func() {
		<-ctx.Done()
		stop()
	}()
	s.log.Info("egress proxy listening", "addr", s.egressAddr)
	return stop, nil
}
