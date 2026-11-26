package main

// config.go — notifier 配置装载：${ENV} 展开 → 严格 JSON 解码（禁未知字段/重复键/尾随垃圾）
// → 文件权限 Fail-Closed 校验 → 模式化必填校验。

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"regexp"
	"strconv"
)

const (
	defaultWebhookListen    = "127.0.0.1:8082"
	defaultControlListen    = "127.0.0.1:18090"
	defaultWebhookPath      = "/webhook"
	defaultResumePath       = "/v1/responses"
	defaultStateDir         = "/var/lib/shipmate-notifier"
	defaultSpoolSubdir      = "spool"
	defaultDeliveryTimeout  = 10
	defaultDeliveryAttempt  = 3
	defaultWakeTimeout      = 30
	defaultWakeRetries      = 3
	defaultWakeInterval     = 30
	defaultSpoolMaxAgeHrs   = 24
	defaultInlineWakeCap    = 5   // GitHub Webhook 响应超时约 10s，内联唤醒硬上限 5s
	defaultProbeIntervalSec = 300 // 守护模式常驻主机巡检周期；probe_interval_seconds < 0 关闭
	maxAlertBodyBytes       = 256 * 1024
)

var envRefRe = regexp.MustCompile(`\$\{([A-Za-z0-9_]+)\}`)

// Config notifier 全量配置（严格 JSON，字段见 config.example.json）。
type Config struct {
	Webhook     WebhookConfig     `json:"webhook"`
	Control     ControlConfig     `json:"control"`
	AgentEngine AgentEngineConfig `json:"agent_engine"`
	StateDir    string            `json:"state_dir"`
	Delivery    DeliveryConfig    `json:"delivery"`
	Channels    ChannelsConfig    `json:"channels"`
	Probe       ProbeConfig       `json:"probe"`
}

type WebhookConfig struct {
	Listen       string `json:"listen"`
	Secret       string `json:"secret"`
	Path         string `json:"path"`
	MaxBodyBytes int64  `json:"max_body_bytes"`
}

type ControlConfig struct {
	Listen     string `json:"listen"`
	UnixSocket string `json:"unix_socket"`
}

type AgentEngineConfig struct {
	Endpoint         string `json:"endpoint"`
	ResumePath       string `json:"resume_path"`
	AuthToken        string `json:"auth_token"`
	TimeoutSeconds   int    `json:"timeout_seconds"`
	MaxWakeRetries   int    `json:"max_wake_retries"`
	RetryIntervalSec int    `json:"retry_interval_seconds"`
}

type DeliveryConfig struct {
	Attempts         int   `json:"attempts"`
	TimeoutSeconds   int   `json:"timeout_seconds"`
	BackoffSeconds   []int `json:"backoff_seconds"`
	MaxSpoolAgeHours int   `json:"max_spool_age_hours"`
	SpoolIntervalSec int   `json:"spool_interval_seconds"`
}

type ChannelsConfig struct {
	Feishu   *FeishuChannelConfig   `json:"feishu"`
	DingTalk *DingtalkChannelConfig `json:"dingtalk"`
	Wecom    *WecomChannelConfig    `json:"wecom"`
	SMTP     *SMTPChannelConfig     `json:"smtp"`
}

type FeishuChannelConfig struct {
	Enabled    bool   `json:"enabled"`
	WebhookURL string `json:"webhook_url"`
	Secret     string `json:"secret"`
	Keyword    string `json:"keyword"`
}

type DingtalkChannelConfig struct {
	Enabled    bool   `json:"enabled"`
	WebhookURL string `json:"webhook_url"`
	Secret     string `json:"secret"`  // 加签密钥（与机器人“加签”安全设置对应）
	Keyword    string `json:"keyword"` // 关键词过滤命中词
}

type WecomChannelConfig struct {
	Enabled    bool   `json:"enabled"`
	WebhookURL string `json:"webhook_url"`
}

type SMTPChannelConfig struct {
	Enabled  bool     `json:"enabled"`
	Host     string   `json:"host"`
	Port     int      `json:"port"`
	Username string   `json:"username"`
	Password string   `json:"password"`
	From     string   `json:"from"`
	To       []string `json:"to"`
	StartTLS *bool    `json:"starttls"` // 缺省 true
}

type ProbeConfig struct {
	AppID             string   `json:"app_id"`
	Environment       string   `json:"environment"`
	DiskPaths         []string `json:"disk_paths"`
	DiskThresholdPct  int      `json:"disk_threshold_pct"`
	InodeThresholdPct int      `json:"inode_threshold_pct"`
	TLSEndpoints      []string `json:"tls_endpoints"`
	TLSCertMinDays    int      `json:"tls_cert_min_days"`
	ProbeIntervalSec  int      `json:"probe_interval_seconds"` // serve 模式常驻巡检周期；probe 一次性巡检时忽略
}

// LoadConfig 装载配置：文件权限校验 → ${ENV} 展开 → 严格解码 → 缺省值填充。
func LoadConfig(path string) (*Config, error) {
	if path == "" {
		return nil, fmt.Errorf("config path is empty (use --config or $NOTIFIER_CONFIG)")
	}
	st, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("config %s is not a regular file", path)
	}
	if st.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("config %s must not be group/world accessible (chmod 0600), mode=%o", path, st.Mode().Perm())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	expanded, err := expandEnvRefs(raw)
	if err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	var cfg Config
	if err := DecodeStrict(expanded, &cfg); err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	cfg.applyDefaults()
	return &cfg, nil
}

func expandEnvRefs(data []byte) ([]byte, error) {
	var missing string
	out := envRefRe.ReplaceAllFunc(data, func(m []byte) []byte {
		name := envRefRe.FindSubmatch(m)[1]
		if v, ok := os.LookupEnv(string(name)); ok {
			return []byte(v)
		}
		missing = string(name)
		return m
	})
	if missing != "" {
		return nil, fmt.Errorf("environment variable %s referenced but not set (Fail-Closed, refuse to leak literal)", missing)
	}
	// 展开后字符串可能引入非法 UTF-8 或控制字符，先做一次合法性抽查解码。
	var probe any
	if err := json.Unmarshal(out, &probe); err != nil {
		return nil, fmt.Errorf("env expansion produced invalid json: %w", err)
	}
	return out, nil
}

func (c *Config) applyDefaults() {
	if c.Webhook.Listen == "" {
		c.Webhook.Listen = defaultWebhookListen
	}
	if c.Webhook.Path == "" {
		c.Webhook.Path = defaultWebhookPath
	}
	if c.Webhook.MaxBodyBytes <= 0 {
		c.Webhook.MaxBodyBytes = 1024 * 1024 // 1MB 上限（AGENTS.md §二.1）
	}
	if c.Control.Listen == "" {
		c.Control.Listen = defaultControlListen
	}
	if c.StateDir == "" {
		c.StateDir = defaultStateDir
	}
	if c.AgentEngine.ResumePath == "" {
		c.AgentEngine.ResumePath = defaultResumePath
	}
	if c.AgentEngine.TimeoutSeconds <= 0 {
		c.AgentEngine.TimeoutSeconds = defaultWakeTimeout
	}
	if c.AgentEngine.MaxWakeRetries <= 0 {
		c.AgentEngine.MaxWakeRetries = defaultWakeRetries
	}
	if c.AgentEngine.RetryIntervalSec <= 0 {
		c.AgentEngine.RetryIntervalSec = defaultWakeInterval
	}
	if c.Delivery.Attempts <= 0 {
		c.Delivery.Attempts = defaultDeliveryAttempt
	}
	if c.Delivery.TimeoutSeconds <= 0 {
		c.Delivery.TimeoutSeconds = defaultDeliveryTimeout
	}
	if len(c.Delivery.BackoffSeconds) == 0 {
		c.Delivery.BackoffSeconds = []int{1, 3}
	}
	if c.Delivery.MaxSpoolAgeHours <= 0 {
		c.Delivery.MaxSpoolAgeHours = defaultSpoolMaxAgeHrs
	}
	if c.Delivery.SpoolIntervalSec <= 0 {
		c.Delivery.SpoolIntervalSec = 30
	}
	if c.Probe.DiskThresholdPct <= 0 {
		c.Probe.DiskThresholdPct = 80
	}
	if c.Probe.InodeThresholdPct <= 0 {
		c.Probe.InodeThresholdPct = 80
	}
	if c.Probe.TLSCertMinDays <= 0 {
		c.Probe.TLSCertMinDays = 14
	}
	if c.Probe.ProbeIntervalSec == 0 {
		c.Probe.ProbeIntervalSec = defaultProbeIntervalSec // 守护模式常驻巡检缺省 5 分钟
	}
	if len(c.Probe.DiskPaths) == 0 {
		c.Probe.DiskPaths = []string{"/"}
	}
	if c.Probe.AppID == "" {
		c.Probe.AppID = "shipmate-core"
	}
	if c.Probe.Environment == "" {
		c.Probe.Environment = "production"
	}
	if c.Channels.SMTP != nil {
		if c.Channels.SMTP.Port == 0 {
			c.Channels.SMTP.Port = 587
		}
		if c.Channels.SMTP.StartTLS == nil {
			t := true
			c.Channels.SMTP.StartTLS = &t
		}
	}
}

// EnabledChannelCount 返回已启用通道数。
func (c *Config) EnabledChannelCount() int {
	n := 0
	for _, e := range []struct {
		defined bool
		enabled bool
	}{
		{c.Channels.Feishu != nil, c.Channels.Feishu != nil && c.Channels.Feishu.Enabled},
		{c.Channels.DingTalk != nil, c.Channels.DingTalk != nil && c.Channels.DingTalk.Enabled},
		{c.Channels.Wecom != nil, c.Channels.Wecom != nil && c.Channels.Wecom.Enabled},
		{c.Channels.SMTP != nil, c.Channels.SMTP != nil && c.Channels.SMTP.Enabled},
	} {
		if e.defined && e.enabled {
			n++
		}
	}
	return n
}

// RequireChannels 校验至少配置一个发信通道（告警必达的基础，Fail-Closed）。
func (c *Config) RequireChannels() error {
	if c.EnabledChannelCount() == 0 {
		return fmt.Errorf("no alert channel enabled: at least one of channels.{feishu,dingtalk,wecom,smtp} must be enabled")
	}
	if f := c.Channels.Feishu; f != nil && f.Enabled && f.WebhookURL == "" {
		return fmt.Errorf("channels.feishu.webhook_url is required when feishu enabled")
	}
	if d := c.Channels.DingTalk; d != nil && d.Enabled && d.WebhookURL == "" {
		return fmt.Errorf("channels.dingtalk.webhook_url is required when dingtalk enabled")
	}
	if w := c.Channels.Wecom; w != nil && w.Enabled && w.WebhookURL == "" {
		return fmt.Errorf("channels.wecom.webhook_url is required when wecom enabled")
	}
	if c.Channels.SMTP != nil && c.Channels.SMTP.Enabled {
		if c.Channels.SMTP.Host == "" || c.Channels.SMTP.From == "" || len(c.Channels.SMTP.To) == 0 {
			return fmt.Errorf("channels.smtp requires host, from and to when enabled")
		}
	}
	return nil
}

// RequireServe 校验 serve（Webhook 守护）模式的必填项。
func (c *Config) RequireServe() error {
	// 控制面接口（POST /v1/alerts、POST /v1/sessions）无鉴权，必须先于一切校验
	// 强制回环绑定：非回环配置 Fail-Closed 拒绝启动（对应退出码 4），无「警告后放行」分支。
	if err := c.validateControlListen(); err != nil {
		return err
	}
	if c.Webhook.Secret == "" {
		return fmt.Errorf("webhook.secret is required for serve mode (GitHub Webhook HMAC secret)")
	}
	if c.AgentEngine.Endpoint == "" {
		return fmt.Errorf("agent_engine.endpoint is required for serve mode")
	}
	return c.RequireChannels()
}

// validateControlListen 强制控制面监听仅回环：host 必须是 127.0.0.1 / localhost / ::1。
// serve.go 头注释宣称「控制面仅绑定 127.0.0.1 或 Unix Socket」，本函数是其代码化兑现；
// 允许 0 端口（测试与临时实例），拒绝空 host（":18090" 会绑定全部接口）、
// 0.0.0.0/::/私网/公网 IP 与任意其他主机名。
func (c *Config) validateControlListen() error {
	host, port, err := net.SplitHostPort(c.Control.Listen)
	if err != nil {
		return fmt.Errorf("control.listen %q must be <host>:port with loopback host (127.0.0.1|localhost|::1): %w", c.Control.Listen, err)
	}
	switch host {
	case "127.0.0.1", "localhost", "::1":
	default:
		return fmt.Errorf("control.listen %q must bind loopback only (127.0.0.1|localhost|::1), got host %q", c.Control.Listen, host)
	}
	if p, perr := strconv.Atoi(port); perr != nil || p < 0 || p > 65535 {
		return fmt.Errorf("control.listen %q has invalid port %q", c.Control.Listen, port)
	}
	return nil
}
