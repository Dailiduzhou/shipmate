// Package config 加载并严格校验非敏感应用配置（YAML）。
//
// 边界约定：
//   - 非敏感配置唯一来源是 APP_CONFIG_FILE 指向的 YAML 文件（生产为 /run/config/app.yaml）；
//   - 一切密码类秘密禁止出现在本文件中，只能经 DB_PASSWORD_FILE 指向的文件注入；
//   - 解析使用 yaml.v3 KnownFields(true)：出现未知字段立即失败（Fail-Closed），禁止静默忽略。
package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"

	"gopkg.in/yaml.v3"
)

// DefaultConfigFile 是未设置 APP_CONFIG_FILE 时的默认路径（与生产宿主模板一致）。
const DefaultConfigFile = "/run/config/app.yaml"

// DB 描述数据库连接的非敏感部分。
// serve 使用 ServeUser + DB_PASSWORD_FILE（db_app_password）；
// migrate 使用 MigrateUser + DB_PASSWORD_FILE（由 compose.migrate.yaml 指向 db_migrator_password）。
type DB struct {
	Host        string `yaml:"host"`
	Port        int    `yaml:"port"`
	Name        string `yaml:"name"`
	SSLMode     string `yaml:"sslmode"`
	ServeUser   string `yaml:"serve_user"`
	MigrateUser string `yaml:"migrate_user"`
}

// Config 是应用全量非敏感配置。
type Config struct {
	DB DB `yaml:"db"`
}

// Load 从 path 读取并严格解析配置，失败返回错误（调用方必须非零退出）。
func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config file %s failed: %w", path, err)
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	var c Config
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("parse config file %s failed: %w", path, err)
	}
	if err := c.validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

func (c *Config) validate() error {
	var errs []error
	if c.DB.Host == "" {
		errs = append(errs, errors.New("db.host is required"))
	}
	if c.DB.Port <= 0 || c.DB.Port > 65535 {
		errs = append(errs, errors.New("db.port must be in (0,65535]"))
	}
	if c.DB.Name == "" {
		errs = append(errs, errors.New("db.name is required"))
	}
	if c.DB.ServeUser == "" {
		errs = append(errs, errors.New("db.serve_user is required"))
	}
	if c.DB.MigrateUser == "" {
		errs = append(errs, errors.New("db.migrate_user is required"))
	}
	if c.DB.SSLMode == "" {
		c.DB.SSLMode = "disable"
	}
	// 合法 sslmode 枚举与 libpq 对齐的常用子集，缺省 disable（内网明文）。
	switch c.DB.SSLMode {
	case "disable", "allow", "prefer", "require", "verify-ca", "verify-full":
	default:
		errs = append(errs, fmt.Errorf("db.sslmode %q is not allowed", c.DB.SSLMode))
	}
	return errors.Join(errs...)
}

// ReadPasswordFile 读取 DB_PASSWORD_FILE 指向的秘密文件。
// 返回值与错误都不得包含文件内容本身；文件必须为非空、单行、无控制字符。
func ReadPasswordFile(path string) (string, error) {
	if path == "" {
		return "", errors.New("DB_PASSWORD_FILE is required")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read password file failed (path=%s): %w", path, err)
	}
	if len(raw) < 8 {
		return "", errors.New("password file is too short (min 8 bytes)")
	}
	pw := trimEOL(string(raw))
	for _, r := range pw {
		if r < 0x20 || r == 0x7f {
			return "", errors.New("password file contains control characters")
		}
	}
	if pw == "" {
		return "", errors.New("password file is empty")
	}
	return pw, nil
}

func trimEOL(s string) string {
	for len(s) > 0 {
		last := s[len(s)-1]
		if last == '\n' || last == '\r' {
			s = s[:len(s)-1]
			continue
		}
		break
	}
	return s
}

// EnvConfigFile 返回 APP_CONFIG_FILE 指定的路径，未设置时使用生产默认路径。
func EnvConfigFile() (string, error) {
	p := os.Getenv("APP_CONFIG_FILE")
	if p == "" {
		p = DefaultConfigFile
	}
	abspath, err := filepath.Abs(p)
	if err != nil {
		return "", fmt.Errorf("resolve config path failed: %w", err)
	}
	return abspath, nil
}

// PortString 返回端口字符串（用于 DSN/日志）。
func (c *Config) PortString() string { return strconv.Itoa(c.DB.Port) }
