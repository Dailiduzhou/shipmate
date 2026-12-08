package sandbox

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// AgentGateway 描述 AgentKit 原生响应端点；Input 内嵌一个操作 JSON 字符串。
type AgentGateway struct {
	BaseURL string
	APIKey  string
	Model   string
}

func (g *AgentGateway) normalize() error {
	if g.BaseURL == "" {
		return fmt.Errorf("%w: agent gateway base url empty", ErrInvalidSpec)
	}
	if _, err := url.ParseRequestURI(g.BaseURL); err != nil {
		return fmt.Errorf("%w: agent gateway base url invalid: %v", ErrInvalidSpec, err)
	}
	g.BaseURL = strings.TrimSuffix(g.BaseURL, "/")
	if g.APIKey == "" {
		return fmt.Errorf("%w: agent gateway api key empty", ErrInvalidSpec)
	}
	if g.Model == "" {
		return fmt.Errorf("%w: agent gateway model empty", ErrInvalidSpec)
	}
	return nil
}

type kciGatewayEnvelope struct {
	Model string `json:"model"`
	Input string `json:"input"`
}

type kciGatewayBinary struct {
	BodyB64     string `json:"body_b64"`
	ContentType string `json:"content_type"`
}

func (c *KCIClient) postGateway(ctx context.Context, op, id string, payload []byte, binary bool) ([]byte, error) {
	operation := map[string]any{}
	if len(payload) > 0 {
		if err := json.Unmarshal(payload, &operation); err != nil {
			return nil, fmt.Errorf("encode agent gateway operation: %w", err)
		}
	}
	operation["op"] = op
	if id != "" {
		operation["sandbox_id"] = id
	}
	input, err := encodeJSON(operation)
	if err != nil {
		return nil, err
	}
	body, err := encodeJSON(kciGatewayEnvelope{Model: c.cfg.AgentGateway.Model, Input: string(input)})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.cfg.AgentGateway.BaseURL+"/v1/responses", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.cfg.AgentGateway.APIKey)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "buildexecd/1.0 (+shipmate sandbox control)")
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer drainClose(resp.Body)
	limit := int64(64 << 20)
	if binary {
		limit = 1536 << 20
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, fmt.Errorf("%w: agent gateway response too large", ErrSnapshotCorrupt)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("kci agent gateway %s: http %d %s", op, resp.StatusCode,
			c.sanitizeErrBody(string(raw)))
	}
	text, err := decodeAgentAssistant(raw, limit)
	if err != nil {
		return nil, err
	}
	if !binary {
		return []byte(text), nil
	}
	encoded, err := DecodeStrict[kciGatewayBinary](strings.NewReader(text), limit, "kci.gateway.binary")
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrSnapshotCorrupt, err)
	}
	raw, err = base64.StdEncoding.DecodeString(encoded.BodyB64)
	if err != nil {
		return nil, fmt.Errorf("%w: agent gateway binary body malformed", ErrSnapshotCorrupt)
	}
	return raw, nil
}

func decodeAgentAssistant(raw []byte, limit int64) (string, error) {
	doc, err := DecodeStrict[map[string]any](bytes.NewReader(raw), limit, "kci.gateway.response")
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrSnapshotCorrupt, err)
	}
	output, ok := doc["output"].([]any)
	if !ok {
		return "", fmt.Errorf("%w: agent gateway output missing", ErrSnapshotCorrupt)
	}
	for _, item := range output {
		message, ok := item.(map[string]any)
		if !ok || message["role"] != "assistant" {
			continue
		}
		content, ok := message["content"].([]any)
		if !ok {
			continue
		}
		var text strings.Builder
		for _, part := range content {
			block, ok := part.(map[string]any)
			if !ok {
				continue
			}
			value, ok := block["text"].(string)
			if ok {
				text.WriteString(value)
			}
		}
		if text.Len() > 0 {
			return text.String(), nil
		}
	}
	return "", fmt.Errorf("%w: agent gateway assistant text missing", ErrSnapshotCorrupt)
}
