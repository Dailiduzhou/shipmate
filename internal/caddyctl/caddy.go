package caddyctl

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

// Runner 抽象 caddy 二进制交互（validate / reload），测试注入伪实现。
type Runner interface {
	Validate(ctx context.Context, configPath string) error
	Reload(ctx context.Context, configPath string) error
}

// CaddyCLI 为生产 Runner：exec.CommandContext 固定参数，严禁 shell 拼接。
type CaddyCLI struct {
	Bin string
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
	cmd := exec.CommandContext(ctx, c.Bin, sub, "--adapter", "caddyfile", "--config", configPath)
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
}

// NewManager 构造 Manager。
func NewManager(templatePath, caddyfile, prev, next string, runner Runner, profile Profile) *Manager {
	return &Manager{
		TemplatePath: templatePath, Caddyfile: caddyfile,
		CaddyfilePrev: prev, CaddyfileNext: next, Runner: runner, Profile: profile,
	}
}

func atomicWrite(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Chmod(name, perm); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Rename(name, path); err != nil {
		_ = os.Remove(name)
		return err
	}
	if df, err := os.Open(dir); err == nil {
		_ = df.Sync()
		_ = df.Close()
	}
	return nil
}

// Switch 渲染 activePort 上游的新配置并原子生效。
// 顺序：next 写入 → validate → 现行文件备份为 prev（若存在）→ rename → reload。
// validate 失败或 reload 失败时现行 Caddyfile 保持原内容（活跃槽位零影响）。
func (m *Manager) Switch(ctx context.Context, activePort int) error {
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
