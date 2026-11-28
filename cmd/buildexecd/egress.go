package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/Dailiduzhou/shipmate/internal/builder"
)

type predownloadFlag []builder.PreloadArtifact

func (f *predownloadFlag) String() string { return fmt.Sprint(*f) }
func (f *predownloadFlag) Set(value string) error {
	const marker = "@sha256:"
	idx := strings.LastIndex(value, marker)
	if idx <= 0 || len(value[idx+len(marker):]) != 64 {
		return errors.New("predownload must be URL@sha256:<64 hex>")
	}
	for _, c := range value[idx+len(marker):] {
		if !strings.ContainsRune("0123456789abcdef", c) {
			return errors.New("predownload digest must be lowercase hex")
		}
	}
	*f = append(*f, builder.PreloadArtifact{URL: value[:idx], SHA256: value[idx+len(marker):]})
	return nil
}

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
	if c.egressListen == "" && len(c.predownloads) > 0 {
		return errors.New("egress-listen is required with predownload")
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

func (s *server) startEgress(ctx context.Context) (func(), error) {
	if s.cfg.egressListen == "" {
		return func() {}, nil
	}
	proxy, err := builder.NewEgressProxy(builder.EgressProxyConfig{
		AllowedHosts:     s.cfg.egressAllowedHosts,
		MaxResponseBytes: s.cfg.egressMaxResponseBytes,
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
