package main

// alert.go — 标准化人类告警载荷（cmd/notifier/AGENTS.md §三.2）：必填字段 + runbook 索引 +
// 发送前统一脱敏；带超时重试与本地失败落盘兜底的 failover 发信管线。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Alert 标准告警载荷（对齐全局错误码字典与 student-ops/runbooks/<err_code>.md）。
type Alert struct {
	Timestamp   string `json:"timestamp"`
	Severity    string `json:"severity"`
	AppID       string `json:"app_id"`
	Environment string `json:"environment"`
	ReleaseID   string `json:"release_id"` // 主机级/会话级告警无发布上下文时为 "-"
	ErrCode     string `json:"err_code"`
	Summary     string `json:"summary"` // 已脱敏
	RunbookPath string `json:"runbook_path"`
}

// AlertIntake /v1/alerts 与 alert CLI 的入口 schema（严格解码，未知字段拒绝）。
// timestamp 可缺省（接收方补齐），runbook_path 由错误码派生不接受外部传入。
type AlertIntake struct {
	Timestamp   string `json:"timestamp"`
	Severity    string `json:"severity"` // 可缺省 → 按 err_code 默认级别
	AppID       string `json:"app_id"`
	Environment string `json:"environment"`
	ReleaseID   string `json:"release_id"`
	ErrCode     string `json:"err_code"`
	Summary     string `json:"summary"`
}

// NewAlert 校验入口 → 统一脱敏 → 派生时间戳与 runbook 索引。
func NewAlert(in AlertIntake) (*Alert, error) {
	if !validErrCode(in.ErrCode) {
		return nil, fmt.Errorf("invalid err_code %q", in.ErrCode)
	}
	sev := Severity(in.Severity)
	if in.Severity == "" {
		sev = defaultSeverity(in.ErrCode)
	} else if !sev.Valid() {
		return nil, fmt.Errorf("invalid severity %q (P0_CRITICAL|P1_HIGH|P2_WARN)", in.Severity)
	}
	if in.AppID == "" || in.Environment == "" {
		return nil, fmt.Errorf("app_id and environment are required")
	}
	if len(in.AppID) > 64 || len(in.Environment) > 64 || len(in.ReleaseID) > 128 {
		return nil, fmt.Errorf("app_id/environment/release_id length exceeded")
	}
	if strings.TrimSpace(in.Summary) == "" {
		return nil, fmt.Errorf("summary is required")
	}
	ts := in.Timestamp
	if ts == "" {
		ts = NowRFC3339()
	} else if _, err := time.Parse(time.RFC3339, ts); err != nil {
		return nil, fmt.Errorf("invalid timestamp %q (RFC3339)", in.Timestamp)
	}
	releaseID := in.ReleaseID
	if releaseID == "" {
		releaseID = "-"
	}
	return &Alert{
		Timestamp:   ts,
		Severity:    string(sev),
		AppID:       StripControlChars(in.AppID),
		Environment: StripControlChars(in.Environment),
		ReleaseID:   StripControlChars(releaseID),
		ErrCode:     in.ErrCode,
		Summary:     RedactSummary(in.Summary, 2000),
		RunbookPath: runbookPath(in.ErrCode),
	}, nil
}

// ID 返回确定性短 ID（日志与落盘文件名用）。
func (a *Alert) ID() string {
	h := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%s|%s|%s", a.Timestamp, a.ErrCode, a.ReleaseID, a.AppID, a.Summary)))
	return hex.EncodeToString(h[:])[:12]
}

// RenderText 统一多行文本渲染（飞书 text / 钉钉与企微 markdown 通用）。
func (a *Alert) RenderText() string {
	var b strings.Builder
	fmt.Fprintf(&b, "[同舟告警][%s] %s\n", a.Severity, a.ErrCode)
	fmt.Fprintf(&b, "app_id: %s\n", a.AppID)
	fmt.Fprintf(&b, "environment: %s\n", a.Environment)
	fmt.Fprintf(&b, "release_id: %s\n", a.ReleaseID)
	fmt.Fprintf(&b, "err_code: %s\n", a.ErrCode)
	fmt.Fprintf(&b, "runbook_path: %s\n", a.RunbookPath)
	fmt.Fprintf(&b, "summary: %s\n", a.Summary)
	fmt.Fprintf(&b, "timestamp: %s", a.Timestamp)
	return b.String()
}

// RenderEmail 渲染 RFC 5322 邮件（正文经脱敏）。
func (a *Alert) RenderEmail(from string, to []string) string {
	subject := fmt.Sprintf("[同舟告警][%s] %s app=%s env=%s", a.Severity, a.ErrCode, a.AppID, a.Environment)
	var b strings.Builder
	fmt.Fprintf(&b, "From: %s\r\n", from)
	fmt.Fprintf(&b, "To: %s\r\n", strings.Join(to, ", "))
	fmt.Fprintf(&b, "Subject: %s\r\n", subject)
	fmt.Fprintf(&b, "Date: %s\r\n", time.Now().Format(time.RFC1123Z))
	fmt.Fprintf(&b, "MIME-Version: 1.0\r\n")
	fmt.Fprintf(&b, "Content-Type: text/plain; charset=UTF-8\r\n\r\n")
	b.WriteString(a.RenderText())
	b.WriteString("\r\n")
	return b.String()
}

// Alerter failover 发信器：按通道顺序尝试（每通道 attempts 次超时重试），
// 全部失败后落盘兜底（spool），由 serve 循环或 --flush-spool 补投。
type Alerter struct {
	channels  []Channel
	spool     *AlertSpool
	log       *slog.Logger
	attempts  int
	timeout   time.Duration
	backoffs  []time.Duration
	maxAgeSec int64
}

func NewAlerter(cfg *Config, log *slog.Logger) (*Alerter, error) {
	spoolDir := filepath.Join(cfg.StateDir, defaultSpoolSubdir, "alerts")
	deadDir := filepath.Join(cfg.StateDir, defaultSpoolSubdir, "dead")
	if err := os.MkdirAll(spoolDir, 0o700); err != nil {
		return nil, fmt.Errorf("create spool dir: %w", err)
	}
	if err := os.MkdirAll(deadDir, 0o700); err != nil {
		return nil, fmt.Errorf("create dead dir: %w", err)
	}
	backs := make([]time.Duration, 0, len(cfg.Delivery.BackoffSeconds))
	for _, s := range cfg.Delivery.BackoffSeconds {
		backs = append(backs, time.Duration(s)*time.Second)
	}
	return &Alerter{
		channels:  BuildChannels(&cfg.Channels, time.Duration(cfg.Delivery.TimeoutSeconds)*time.Second),
		spool:     &AlertSpool{dir: spoolDir, deadDir: deadDir},
		log:       log,
		attempts:  cfg.Delivery.Attempts,
		timeout:   time.Duration(cfg.Delivery.TimeoutSeconds) * time.Second,
		backoffs:  backs,
		maxAgeSec: int64(cfg.Delivery.MaxSpoolAgeHours) * 3600,
	}, nil
}

// Dispatch 派发一条告警：返回 status（sent | spooled）与持久化失败时的错误。
// 任何通道成功即返回 sent；全通道耗尽即落盘 spool（必达兜底），落盘失败返回 ErrAlertSpoolFailed。
func (al *Alerter) Dispatch(ctx context.Context, a *Alert) (string, error) {
	for _, ch := range al.channels {
		for attempt := 0; attempt < al.attempts; attempt++ {
			err := ch.Send(ctx, a)
			if err == nil {
				al.log.Info("alert sent", "alert_id", a.ID(), "channel", ch.Name(), "err_code", a.ErrCode, "severity", a.Severity)
				return "sent", nil
			}
			al.log.Warn("channel attempt failed", "alert_id", a.ID(), "channel", ch.Name(), "attempt", attempt+1, "error", RedactText(err.Error()))
			if ctx.Err() != nil {
				break // 调用方超时预算耗尽，立即转落盘
			}
			if wait := backoffFor(al.backoffs, attempt); wait > 0 && attempt < al.attempts-1 {
				select {
				case <-time.After(wait):
				case <-ctx.Done():
				}
			}
		}
	}
	if err := al.spool.Put(a); err != nil {
		return "", fmt.Errorf("%s: %w", ErrAlertSpoolFailed, err)
	}
	al.log.Warn("alert spooled after channel failures", "alert_id", a.ID(), "err_code", a.ErrCode)
	return "spooled", nil
}

// DrainSpool 补投落盘告警：成功一条删一条；超龄转 dead 并记录。
func (al *Alerter) DrainSpool(ctx context.Context) (sent, remaining, dead int) {
	items, err := al.spool.List()
	if err != nil {
		al.log.Error("spool list failed", "error", err.Error())
		return 0, 0, 0
	}
	now := time.Now().Unix()
	for _, item := range items {
		if al.maxAgeSec > 0 && now-item.Alert.TimestampUnix() > al.maxAgeSec {
			if err := al.spool.MoveDead(item); err != nil {
				al.log.Error("spool move-dead failed", "error", err.Error())
				remaining++
			} else {
				dead++
				al.log.Error("spooled alert expired to dead-letter", "alert_id", item.Alert.ID(), "err_code", item.Alert.ErrCode)
			}
			continue
		}
		delivered := false
		for _, ch := range al.channels {
			for attempt := 0; attempt < al.attempts && !delivered; attempt++ {
				if err := ch.Send(ctx, item.Alert); err == nil {
					delivered = true
					al.log.Info("spooled alert delivered", "alert_id", item.Alert.ID(), "channel", ch.Name(), "err_code", item.Alert.ErrCode)
				} else if attempt == al.attempts-1 {
					al.log.Warn("spool retry failed", "channel", ch.Name(), "error", RedactText(err.Error()))
				}
				if ctx.Err() != nil {
					break
				}
			}
			if delivered || ctx.Err() != nil {
				break
			}
		}
		if delivered {
			_ = al.spool.Remove(item)
			sent++
		} else {
			remaining++
		}
		if ctx.Err() != nil {
			break
		}
	}
	return sent, remaining, dead
}

func backoffFor(backoffs []time.Duration, attempt int) time.Duration {
	if attempt < len(backoffs) {
		return backoffs[attempt]
	}
	if len(backoffs) > 0 {
		return backoffs[len(backoffs)-1]
	}
	return 0
}

// TimestampUnix 解析载荷时间戳（容错回退创建时间）。
func (a *Alert) TimestampUnix() int64 {
	if ts, err := time.Parse(time.RFC3339, a.Timestamp); err == nil {
		return ts.Unix()
	}
	return time.Now().Unix()
}
