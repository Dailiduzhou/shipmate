package builder

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// ProbeResponse 是一次端点探测结果。
type ProbeResponse struct {
	Status int
	Body   []byte
}

// Prober 对候选容器内部端点做黑盒探测（默认实现走普通 HTTP 客户端；
// 目标地址是隔离 docker 网络内的容器 IP，不属于对外拨号面）。
type Prober interface {
	Do(ctx context.Context, method, url string, timeout time.Duration) (ProbeResponse, error)
}

// MaxProbeBody 是单次探测响应体上限（1 MiB）。
const MaxProbeBody int64 = 1 << 20

// HTTPProber 是生产 Prober：禁用重定向跟随，限制响应体大小。
type HTTPProber struct{}

func (HTTPProber) Do(ctx context.Context, method, url string, timeout time.Duration) (ProbeResponse, error) {
	if timeout <= 0 {
		return ProbeResponse{}, fmt.Errorf("builder: probe timeout must be positive")
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, method, url, nil)
	if err != nil {
		return ProbeResponse{}, err
	}
	client := &http.Client{
		Timeout: timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return ProbeResponse{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxProbeBody+1))
	if err != nil {
		return ProbeResponse{}, err
	}
	if int64(len(body)) > MaxProbeBody {
		return ProbeResponse{}, fmt.Errorf("builder: probe body exceeds %d bytes", MaxProbeBody)
	}
	return ProbeResponse{Status: resp.StatusCode, Body: body}, nil
}

// verifyVersionPayload 断言 /version 返回 JSON 且包含预设字段，同时不回显环境变量。
func verifyVersionPayload(body []byte, fields []string) error {
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return fmt.Errorf("version payload is not JSON: %w", err)
	}
	for _, field := range fields {
		value, ok := payload[field]
		if !ok {
			return fmt.Errorf("version payload missing %q", field)
		}
		if text, isString := value.(string); isString && strings.TrimSpace(text) == "" {
			return fmt.Errorf("version payload field %q is empty", field)
		}
	}
	for _, leak := range []string{"DATABASE_URL", "POSTGRES_PASSWORD", "DB_PASSWORD", "PGPASSWORD"} {
		if strings.Contains(string(body), leak) {
			return fmt.Errorf("version payload echoes environment key %q", leak)
		}
	}
	return nil
}
