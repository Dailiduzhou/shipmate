package caddyctl

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"

	"github.com/Dailiduzhou/shipmate/internal/atomicfile"
)

// Runner 抽象 caddy 二进制交互（validate / reload），测试注入伪实现。
type Runner interface {
	Validate(ctx context.Context, configPath string) error
	Reload(ctx context.Context, configPath string) error
}

// CaddyCLI 为生产 Runner：exec.CommandContext 固定参数，严禁 shell 拼接。
type CaddyCLI struct {
	Bin     string
	Address string // admin 监听地址（--address；空则用 caddy 默认）
}

// Validate 执行 `caddy validate --adapter caddyfile --config <path>`。
func (c *CaddyCLI) Validate(ctx context.Context, configPath string) error {
	return c.run(ctx, "validate", configPath)
}

// Reload 执行 `caddy reload --adapter caddyfile --config <path>`（经 admin API 热重载）。
func (c *CaddyCLI) Reload(ctx context.Context, configPath string) error {
	return c.run(ctx, "reload", configPath)
}

func (c *CaddyCLI) run(ctx context.Context, sub, configPath string) error {
	args := []string{sub, "--adapter", "caddyfile", "--config", configPath}
	// 仅 reload 支持 --address（validate 子命令无该 flag）。
	if sub == "reload" && c.Address != "" {
		args = append(args, "--address", c.Address)
	}
	cmd := exec.CommandContext(ctx, c.Bin, args...)
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("caddy %s failed: %w: %s", sub, err, tailStr(buf.Bytes(), 600))
	}
	return nil
}

func tailStr(b []byte, n int) string {
	if len(b) <= n {
		return string(b)
	}
	return string(b[len(b)-n:])
}

// ErrNoPrevious 为恢复时无 Caddyfile.prev 锚点。
var ErrNoPrevious = errors.New("no previous Caddyfile anchor")

// Manager 编排一次原子切流：渲染 → 校验 → 备份 prev → 原子替换 → 热重载。
type Manager struct {
	TemplatePath  string
	Caddyfile     string
	CaddyfilePrev string
	CaddyfileNext string
	Runner        Runner
	Profile       Profile
	AllowedPorts  []int // 允许的槽位端口（nil 时默认 18080/18081；验收可注入 2808x）
}

// NewManager 构造 Manager。
func NewManager(templatePath, caddyfile, prev, next string, runner Runner, profile Profile) *Manager {
	return &Manager{
		TemplatePath: templatePath, Caddyfile: caddyfile,
		CaddyfilePrev: prev, CaddyfileNext: next, Runner: runner, Profile: profile,
	}
}

func atomicWrite(path string, data []byte, perm os.FileMode) error {
	return atomicfile.Write(path, data, perm)
}

// Switch 渲染 activePort 上游的新配置并原子生效。
// 顺序：next 写入 → validate → 现行文件备份为 prev（若存在）→ rename → reload。
// validate 失败或 reload 失败时现行 Caddyfile 保持原内容（活跃槽位零影响）。
func (m *Manager) Switch(ctx context.Context, activePort int) error {
	if !m.portAllowed(activePort) {
		return fmt.Errorf("unknown slot port %d", activePort)
	}
	route, err := m.Profile.Route(activePort)
	if err != nil {
		return err
	}
	rendered, err := Render(m.TemplatePath, route)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(m.Caddyfile), 0o755); err != nil {
		return err
	}
	if err := atomicWrite(m.CaddyfileNext, rendered, 0o644); err != nil {
		return fmt.Errorf("stage next caddyfile: %w", err)
	}
	if err := m.Runner.Validate(ctx, m.CaddyfileNext); err != nil {
		_ = os.Remove(m.CaddyfileNext)
		return err
	}
	if err := m.assertAdminAddr(m.CaddyfileNext); err != nil {
		_ = os.Remove(m.CaddyfileNext)
		return err
	}
	if current, err := os.ReadFile(m.Caddyfile); err == nil {
		// 切流前锚点备份（RollingBack 恢复的唯一依据）。
		if err := atomicWrite(m.CaddyfilePrev, current, 0o644); err != nil {
			return fmt.Errorf("backup Caddyfile.prev: %w", err)
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("read current caddyfile: %w", err)
	}
	if err := os.Rename(m.CaddyfileNext, m.Caddyfile); err != nil {
		return fmt.Errorf("activate caddyfile: %w", err)
	}
	return m.Runner.Reload(ctx, m.Caddyfile)
}

// adminLineRe 匹配 Caddyfile 全局块的 admin 指令行。
var adminLineRe = regexp.MustCompile(`(?m)^\s*admin\s+(\S+)\s*$`)

// assertAdminAddr 在 reload 前校验目标配置的 admin 行与 profile 一致（Fail-Closed）：
// 绝不把「admin 2019 的配置」发给 2099，或反之（历史 503 根因）。
func (m *Manager) assertAdminAddr(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read caddyfile for admin check: %w", err)
	}
	matches := adminLineRe.FindAllStringSubmatch(string(raw), -1)
	if len(matches) != 1 {
		return fmt.Errorf("caddyfile %s must contain exactly one admin line (got %d)", path, len(matches))
	}
	want := m.Profile.AdminAddr
	if want == "" {
		want = "localhost:2019"
	}
	if got := matches[0][1]; got != want {
		return fmt.Errorf("caddyfile admin %q != profile admin_addr %q (refusing reload)", got, want)
	}
	return nil
}

func (m *Manager) portAllowed(port int) bool {
	if len(m.AllowedPorts) == 0 {
		return port == 18080 || port == 18081
	}
	for _, p := range m.AllowedPorts {
		if p == port {
			return true
		}
	}
	return false
}

// Restore 将 Caddyfile.prev 恢复为现行配置并热重载。
// prev 不存在（首部署前）返回 ErrNoPrevious。
func (m *Manager) Restore(ctx context.Context) error {
	prev, err := os.ReadFile(m.CaddyfilePrev)
	if err != nil {
		if os.IsNotExist(err) {
			return ErrNoPrevious
		}
		return fmt.Errorf("read Caddyfile.prev: %w", err)
	}
	if err := atomicWrite(m.CaddyfileNext, prev, 0o644); err != nil {
		return fmt.Errorf("stage prev caddyfile: %w", err)
	}
	if err := m.Runner.Validate(ctx, m.CaddyfileNext); err != nil {
		_ = os.Remove(m.CaddyfileNext)
		return err
	}
	if err := m.assertAdminAddr(m.CaddyfileNext); err != nil {
		_ = os.Remove(m.CaddyfileNext)
		return err
	}
	if err := os.Rename(m.CaddyfileNext, m.Caddyfile); err != nil {
		return fmt.Errorf("restore caddyfile: %w", err)
	}
	return m.Runner.Reload(ctx, m.Caddyfile)
}

// HasPrevious 锚点是否存在（RollingBack 决策）。
func (m *Manager) HasPrevious() bool {
	_, err := os.Stat(m.CaddyfilePrev)
	return err == nil
}
