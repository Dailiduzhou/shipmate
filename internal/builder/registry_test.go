package builder

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestOCIRegistryBearerTokenFlow(t *testing.T) {
	f := newOCIFixture(t)
	var upstream *httptest.Server
	upstream = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			if r.URL.Query().Get("service") != "registry" || r.URL.Query().Get("scope") != "repository:test/app:pull" {
				t.Errorf("wrong token query: %s", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{"token":"fixture-registry-token"}`))
			return
		}
		if r.Header.Get("Authorization") != "Bearer fixture-registry-token" {
			w.Header().Set("WWW-Authenticate", `Bearer realm="`+upstream.URL+`/token",service="registry",scope="repository:test/app:pull"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		for name, body := range f.contents {
			if r.URL.Path == "/"+name {
				_, _ = w.Write(body)
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer upstream.Close()
	f.manifest.URL = upstream.URL + "/manifest"
	f.config.URL = upstream.URL + "/config"
	f.layers[0].URL = upstream.URL + "/layer1"
	f.layers[1].URL = upstream.URL + "/layer2"
	transport := RestrictedTransport()
	transport.DialContext = (&net.Dialer{}).DialContext
	transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	proxy, err := NewEgressProxy(EgressProxyConfig{
		AllowedHosts: []string{"127.0.0.1"}, MaxResponseBytes: 1 << 20,
		ForwardAuthorization: true, Transport: transport,
	})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := WriteOCIImageLayout(context.Background(), dir, OCIImageSpec{Manifest: f.manifest, Config: f.config, Layers: f.layers}, proxy); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "index.json")); err != nil {
		t.Fatalf("registry-backed OCI layout missing: %v", err)
	}
}
