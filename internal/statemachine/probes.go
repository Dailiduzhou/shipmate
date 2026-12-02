package statemachine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// VersionInfo 为 /version 端点载荷（student-app 契约）。
type VersionInfo struct {
	AppID     string `json:"app_id"`
	SourceSha string `json:"source_sha"`
	BuildID   string `json:"build_id"`
}

// ProbeFailureKind 区分“应用拒绝服务(503)”与“连接不可达/容器死亡”，
// 是 ERR_DEPENDENCY_DB_DOWN 判定的依据：共享 DB 断连时 readyz 由
// 健康检查（db ping 失败）返回 503 而非连接拒绝。
type ProbeFailureKind string

const (
	ProbeOK          ProbeFailureKind = ""
	ProbeUnhealthy   ProbeFailureKind = "unhealthy"   // HTTP 503：进程活着，依赖（DB）不就绪
	ProbeUnreachable ProbeFailureKind = "unreachable" // 连接拒绝/超时/非 503：进程或链路死亡
	ProbeWrongBody   ProbeFailureKind = "wrong_body"  // 响应内容不符（source_sha/version 不匹配等）
)

// ProbeError 携带失败分类的探针错误。
type ProbeError struct {
	Kind   ProbeFailureKind
	Detail string
}

func (e *ProbeError) Error() string { return string(e.Kind) + ": " + e.Detail }

// probeKind 提取错误分类。
func probeKind(err error) ProbeFailureKind {
	var pe *ProbeError
	if errors.As(err, &pe) {
		return pe.Kind
	}
	return ProbeUnreachable
}

// Prober 抽象槽位/外部入口探针：宿主本地槽位走 127.0.0.1:port，
// 真实外部入口走 profile.conf 的 external_url。
type Prober interface {
	LocalReady(ctx context.Context, slot Slot) error
	LocalVersion(ctx context.Context, slot Slot) (VersionInfo, error)
	LocalSmoke(ctx context.Context, slot Slot) error
	LocalRead(ctx context.Context, slot Slot) error
	ExternalReady(ctx context.Context) error
	ExternalVersion(ctx context.Context) (VersionInfo, error)
	ExternalBusinessWrite(ctx context.Context) error
	ExternalBusinessRead(ctx context.Context) error
	ExternalInternalBlocked(ctx context.Context) error
}

// HTTPProber 为生产探针实现。
type HTTPProber struct {
	ExternalBaseURL func() (string, error)
	SlotPort        func(Slot) int // 槽位回环端口（验收注入独立端口；nil 用生产默认）
	Client          *http.Client
	Logf            func(format string, args ...any)
}

// NewHTTPProber 构造探针；externalBase 由调用方绑定 caddyctl Profile。
func NewHTTPProber(externalBase func() (string, error), timeout time.Duration) *HTTPProber {
	return &HTTPProber{
		ExternalBaseURL: externalBase,
		Client:          &http.Client{Timeout: timeout},
	}
}

func (p *HTTPProber) localBase(slot Slot) string {
	port := slot.Port()
	if p.SlotPort != nil {
		port = p.SlotPort(slot)
	}
	return fmt.Sprintf("http://127.0.0.1:%d", port)
}

func (p *HTTPProber) do(ctx context.Context, url, method, contentType string, body []byte) (*http.Response, []byte, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, rd)
	if err != nil {
		return nil, nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := p.Client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return resp, nil, err
	}
	return resp, raw, nil
}

// expectStatus 将 HTTP 状态归类为探错：503 → Unhealthy，其余非 2xx → Unreachable。
func expectStatus(resp *http.Response, want2xx bool, detail string) error {
	switch {
	case resp.StatusCode == http.StatusServiceUnavailable:
		return &ProbeError{Kind: ProbeUnhealthy, Detail: fmt.Sprintf("%s: 503 service unavailable", detail)}
	case want2xx && resp.StatusCode >= 200 && resp.StatusCode <= 299:
		return nil
	case !want2xx:
		return nil
	case resp.StatusCode >= 500:
		return &ProbeError{Kind: ProbeUnhealthy, Detail: fmt.Sprintf("%s: status %d", detail, resp.StatusCode)}
	default:
		return &ProbeError{Kind: ProbeUnreachable, Detail: fmt.Sprintf("%s: unexpected status %d", detail, resp.StatusCode)}
	}
}

func (p *HTTPProber) LocalReady(ctx context.Context, slot Slot) error {
	resp, _, err := p.do(ctx, p.localBase(slot)+"/readyz", http.MethodGet, "", nil)
	if err != nil {
		return &ProbeError{Kind: ProbeUnreachable, Detail: "local /readyz: " + err.Error()}
	}
	return expectStatus(resp, true, "local /readyz "+string(slot))
}

func (p *HTTPProber) LocalVersion(ctx context.Context, slot Slot) (VersionInfo, error) {
	return p.getJSONVersion(ctx, p.localBase(slot)+"/version", "local /version "+string(slot))
}

func (p *HTTPProber) LocalSmoke(ctx context.Context, slot Slot) error {
	resp, _, err := p.do(ctx, p.localBase(slot)+"/internal/smoke", http.MethodPost, "application/json", []byte(`{"probe_id":"deployer"}`))
	if err != nil {
		return &ProbeError{Kind: ProbeUnreachable, Detail: "local /internal/smoke: " + err.Error()}
	}
	return expectStatus(resp, true, "local /internal/smoke "+string(slot))
}

func (p *HTTPProber) LocalRead(ctx context.Context, slot Slot) error {
	resp, _, err := p.do(ctx, p.localBase(slot)+"/api/v1/tasks", http.MethodGet, "", nil)
	if err != nil {
		return &ProbeError{Kind: ProbeUnreachable, Detail: "local business read: " + err.Error()}
	}
	return expectStatus(resp, true, "local business read "+string(slot))
}

func (p *HTTPProber) externalBase() (string, error) {
	if p.ExternalBaseURL == nil {
		return "", &ProbeError{Kind: ProbeWrongBody, Detail: "external entry URL not configured"}
	}
	base, err := p.ExternalBaseURL()
	if err != nil {
		return "", err
	}
	if base == "" {
		return "", &ProbeError{Kind: ProbeWrongBody, Detail: "profile.conf missing external_url"}
	}
	return strings.TrimRight(base, "/"), nil
}

func (p *HTTPProber) ExternalReady(ctx context.Context) error {
	base, err := p.externalBase()
	if err != nil {
		return err
	}
	resp, _, err := p.do(ctx, base+"/readyz", http.MethodGet, "", nil)
	if err != nil {
		return &ProbeError{Kind: ProbeUnreachable, Detail: "external /readyz: " + err.Error()}
	}
	return expectStatus(resp, true, "external /readyz")
}

func (p *HTTPProber) ExternalVersion(ctx context.Context) (VersionInfo, error) {
	base, err := p.externalBase()
	if err != nil {
		return VersionInfo{}, err
	}
	return p.getJSONVersion(ctx, base+"/version", "external /version")
}

func (p *HTTPProber) ExternalBusinessWrite(ctx context.Context) error {
	base, err := p.externalBase()
	if err != nil {
		return err
	}
	// 载荷必须匹配 student-app 的严格解码契约（DisallowUnknownFields，
	// 见 student-app/internal/httpapi/tasks.go decodeStrict）：额外的
	// probe_id 字段会让 POST /api/v1/tasks 直接 400，切流后外部复验必然失败。
	// 探针身份通过 title 携带（1–200 字符约束内）。
	payload, _ := json.Marshal(map[string]string{
		"title": fmt.Sprintf("shipmate-deployer-probe-%d", time.Now().UnixNano()),
	})
	resp, _, err := p.do(ctx, base+"/api/v1/tasks", http.MethodPost, "application/json", payload)
	if err != nil {
		return &ProbeError{Kind: ProbeUnreachable, Detail: "external business write: " + err.Error()}
	}
	return expectStatus(resp, true, "external business write")
}

func (p *HTTPProber) ExternalBusinessRead(ctx context.Context) error {
	base, err := p.externalBase()
	if err != nil {
		return err
	}
	resp, _, err := p.do(ctx, base+"/api/v1/tasks", http.MethodGet, "", nil)
	if err != nil {
		return &ProbeError{Kind: ProbeUnreachable, Detail: "external business read: " + err.Error()}
	}
	return expectStatus(resp, true, "external business read")
}

// ExternalInternalBlocked 要求经真实外部入口访问 /internal/smoke 恰好 403。
func (p *HTTPProber) ExternalInternalBlocked(ctx context.Context) error {
	base, err := p.externalBase()
	if err != nil {
		return err
	}
	resp, _, err := p.do(ctx, base+"/internal/smoke", http.MethodPost, "application/json", []byte(`{"probe_id":"deployer"}`))
	if err != nil {
		return &ProbeError{Kind: ProbeUnreachable, Detail: "external /internal/smoke: " + err.Error()}
	}
	switch resp.StatusCode {
	case http.StatusForbidden:
		return nil
	case http.StatusOK:
		return &ProbeError{Kind: ProbeWrongBody, Detail: "FATAL: external /internal/smoke returned 200 (Caddy internal ban missing)"}
	default:
		return &ProbeError{Kind: ProbeUnreachable, Detail: fmt.Sprintf("external /internal/smoke: status %d", resp.StatusCode)}
	}
}

func (p *HTTPProber) getJSONVersion(ctx context.Context, url, detail string) (VersionInfo, error) {
	resp, raw, err := p.do(ctx, url, http.MethodGet, "", nil)
	if err != nil {
		return VersionInfo{}, &ProbeError{Kind: ProbeUnreachable, Detail: detail + ": " + err.Error()}
	}
	if err := expectStatus(resp, true, detail); err != nil {
		return VersionInfo{}, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var v VersionInfo
	if err := dec.Decode(&v); err != nil {
		return VersionInfo{}, &ProbeError{Kind: ProbeWrongBody, Detail: detail + " decode: " + err.Error()}
	}
	if v.SourceSha == "" {
		return VersionInfo{}, &ProbeError{Kind: ProbeWrongBody, Detail: detail + " missing source_sha"}
	}
	return v, nil
}
