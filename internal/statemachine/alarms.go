package statemachine

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"
)

// Alert 为独立人类告警载荷（旁路 AgentKit；由本地告警通道直达维护者）。
type Alert struct {
	Level     string `json:"level"` // P0_CRITICAL | P1_MAJOR | P2_INFO
	ErrCode   string `json:"err_code"`
	ReleaseID string `json:"release_id,omitempty"`
	Message   string `json:"message"`
	Runbook   string `json:"runbook"` // runbooks/<ERR_CODE>.md 索引（OPS02）
	At        string `json:"at"`
}

// Alerter 为告警出口抽象。
type Alerter interface {
	Send(ctx context.Context, alert Alert) error
}

// OutboxAlerter 将告警原子追加至本地告警外发队列
// /var/lib/student-deployer/alerts.jsonl（交由独立发信通道消费；
// 不等待/不依赖星源 AgentKit 在线 —— DEP07/F09）。
type OutboxAlerter struct {
	Path string
}

// NewOutboxAlerter 构造队列告警器。
func NewOutboxAlerter(path string) *OutboxAlerter { return &OutboxAlerter{Path: path} }

// Send 以 O_APPEND + fsync 落一行告警 JSON。
func (a *OutboxAlerter) Send(ctx context.Context, alert Alert) error {
	alert.At = time.Now().UTC().Format(time.RFC3339Nano)
	if alert.Runbook == "" && alert.ErrCode != "" {
		alert.Runbook = "runbooks/" + alert.ErrCode + ".md"
	}
	raw, err := json.Marshal(alert)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(a.Path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Write(append(raw, '\n')); err != nil {
		return err
	}
	return f.Sync()
}

// sendAlarm 是 Machine 的统一告警出口：级别按错误码表推导，事件流同步留痕。
func (m *Machine) sendAlarm(ctx context.Context, releaseID, errCode, message string) {
	if m.Alerter == nil {
		return
	}
	alert := Alert{
		Level: alarmLevelFor(errCode), ErrCode: errCode, ReleaseID: releaseID, Message: message,
		At:      m.now().UTC().Format(time.RFC3339Nano),
		Runbook: "runbooks/" + errCode + ".md",
	}
	if err := m.Alerter.Send(ctx, alert); err != nil {
		_ = m.Events.Emit(m.Now(), releaseID, StepSendAlarm, EventStatusFailed, 0,
			errCode, "alarm outbox write failed: "+err.Error())
	} else {
		_ = m.Events.Emit(m.Now(), releaseID, StepSendAlarm, EventStatusSuccess, 0, "",
			fmt.Sprintf("alert %s/%s queued (runbook %s)", alert.Level, errCode, alert.Runbook))
	}
}
