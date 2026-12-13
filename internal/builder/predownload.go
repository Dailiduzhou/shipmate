package builder

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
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

// streamCapture 把代理响应流式写入 sink，不缓存完整 body。
type streamCapture struct {
	header http.Header
	status int
	sink   io.Writer
}

func newStreamCapture(sink io.Writer) *streamCapture {
	return &streamCapture{header: make(http.Header), status: http.StatusOK, sink: sink}
}
func (c *streamCapture) Header() http.Header         { return c.header }
func (c *streamCapture) WriteHeader(status int)      { c.status = status }
func (c *streamCapture) Write(p []byte) (int, error) { return c.sink.Write(p) }

// hashingSink 在流式写入的同时累积 sha256 与字节数；reset 丢弃 401
// 挑战阶段已写入的内容后重新开始。
type hashingSink struct {
	w      io.Writer
	hasher hash.Hash
	size   int64
}

func newHashingSink(w io.Writer) *hashingSink {
	return &hashingSink{w: w, hasher: sha256.New()}
}
func (s *hashingSink) Write(p []byte) (int, error) {
	n, err := s.w.Write(p)
	if err != nil {
		return n, err
	}
	if _, err := s.hasher.Write(p); err != nil {
		return n, err
	}
	s.size += int64(n)
	return n, nil
}
func (s *hashingSink) reset() {
	s.hasher = sha256.New()
	s.size = 0
}

// 仅将公开 Go 代理的规范模块文件暴露给离线编译。签名 URL 和其他私有对象留在 content。
var moduleFile = regexp.MustCompile(`^([A-Za-z0-9_!~-][A-Za-z0-9_.!~-]*/)+@v/v[0-9][A-Za-z0-9+.-]*\.(mod|info|zip)$`)

func modulePath(artifact PreloadArtifact) string {
	u, err := url.Parse(artifact.URL)
	if err != nil || (u.Host != "proxy.golang.org" && u.Host != "goproxy.cn") || u.RawQuery != "" || u.Fragment != "" {
		return ""
	}
	name := strings.TrimPrefix(u.Path, "/")
	if !moduleFile.MatchString(name) {
		return ""
	}
	return name
}

func (e *Executor) hasModuleProxy() bool {
	for _, artifact := range e.cfg.Predownloads {
		if modulePath(artifact) != "" {
			return true
		}
	}
	return false
}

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
	if e.hasModuleProxy() {
		dir := filepath.Join(j.dir, "context", ".shipmate-goproxy")
		if err := os.Mkdir(dir, 0o700); err != nil {
			return err
		}
		for _, artifact := range e.cfg.Predownloads {
			name := modulePath(artifact)
			if name == "" {
				continue
			}
			dst := filepath.Join(dir, name)
			if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
				return err
			}
			if err := os.Link(filepath.Join(root, artifact.SHA256), dst); err != nil {
				return err
			}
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

func doPreloadRequest(ctx context.Context, proxy *EgressProxy, artifact PreloadArtifact, authorization string) (*responseCapture, error) {
	if authorization != "" && !proxy.forwardAuth {
		return nil, fmt.Errorf("registry authorization is not enabled for sha256:%s", artifact.SHA256)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, artifact.URL, nil)
	if err != nil {
		return nil, fmt.Errorf("predownload sha256:%s request creation failed", artifact.SHA256)
	}
	req.Header.Set("Authorization", authorization)
	capture := newResponseCapture()
	proxy.ServeHTTP(capture, req)
	return capture, nil
}

// streamPreloadResponse 把代理响应体流式写入 sink，返回响应头与状态码。
func streamPreloadResponse(ctx context.Context, proxy *EgressProxy, artifact PreloadArtifact, authorization string, sink io.Writer) (http.Header, int, error) {
	if authorization != "" && !proxy.forwardAuth {
		return nil, 0, fmt.Errorf("registry authorization is not enabled for sha256:%s", artifact.SHA256)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, artifact.URL, nil)
	if err != nil {
		return nil, 0, fmt.Errorf("predownload sha256:%s request creation failed", artifact.SHA256)
	}
	req.Header.Set("Authorization", authorization)
	capture := newStreamCapture(sink)
	proxy.ServeHTTP(capture, req)
	return capture.header, capture.status, nil
}

// streamPreloadArtifactToFile 流式下载一个 Registry 对象，边写边校验
// sha256 与期望 size，校验通过后以 0400 暂存到 dir 下临时文件并返回路径。
// 401 挑战响应体在换取 token 前丢弃，避免污染落盘内容。
func streamPreloadArtifactToFile(ctx context.Context, proxy *EgressProxy, artifact PreloadArtifact, expectedSize int64, dir string) (string, error) {
	tmp, err := os.CreateTemp(dir, ".download-*")
	if err != nil {
		return "", err
	}
	name := tmp.Name()
	kept := false
	defer func() {
		if !kept {
			os.Remove(name)
		}
	}()
	sink := newHashingSink(tmp)
	header, status, err := streamPreloadResponse(ctx, proxy, artifact, "", sink)
	if err != nil {
		tmp.Close()
		return "", err
	}
	if status == http.StatusUnauthorized {
		challenge := header.Get("WWW-Authenticate")
		token, err := fetchRegistryToken(ctx, proxy, challenge)
		if err != nil {
			tmp.Close()
			return "", err
		}
		if err := tmp.Truncate(0); err != nil {
			tmp.Close()
			return "", err
		}
		if _, err := tmp.Seek(0, io.SeekStart); err != nil {
			tmp.Close()
			return "", err
		}
		sink.reset()
		_, status, err = streamPreloadResponse(ctx, proxy, artifact, "Bearer "+token, sink)
		if err != nil {
			tmp.Close()
			return "", err
		}
	}
	if status != http.StatusOK {
		tmp.Close()
		return "", fmt.Errorf("predownload sha256:%s returned HTTP %d", artifact.SHA256, status)
	}
	if sink.size != expectedSize {
		tmp.Close()
		return "", fmt.Errorf("predownload sha256:%s size mismatch: got %d want %d", artifact.SHA256, sink.size, expectedSize)
	}
	actual := fmt.Sprintf("%x", sink.hasher.Sum(nil))
	if actual != artifact.SHA256 {
		tmp.Close()
		return "", fmt.Errorf("predownload digest mismatch for sha256:%s", artifact.SHA256)
	}
	if err := tmp.Chmod(0o400); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	kept = true
	return name, nil
}

func fetchPreloadArtifact(ctx context.Context, proxy *EgressProxy, artifact PreloadArtifact) ([]byte, error) {
	capture, err := doPreloadRequest(ctx, proxy, artifact, "")
	if err != nil {
		return nil, err
	}
	if capture.status != http.StatusOK {
		return nil, fmt.Errorf("predownload sha256:%s returned HTTP %d", artifact.SHA256, capture.status)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(capture.body.Bytes()))
	if digest != artifact.SHA256 {
		return nil, fmt.Errorf("predownload digest mismatch for sha256:%s", artifact.SHA256)
	}
	return capture.body.Bytes(), nil
}

func fetchRegistryArtifact(ctx context.Context, proxy *EgressProxy, artifact PreloadArtifact) ([]byte, error) {
	capture, err := doPreloadRequest(ctx, proxy, artifact, "")
	if err != nil {
		return nil, err
	}
	if capture.status == http.StatusUnauthorized {
		challenge := capture.header.Get("WWW-Authenticate")
		token, err := fetchRegistryToken(ctx, proxy, challenge)
		if err != nil {
			return nil, err
		}
		capture, err = doPreloadRequest(ctx, proxy, artifact, "Bearer "+token)
		if err != nil {
			return nil, err
		}
	}
	if capture.status != http.StatusOK {
		return nil, fmt.Errorf("predownload sha256:%s returned HTTP %d", artifact.SHA256, capture.status)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(capture.body.Bytes()))
	if digest != artifact.SHA256 {
		return nil, fmt.Errorf("predownload digest mismatch for sha256:%s", artifact.SHA256)
	}
	return capture.body.Bytes(), nil
}

func fetchRegistryToken(ctx context.Context, proxy *EgressProxy, challenge string) (string, error) {
	realm, service, scope, err := parseBearerChallenge(challenge)
	if err != nil {
		return "", err
	}
	u, err := url.Parse(realm)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		return "", fmt.Errorf("registry token realm is invalid")
	}
	query := u.Query()
	query.Set("service", service)
	query.Set("scope", scope)
	u.RawQuery = query.Encode()
	capture, err := doPreloadRequest(ctx, proxy, PreloadArtifact{URL: u.String(), SHA256: strings.Repeat("0", 64)}, "")
	if err != nil {
		return "", err
	}
	if capture.status != http.StatusOK {
		return "", fmt.Errorf("registry token endpoint returned HTTP %d", capture.status)
	}
	var payload struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(capture.body.Bytes(), &payload); err != nil {
		return "", fmt.Errorf("registry token response is invalid")
	}
	if payload.Token != "" {
		return payload.Token, nil
	}
	if payload.AccessToken != "" {
		return payload.AccessToken, nil
	}
	return "", fmt.Errorf("registry token response is missing token")
}

func parseBearerChallenge(value string) (realm, service, scope string, err error) {
	if !strings.HasPrefix(strings.ToLower(value), "bearer ") {
		return "", "", "", fmt.Errorf("registry bearer challenge is missing")
	}
	fields := map[string]string{}
	for _, part := range strings.Split(value[len("Bearer "):], ",") {
		kv := strings.SplitN(strings.TrimSpace(part), "=", 2)
		if len(kv) != 2 {
			return "", "", "", fmt.Errorf("registry bearer challenge is invalid")
		}
		fields[strings.ToLower(kv[0])] = strings.Trim(kv[1], `"`)
	}
	realm, service, scope = fields["realm"], fields["service"], fields["scope"]
	if realm == "" || scope == "" {
		return "", "", "", fmt.Errorf("registry bearer challenge is incomplete")
	}
	return realm, service, scope, nil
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
