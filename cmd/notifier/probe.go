package main

// probe.go — 主机巡检子命令与 serve 模式可选常驻巡检：磁盘/Inode 使用率超限、
// TLS 证书剩余有效期不足时经独立告警通道直达维护者（cmd/notifier/AGENTS.md §三.3）。
// 巡检目标境确定性：statfs 百分比计算与 cert NotAfter 天数换算，无平台分支逻辑。

import (
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"
	"net"
	"time"
)

// statfsProbe 返回路径的（磁盘使用率%、Inode 使用率%、错误）。
type StatfsProbe func(path string) (diskPct, inodePct int, err error)

// tlsDaysRemaining 拨号目标地址并返回对端证书剩余有效天数。
// InsecureSkipVerify 仅用于探测自持端点证书的剩余寿命（即使证书已过期也能取到 NotAfter）。
func TLSDaysRemaining(ctx context.Context, addr string, timeout time.Duration) (float64, error) {
	d := &tls.Dialer{
		NetDialer: &net.Dialer{Timeout: timeout},
		Config:    &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12},
	}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return 0, fmt.Errorf("probe dial: %w", err)
	}
	defer conn.Close()
	state := conn.(*tls.Conn).ConnectionState()
	if len(state.PeerCertificates) == 0 {
		return 0, fmt.Errorf("no peer certificate from %s", addr)
	}
	return time.Until(state.PeerCertificates[0].NotAfter).Hours() / 24, nil
}

// ProbeResult 单项巡检结果（不合格项直接生成标准告警）。
type ProbeResult struct {
	Kind    string // disk | inode | tls
	Target  string
	Value   int // 百分比；tls 为剩余天数
	Alert   *Alert
	Healthy bool
}

// buildProbeAlert 巡检告警构造：输入恒来自 Defaults 后的配置，实际不可失败；
// 一旦未来配置面放开仍绝不吞错——记日志并降级为「不合格但不告警」。
func buildProbeAlert(cfg *Config, log *slog.Logger, errCode, summary string) *Alert {
	a, err := NewAlert(AlertIntake{
		AppID:       cfg.Probe.AppID,
		Environment: cfg.Probe.Environment,
		ErrCode:     errCode,
		Summary:     summary,
	})
	if err != nil {
		log.Error("probe alert build failed", "err_code", errCode, "error", err.Error())
		return nil
	}
	return a
}

// ProbeOnce 执行一次全量巡检并派发告警。
func ProbeOnce(ctx context.Context, cfg *Config, alerter *Alerter, statfs StatfsProbe) ([]ProbeResult, error) {
	var results []ProbeResult
	for _, path := range cfg.Probe.DiskPaths {
		diskPct, inodePct, err := statfs(path)
		if err != nil {
			results = append(results, ProbeResult{Kind: "disk", Target: path, Healthy: false})
			alerter.log.Warn("disk probe failed", "path", path, "error", RedactText(err.Error()))
			continue
		}
		if diskPct > cfg.Probe.DiskThresholdPct {
			a := buildProbeAlert(cfg, alerter.log, ErrHostDiskUsageHigh,
				fmt.Sprintf("disk usage %d%% on %s exceeds threshold %d%%", diskPct, path, cfg.Probe.DiskThresholdPct))
			results = append(results, ProbeResult{Kind: "disk", Target: path, Value: diskPct, Alert: a, Healthy: false})
		} else {
			results = append(results, ProbeResult{Kind: "disk", Target: path, Value: diskPct, Healthy: true})
		}
		if inodePct > cfg.Probe.InodeThresholdPct {
			a := buildProbeAlert(cfg, alerter.log, ErrHostInodeUsageHigh,
				fmt.Sprintf("inode usage %d%% on %s exceeds threshold %d%%", inodePct, path, cfg.Probe.InodeThresholdPct))
			results = append(results, ProbeResult{Kind: "inode", Target: path, Value: inodePct, Alert: a, Healthy: false})
		} else {
			results = append(results, ProbeResult{Kind: "inode", Target: path, Value: inodePct, Healthy: true})
		}
	}
	for _, endpoint := range cfg.Probe.TLSEndpoints {
		days, err := TLSDaysRemaining(ctx, endpoint, 10*time.Second)
		if err != nil {
			results = append(results, ProbeResult{Kind: "tls", Target: endpoint, Healthy: false})
			alerter.log.Warn("tls probe failed", "target", endpoint, "error", RedactText(err.Error()))
			continue
		}
		if days < float64(cfg.Probe.TLSCertMinDays) {
			a := buildProbeAlert(cfg, alerter.log, ErrTLSCertExpiring,
				fmt.Sprintf("TLS cert for %s has %.1f days remaining (< %d)", endpoint, days, cfg.Probe.TLSCertMinDays))
			results = append(results, ProbeResult{Kind: "tls", Target: endpoint, Value: int(days), Alert: a, Healthy: false})
		} else {
			results = append(results, ProbeResult{Kind: "tls", Target: endpoint, Value: int(days), Healthy: true})
		}
	}
	for _, r := range results {
		if r.Alert == nil {
			continue
		}
		if _, err := alerter.Dispatch(ctx, r.Alert); err != nil {
			return results, err
		}
	}
	return results, nil
}
