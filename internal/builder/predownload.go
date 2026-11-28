package builder

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
)

// PreloadArtifact 是受信配置声明的一个预下载对象。
type PreloadArtifact struct {
	URL    string
	SHA256 string
}

// responseCapture 在内存中接收代理已限制大小的完整响应。
type responseCapture struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func newResponseCapture() *responseCapture {
	return &responseCapture{header: make(http.Header), status: http.StatusOK}
}
func (c *responseCapture) Header() http.Header         { return c.header }
func (c *responseCapture) WriteHeader(status int)      { c.status = status }
func (c *responseCapture) Write(p []byte) (int, error) { return c.body.Write(p) }

func (e *Executor) predownloadStage(j *job) error {
	if len(e.cfg.Predownloads) == 0 && len(e.cfg.OCIImages) == 0 {
		return nil
	}
	root := filepath.Join(j.dir, "content")
	if err := os.MkdirAll(root, 0o700); err != nil {
		return err
	}
	for _, artifact := range e.cfg.Predownloads {
		target := filepath.Join(root, artifact.SHA256)
		if _, err := os.Stat(target); err == nil {
			continue
		}
		body, err := fetchPreloadArtifact(j.ctx, e.cfg.EgressProxy, artifact)
		if err != nil {
			return err
		}
		if err := writePreloadArtifact(target, body); err != nil {
			return err
		}
	}
	for _, image := range e.cfg.OCIImages {
		dir := filepath.Join(j.dir, "oci-images", image.Manifest.SHA256)
		if err := WriteOCIImageLayout(j.ctx, dir, image, e.cfg.EgressProxy); err != nil {
			return err
		}
	}
	return nil
}

func fetchPreloadArtifact(ctx context.Context, proxy *EgressProxy, artifact PreloadArtifact) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, artifact.URL, nil)
	if err != nil {
		return nil, fmt.Errorf("predownload sha256:%s request creation failed", artifact.SHA256)
	}
	capture := newResponseCapture()
	proxy.ServeHTTP(capture, req)
	if capture.status != http.StatusOK {
		return nil, fmt.Errorf("predownload sha256:%s returned HTTP %d", artifact.SHA256, capture.status)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(capture.body.Bytes()))
	if digest != artifact.SHA256 {
		return nil, fmt.Errorf("predownload digest mismatch for sha256:%s", artifact.SHA256)
	}
	return capture.body.Bytes(), nil
}

func writePreloadArtifact(target string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(target), ".download-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o400); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, target)
}
