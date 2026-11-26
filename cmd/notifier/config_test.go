package main

// config_test.go — 配置严格解码、${ENV} 展开、权限 Fail-Closed 与模式化必填校验。

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestLoadConfigHappyPath(t *testing.T) {
	cfg, err := LoadConfig(writeConfigFile(t, `{
		"webhook": {"listen": "127.0.0.1:9099", "secret": "s3cr3t"},
		"control": {"listen": "127.0.0.1:18099"},
		"agent_engine": {"endpoint": "http://127.0.0.1:9100"},
		"state_dir": "`+t.TempDir()+`",
		"channels": {"wecom": {"enabled": true, "webhook_url": "http://wecom.example/hook"}}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Webhook.Listen != "127.0.0.1:9099" || cfg.Webhook.Secret != "s3cr3t" {
		t.Fatalf("cfg = %+v", cfg)
	}
	if cfg.Webhook.MaxBodyBytes != 1024*1024 {
		t.Fatalf("default max body = %d", cfg.Webhook.MaxBodyBytes)
	}
	if cfg.AgentEngine.ResumePath != "/v1/responses" {
		t.Fatalf("default resume path = %s", cfg.AgentEngine.ResumePath)
	}
	if err := cfg.RequireServe(); err != nil {
		t.Fatalf("RequireServe: %v", err)
	}
}

func TestLoadConfigUnknownFieldRejected(t *testing.T) {
	path := writeConfigFile(t, `{"webhook": {}, "unknown_top": 1}`)
	if _, err := LoadConfig(path); err == nil {
		t.Fatal("unknown top-level field must be rejected")
	}
}

func TestLoadConfigDuplicateKeyRejected(t *testing.T) {
	path := writeConfigFile(t, `{"webhook": {}, "webhook": {}}`)
	if _, err := LoadConfig(path); err == nil {
		t.Fatal("duplicate top-level key must be rejected")
	}
}

func TestLoadConfigTrailingGarbageRejected(t *testing.T) {
	path := writeConfigFile(t, `{"webhook": {}} oops`)
	if _, err := LoadConfig(path); err == nil {
		t.Fatal("trailing garbage must be rejected")
	}
}

func TestLoadConfigEnvExpansion(t *testing.T) {
	t.Setenv("TEST_NOTIFIER_SECRET", "env-provided-secret")
	path := writeConfigFile(t, `{
		"webhook": {"secret": "${TEST_NOTIFIER_SECRET}"},
		"channels": {"feishu": {"enabled": true, "webhook_url": "${TEST_NOTIFIER_UNSET_URL}"}}
	}`)
	if _, err := LoadConfig(path); err == nil {
		t.Fatal("unset env var must fail-closed (refuse to leak literal)")
	}

	path2 := writeConfigFile(t, `{
		"state_dir": "`+t.TempDir()+`",
		"webhook": {"secret": "${TEST_NOTIFIER_SECRET}"},
		"channels": {"feishu": {"enabled": true, "webhook_url": "http://x/hook"}}
	}`)
	cfg, err := LoadConfig(path2)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Webhook.Secret != "env-provided-secret" {
		t.Fatalf("secret = %s", cfg.Webhook.Secret)
	}
}

func TestLoadConfigPermissionFailClosed(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "notifier.json")
	if err := os.WriteFile(path, []byte(`{"webhook": {}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(path); err == nil {
		t.Fatal("group/world-readable config must be rejected")
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(path); err != nil {
		t.Fatalf("0600 config must load: %v", err)
	}
}

func TestLoadConfigMissingFile(t *testing.T) {
	if _, err := LoadConfig(filepath.Join(t.TempDir(), "absent.json")); err == nil {
		t.Fatal("missing config must error")
	}
	if _, err := LoadConfig(""); err == nil {
		t.Fatal("empty path must error")
	}
}

func TestRequireServeValidation(t *testing.T) {
	cfg := testConfig(t)
	if err := cfg.RequireServe(); err != nil {
		t.Fatalf("valid serve config rejected: %v", err)
	}
	noSecret := testConfig(t)
	noSecret.Webhook.Secret = ""
	if err := noSecret.RequireServe(); err == nil {
		t.Fatal("missing webhook secret must be rejected")
	}
	noEngine := testConfig(t)
	noEngine.AgentEngine.Endpoint = ""
	if err := noEngine.RequireServe(); err == nil {
		t.Fatal("missing agent engine endpoint must be rejected")
	}
}

func TestRequireChannelsValidation(t *testing.T) {
	none := testConfig(t)
	none.Channels.Wecom = nil // 显式清空：零启用通道必须 Fail-Closed
	if err := none.RequireChannels(); err == nil {
		t.Fatal("zero enabled channels must be rejected (Fail-Closed)")
	}
	badURL := testConfig(t)
	badURL.Channels.Wecom = &WecomChannelConfig{Enabled: true, WebhookURL: ""}
	if err := badURL.RequireChannels(); err == nil {
		t.Fatal("enabled channel without url must be rejected")
	}
	badSMTP := testConfig(t)
	badSMTP.Channels.SMTP = &SMTPChannelConfig{Enabled: true, Host: "smtp.x", From: "", To: nil}
	if err := badSMTP.RequireChannels(); err == nil {
		t.Fatal("smtp without from/to must be rejected")
	}
}

// TestRequireServeRejectsNonLoopbackControlListen（DEF-03 / Q1=A）：控制面接口无鉴权，
// control.listen 必须硬校验为回环地址；非回环一律 Fail-Closed 拒绝（对应退出码 4）。
// 覆盖 LoadConfig 全链路与直接 &Config{} 构造两条路径（同一 judgement 逻辑）。
func TestRequireServeRejectsNonLoopbackControlListen(t *testing.T) {
	accept := []string{
		"127.0.0.1:0",
		"127.0.0.1:18090",
		"localhost:18090",
		"[::1]:18090",
	}
	reject := []string{
		"0.0.0.0:18090",
		":18090",
		"[::]:18090",
		"10.0.0.5:18090",
		"ops.internal:18090",
		"127.0.0.1",
		"127.0.0.1:abc",
		"127.0.0.1:",
		"192.168.1.1:18090",
	}

	// 路径 1：直接构造（testConfig default Control.Listen 已是回环白名单形态）。
	for _, listen := range accept {
		cfg := testConfig(t)
		cfg.Control.Listen = listen
		if err := cfg.RequireServe(); err != nil {
			t.Fatalf("accept %q: %v", listen, err)
		}
	}
	for _, listen := range reject {
		cfg := testConfig(t)
		cfg.Control.Listen = listen
		if err := cfg.RequireServe(); err == nil {
			t.Fatalf("reject %q: RequireServe must fail (非回环控制面 = 无鉴权管理面暴露)", listen)
		}
	}

	// 路径 2：LoadConfig 全链路（严格解码 → defaults → RequireServe）。
	const layout = `{
		"webhook": {"listen": "127.0.0.1:9099", "secret": "s3cr3t"},
		"control": {"listen": %q},
		"agent_engine": {"endpoint": "http://127.0.0.1:9100"},
		"state_dir": %q,
		"channels": {"wecom": {"enabled": true, "webhook_url": "http://wecom.example/hook"}}
	}`
	for _, listen := range accept {
		path := writeConfigFile(t, fmt.Sprintf(layout, listen, t.TempDir()))
		cfg, err := LoadConfig(path)
		if err != nil {
			t.Fatalf("load accept %q: %v", listen, err)
		}
		if err := cfg.RequireServe(); err != nil {
			t.Fatalf("accept %q via LoadConfig: %v", listen, err)
		}
	}
	for _, listen := range reject {
		path := writeConfigFile(t, fmt.Sprintf(layout, listen, t.TempDir()))
		cfg, err := LoadConfig(path)
		if err != nil {
			t.Fatalf("load reject %q must parse (配置语法合法，拒绝发生在 RequireServe): %v", listen, err)
		}
		if err := cfg.RequireServe(); err == nil {
			t.Fatalf("reject %q via LoadConfig: RequireServe must fail", listen)
		}
	}

	// 未配置 control 时 defaultControlListen=127.0.0.1:18090，仍能过校验。
	path := writeConfigFile(t, `{"webhook": {"secret": "s"}}`)
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg.AgentEngine.Endpoint = "http://127.0.0.1:9100"
	cfg.Channels.Wecom = &WecomChannelConfig{Enabled: true, WebhookURL: "http://wecom.example/hook"}
	cfg.StateDir = t.TempDir()
	if err := cfg.RequireServe(); err != nil {
		t.Fatalf("default control.listen must remain loopback: %v", err)
	}
}

// alert/probe 子命令仅 RequireChannels（不监听控制面），不校验控制面绑定。
func TestRequireChannelsIgnoresControlListen(t *testing.T) {
	cfg := testConfig(t)
	cfg.Control.Listen = "0.0.0.0:18090"
	if err := cfg.RequireChannels(); err != nil {
		t.Fatalf("alert/probe 模式不监听控制面，不应校验 control.listen: %v", err)
	}
}
