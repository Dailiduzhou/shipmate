package main

// channels.go — 独立人类告警发信通道：飞书 / 钉钉 / 企业微信 Webhook 机器人与 SMTP 邮件。
// 全部直连外部通道配置，不经星源 AgentKit、不经 Broker（cmd/notifier/AGENTS.md §三.1 零 AgentKit 依赖）。

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/smtp"
	"net/url"
	"strings"
	"time"
)

// Channel 单一告警发信通道。
type Channel interface {
	Name() string
	Send(ctx context.Context, a *Alert) error
}

// BuildChannels 按固定顺序装配已启用通道（failover 链）。
func BuildChannels(cfg *ChannelsConfig, timeout time.Duration) []Channel {
	var out []Channel
	if f := cfg.Feishu; f != nil && f.Enabled {
		out = append(out, &feishuChannel{cfg: f, timeout: timeout})
	}
	if d := cfg.DingTalk; d != nil && d.Enabled {
		out = append(out, &dingtalkChannel{cfg: d, timeout: timeout})
	}
	if w := cfg.Wecom; w != nil && w.Enabled {
		out = append(out, &wecomChannel{cfg: w, timeout: timeout})
	}
	if s := cfg.SMTP; s != nil && s.Enabled {
		out = append(out, &smtpChannel{cfg: s, timeout: timeout})
	}
	return out
}

// postJSON 通用 JSON POST：非 2xx 或业务码非 0 均视为投递失败。
func postJSON(ctx context.Context, urlStr string, payload []byte, timeout time.Duration) error {
	localCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(localCtx, http.MethodPost, urlStr, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("http %d from channel endpoint", resp.StatusCode)
	}
	return checkChannelCode(body)
}

// checkChannelCode 判定飞书/钉钉/企微 body 内业务码：StatusCode/code/errcode 任一存在且非 0 即失败。
func checkChannelCode(body []byte) error {
	var reply struct {
		StatusCode *int `json:"StatusCode"`
		Code       *int `json:"code"`
		ErrCode    *int `json:"errcode"`
	}
	if err := json.Unmarshal(body, &reply); err != nil {
		return nil // 非标准响应体时以 HTTP 状态判定，不因格式宽容误伤
	}
	for _, c := range []*int{reply.StatusCode, reply.Code, reply.ErrCode} {
		if c != nil && *c != 0 {
			return fmt.Errorf("channel endpoint returned code %d", *c)
		}
	}
	return nil
}

// ---- 飞书自定义机器人 ----

type feishuChannel struct {
	cfg     *FeishuChannelConfig
	timeout time.Duration
}

func (c *feishuChannel) Name() string { return "feishu" }

func (c *feishuChannel) Send(ctx context.Context, a *Alert) error {
	ts := time.Now().Unix()
	payload := map[string]any{
		"timestamp": ts,
		"msg_type":  "text",
		"content":   map[string]string{"text": a.RenderText()},
	}
	if c.cfg.Secret != "" {
		// 飞书加签：sign = base64(hmac_sha256("<ts>\n<secret>", ""))。
		mac := hmac.New(sha256.New, []byte(fmt.Sprintf("%d\n%s", ts, c.cfg.Secret)))
		payload["sign"] = base64.StdEncoding.EncodeToString(mac.Sum(nil))
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return postJSON(ctx, c.cfg.WebhookURL, raw, c.timeout)
}

// ---- 钉钉自定义机器人 ----

type dingtalkChannel struct {
	cfg     *DingtalkChannelConfig
	timeout time.Duration
}

func (c *dingtalkChannel) Name() string { return "dingtalk" }

func (c *dingtalkChannel) Send(ctx context.Context, a *Alert) error {
	target := c.cfg.WebhookURL
	if c.cfg.Secret != "" {
		// 钉钉加签：hmac_sha256(secret, "<ts>\n<secret>") → base64 → URL 编码附加查询参数。
		ts := time.Now().UnixMilli()
		mac := hmac.New(sha256.New, []byte(c.cfg.Secret))
		mac.Write([]byte(fmt.Sprintf("%d\n%s", ts, c.cfg.Secret)))
		sep := "?"
		if strings.Contains(target, "?") {
			sep = "&"
		}
		target = fmt.Sprintf("%s%stimestamp=%d&sign=%s", target, sep, ts, url.QueryEscape(base64.StdEncoding.EncodeToString(mac.Sum(nil))))
	}
	payload := map[string]any{
		"msgtype": "markdown",
		"markdown": map[string]string{
			"title": fmt.Sprintf("[%s] %s", a.Severity, a.ErrCode),
			"text":  a.RenderText(),
		},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return postJSON(ctx, target, raw, c.timeout)
}

// ---- 企业微信群机器人 ----

type wecomChannel struct {
	cfg     *WecomChannelConfig
	timeout time.Duration
}

func (c *wecomChannel) Name() string { return "wecom" }

func (c *wecomChannel) Send(ctx context.Context, a *Alert) error {
	payload := map[string]any{
		"msgtype": "markdown",
		"markdown": map[string]string{
			"content": a.RenderText(),
		},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return postJSON(ctx, c.cfg.WebhookURL, raw, c.timeout)
}

// ---- SMTP 邮件通道 ----

type smtpChannel struct {
	cfg     *SMTPChannelConfig
	timeout time.Duration
}

func (c *smtpChannel) Name() string { return "smtp" }

func (c *smtpChannel) Send(ctx context.Context, a *Alert) error {
	cfg := c.cfg
	addr := net.JoinHostPort(cfg.Host, fmt.Sprintf("%d", cfg.Port))
	d := net.Dialer{Timeout: c.timeout}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("smtp dial: %w", err)
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	} else {
		_ = conn.SetDeadline(time.Now().Add(c.timeout))
	}
	client, err := smtp.NewClient(conn, cfg.Host)
	if err != nil {
		conn.Close()
		return fmt.Errorf("smtp client: %w", err)
	}
	defer client.Close()
	if cfg.StartTLS != nil && *cfg.StartTLS {
		if ok, _ := client.Extension("STARTTLS"); ok {
			if err := client.StartTLS(&tls.Config{ServerName: cfg.Host}); err != nil {
				return fmt.Errorf("smtp starttls: %w", err)
			}
		}
	}
	if cfg.Username != "" && cfg.Password != "" {
		if ok, _ := client.Extension("AUTH"); ok {
			if err := client.Auth(smtp.PlainAuth("", cfg.Username, cfg.Password, cfg.Host)); err != nil {
				return fmt.Errorf("smtp auth: %w", err)
			}
		}
	}
	if err := client.Mail(cfg.From); err != nil {
		return fmt.Errorf("smtp mail from: %w", err)
	}
	for _, to := range cfg.To {
		if err := client.Rcpt(to); err != nil {
			return fmt.Errorf("smtp rcpt %s: %w", to, err)
		}
	}
	w, err := client.Data()
	if err != nil {
		return fmt.Errorf("smtp data: %w", err)
	}
	msg := a.RenderEmail(cfg.From, cfg.To)
	if _, err := w.Write([]byte(msg)); err != nil {
		w.Close()
		return fmt.Errorf("smtp write body: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("smtp close data: %w", err)
	}
	return client.Quit()
}
