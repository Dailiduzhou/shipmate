package main

// wakeclient.go — 星源 AgentEngine 恢复客户端：串行唤醒原 session_id（/v1/responses + ksadk_resume）。
//
// 语义隔离硬约束（cmd/notifier/AGENTS.md §二.3）：CI 事件通知仅能触发 ci_self_heal 分支，
// 协议上严禁映射为 MCP 人工审批通过信号 —— 本客户端唯一可发送的 branch 常量即 WakeBranchCiSelfHeal，
// 不存在也不接受任何审批语义字段；该不变量由 webhook_test.go 断言固化。

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

// WakeBranchCiSelfHeal notifier 唯一可写发的恢复分支。
const WakeBranchCiSelfHeal = "ci_self_heal"

// WakeRequest 恢复请求体（脱敏后事件元数据：run_id、head_sha）。
type WakeRequest struct {
	SessionID string    `json:"session_id"`
	Resume    string    `json:"resume"` // 固定 ksadk_resume
	Branch    string    `json:"branch"` // 固定 ci_self_heal
	Reason    string    `json:"reason"` // 触发原因，固定 ci_failure
	Event     WakeEvent `json:"event"`
}

type WakeEvent struct {
	DeliveryID   string `json:"delivery_id"`
	RunID        int64  `json:"run_id"`
	WorkflowID   int64  `json:"workflow_id"`
	WorkflowPath string `json:"workflow_path,omitempty"`
	HeadSHA      string `json:"head_sha"`
	PRNumber     int    `json:"pr_number"`
	RepoID       int64  `json:"repo_id"`
	RepoFullName string `json:"repo_full_name,omitempty"`
	Conclusion   string `json:"conclusion"`
}

func newWakeRequest(sess SessionState, ev CIEvent, deliveryID string) WakeRequest {
	return WakeRequest{
		SessionID: sess.SessionID,
		Resume:    "ksadk_resume",
		Branch:    WakeBranchCiSelfHeal,
		Reason:    "ci_failure",
		Event: WakeEvent{
			DeliveryID:   StripControlChars(deliveryID),
			RunID:        ev.RunID,
			WorkflowID:   ev.WorkflowID,
			WorkflowPath: ev.WorkflowPath,
			HeadSHA:      ev.HeadSHA,
			PRNumber:     sess.PRNumber,
			RepoID:       ev.RepoID,
			RepoFullName: RedactText(sess.RepoFullName),
			Conclusion:   ev.Conclusion,
		},
	}
}

type WakeClient struct {
	endpoint  string // 完整恢复接口 URL（endpoint + resume_path）
	authToken string
	client    *http.Client
}

func NewWakeClient(cfg *AgentEngineConfig) *WakeClient {
	return &WakeClient{
		endpoint:  cfg.Endpoint + cfg.ResumePath,
		authToken: cfg.AuthToken,
		client:    &http.Client{Timeout: time.Duration(cfg.TimeoutSeconds) * time.Second},
	}
}

// Wake 调用恢复接口；仅 2xx 视为唤醒成功。
func (w *WakeClient) Wake(ctx context.Context, req WakeRequest) error {
	body, err := json.Marshal(req)
	if err != nil {
		return err
	}
	c := w.client
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.Timeout)
		defer cancel()
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, w.endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	hreq.Header.Set("Content-Type", "application/json")
	if w.authToken != "" {
		hreq.Header.Set("Authorization", "Bearer "+w.authToken)
	}
	resp, err := c.Do(hreq)
	if err != nil {
		return fmt.Errorf("agent engine unreachable: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 16*1024))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("agent engine returned http %d", resp.StatusCode)
	}
	return nil
}
