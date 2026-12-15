package builder

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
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

var (
	pipArchive = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*\.(whl|tar\.gz)$`)
	npmArchive = regexp.MustCompile(`^/(?:[A-Za-z0-9._-]+/)*(?:@([A-Za-z0-9._-]+)/)?[A-Za-z0-9._-]+/-/([A-Za-z0-9][A-Za-z0-9._-]*\.tgz)$`)
)

func publicArchiveURL(artifact PreloadArtifact) *url.URL {
	u, err := url.Parse(artifact.URL)
	if err != nil || u.Scheme != "https" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		strings.Contains(u.Path, "..") || strings.HasSuffix(u.Path, "/") || strings.Contains(strings.ToLower(u.RawPath), "%2f") {
		return nil
	}
	return u
}

func pipWheelName(artifact PreloadArtifact) string {
	u := publicArchiveURL(artifact)
	if u == nil {
		return ""
	}
	switch u.Host {
	case "files.pythonhosted.org", "pypi.tuna.tsinghua.edu.cn", "mirrors.aliyun.com", "mirrors.cloud.tencent.com", "pypi.org":
		if name := path.Base(u.Path); pipArchive.MatchString(name) {
			return name
		}
	}
	return ""
}

func npmTarballName(artifact PreloadArtifact) string {
	u := publicArchiveURL(artifact)
	if u == nil {
		return ""
	}
	switch u.Host {
	case "registry.npmjs.org", "registry.npmmirror.com", "mirrors.cloud.tencent.com", "mirrors.huaweicloud.com":
		match := npmArchive.FindStringSubmatch(u.Path)
		if match == nil {
			return ""
		}
		if match[1] != "" {
			return match[1] + "__" + match[2]
		}
		return match[2]
	}
	return ""
}

func (e *Executor) hasPipWheelhouse() bool {
	for _, artifact := range e.cfg.Predownloads {
		if pipWheelName(artifact) != "" {
			return true
		}
	}
	return false
}

func (e *Executor) hasNpmTarballs() bool {
	for _, artifact := range e.cfg.Predownloads {
		if npmTarballName(artifact) != "" {
			return true
		}
	}
	return false
}

// 保留目录必须新建，仅对本次作业内同名同摘要的链接去重。
func (e *Executor) linkPredownloads(root, dir string, nameOf func(PreloadArtifact) string) error {
	if err := os.Mkdir(dir, 0o700); err != nil {
		return err
	}
	linked := make(map[string]string)
	for _, artifact := range e.cfg.Predownloads {
		name := nameOf(artifact)
		if name == "" {
			continue
		}
		if digest, ok := linked[name]; ok {
			if digest != artifact.SHA256 {
				return fmt.Errorf("predownload filename collision: %s", name)
			}
			continue
		}
		dst := filepath.Join(dir, name)
		if parent := filepath.Dir(dst); parent != dir {
			if err := os.MkdirAll(parent, 0o700); err != nil {
				return err
			}
		}
		if err := os.Link(filepath.Join(root, artifact.SHA256), dst); err != nil {
			return err
		}
		linked[name] = artifact.SHA256
	}
	return nil
}

func (e *Executor) predownloadStage(j *job) error {
	if len(e.cfg.Predownloads) == 0 && len(e.cfg.OCIImages) == 0 {
		return nil
	}
	root := filepath.Join(j.dir, "content")
	if err := os.MkdirAll(root, 0o700); err != nil {
		return err
	}
	if len(e.cfg.Predownloads) > 0 {
		if err := ensurePreloadCacheDir(e.cfg.PreloadCacheDir); err != nil {
			return err
		}
	}
	for _, artifact := range e.cfg.Predownloads {
		target := filepath.Join(root, artifact.SHA256)
		if _, err := os.Stat(target); err == nil {
			continue
		}
		if err := materializePreload(j.ctx, e.cfg.EgressProxy, artifact, -1, target, e.cfg.PreloadCacheDir, false); err != nil {
			return err
		}
	}
	if e.hasModuleProxy() {
		if err := e.linkPredownloads(root, filepath.Join(j.dir, "context", ".shipmate-goproxy"), modulePath); err != nil {
			return err
		}
	}
	if e.hasPipWheelhouse() {
		if err := e.linkPredownloads(root, filepath.Join(j.dir, "context", ".shipmate-pip-wheels"), pipWheelName); err != nil {
			return err
		}
	}
	if e.hasNpmTarballs() {
		if err := e.linkPredownloads(root, filepath.Join(j.dir, "context", ".shipmate-npm-tarballs"), npmTarballName); err != nil {
			return err
		}
	}
	for _, image := range e.cfg.OCIImages {
		dir := filepath.Join(j.dir, "oci-images", image.Manifest.SHA256)
		if err := WriteOCIImageLayoutWithCache(j.ctx, dir, image, e.cfg.EgressProxy, e.cfg.PreloadCacheDir); err != nil {
			return err
		}
	}
	return nil
}

func doPreloadRequest(ctx context.Context, proxy *EgressProxy, artifact PreloadArtifact, authorization string) (*responseCapture, error) {
	var capture responseCapture
	var err error
	capture.header, capture.status, err = streamPreloadResponse(ctx, proxy, artifact, authorization, &capture.body)
	return &capture, err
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
	if err := proxy.serveRequest(capture, req); err != nil {
		return nil, 0, fmt.Errorf("predownload sha256:%s transfer failed", artifact.SHA256)
	}
	return capture.header, capture.status, nil
}

func materializePreload(ctx context.Context, proxy *EgressProxy, artifact PreloadArtifact, expectedSize int64, target, cacheDir string, registry bool) error {
	var cachePath string
	if cacheDir != "" {
		cachePath = filepath.Join(cacheDir, artifact.SHA256)
		hit, err := materializeFromCache(cachePath, target, artifact.SHA256, expectedSize)
		if err != nil || hit {
			return err
		}
	}
	return writePreloadFile(target, cachePath, func(tmp *os.File) error {
		return streamPreloadArtifactToFile(ctx, proxy, artifact, expectedSize, tmp, registry)
	})
}

// 仅 Registry 请求处理 Bearer 挑战。重试前清空 401 响应和摘要。
func streamPreloadArtifactToFile(ctx context.Context, proxy *EgressProxy, artifact PreloadArtifact, expectedSize int64, tmp *os.File, registry bool) error {
	h := sha256.New()
	sink := io.MultiWriter(tmp, h)
	header, status, err := streamPreloadResponse(ctx, proxy, artifact, "", sink)
	if err != nil {
		return err
	}
	if registry && status == http.StatusUnauthorized {
		token, err := fetchRegistryToken(ctx, proxy, header.Get("WWW-Authenticate"))
		if err != nil {
			return err
		}
		if err := tmp.Truncate(0); err != nil {
			return err
		}
		if _, err := tmp.Seek(0, io.SeekStart); err != nil {
			return err
		}
		h.Reset()
		_, status, err = streamPreloadResponse(ctx, proxy, artifact, "Bearer "+token, sink)
		if err != nil {
			return err
		}
	}
	if status != http.StatusOK {
		return fmt.Errorf("predownload sha256:%s returned HTTP %d", artifact.SHA256, status)
	}
	if expectedSize >= 0 {
		size, err := tmp.Seek(0, io.SeekCurrent)
		if err != nil {
			return err
		}
		if size != expectedSize {
			return fmt.Errorf("predownload sha256:%s size mismatch: got %d want %d", artifact.SHA256, size, expectedSize)
		}
	}
	if fmt.Sprintf("%x", h.Sum(nil)) != artifact.SHA256 {
		return fmt.Errorf("predownload digest mismatch for sha256:%s", artifact.SHA256)
	}
	return nil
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
	return writePreloadFile(target, "", func(tmp *os.File) error {
		_, err := tmp.Write(data)
		return err
	})
}
