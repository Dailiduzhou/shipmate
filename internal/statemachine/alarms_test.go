package statemachine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Dailiduzhou/shipmate/internal/releaseauth"
)

// 生产装配（cmd/deployer）不会注入 Machine.Now，只有测试 harness 会设置它；
// 告警路径曾经误用 m.Now()，于是任何真正触发告警的部署（DEP01 候选未就绪、
// DEP02 回退、DATA02 迁移失败）都以 nil pointer panic 结束，而不是返回
// releaseauth 里文档化的错误码。此用例锁住「无注入时钟也能发告警」。
func TestSendAlarmWorksWithoutInjectedClock(t *testing.T) {
	dir := t.TempDir()
	eventsPath := filepath.Join(dir, "deploy-events.jsonl")
	ev, err := NewEventLog(eventsPath, filepath.Join(dir, "timings.json"))
	if err != nil {
		t.Fatalf("event log: %v", err)
	}
	defer ev.Close()

	alerts := &fakeAlerter{}
	m := &Machine{Events: ev, Alerter: alerts} // Now 刻意留空：生产装配形态
	m.sendAlarm(context.Background(), "rel-20261126", releaseauth.ErrCodeMigrationFailed, "boom")

	if len(alerts.alerts) != 1 {
		t.Fatalf("expected one alert, got %d", len(alerts.alerts))
	}
	alert := alerts.alerts[0]
	if alert.ErrCode != releaseauth.ErrCodeMigrationFailed || alert.ReleaseID != "rel-20261126" {
		t.Fatalf("unexpected alert payload: %+v", alert)
	}
	if !strings.HasSuffix(alert.Runbook, releaseauth.ErrCodeMigrationFailed+".md") {
		t.Fatalf("runbook pointer missing: %q", alert.Runbook)
	}
	if alert.At == "" {
		t.Fatal("alert timestamp must be filled from the fallback clock")
	}

	raw, err := os.ReadFile(eventsPath)
	if err != nil {
		t.Fatalf("read events: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected a single send_alarm event, got %d: %q", len(lines), raw)
	}
	if !strings.Contains(lines[0], `"step":"send_alarm"`) ||
		!strings.Contains(lines[0], `"status":"success"`) {
		t.Fatalf("send_alarm event missing: %s", lines[0])
	}
}

// 未装配告警出口时是静默 no-op（SEC09/10 的 stage-owned home 没有告警器）。
func TestSendAlarmWithoutAlerterIsNoop(t *testing.T) {
	m := &Machine{}
	m.sendAlarm(context.Background(), "rel-1", releaseauth.ErrCodeMigrationFailed, "boom")
}
