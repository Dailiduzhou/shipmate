// Package migration 实现一次性受控数据库迁移（expand-only）。
//
// 树哈希算法（跨模块契约，Deployer 传入的 --expected-tree-sha256 必须源自同一算法）：
//
// 对目录内全部 *.up.sql 按文件名升序，逐行拼接：
//
//	sha256(文件内容).hex() + "  " + 文件名(不含目录) + "\n"
//
// 再对拼接结果整体取 SHA256。空目录的树哈希即 sha256("") =
// e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855。
// 等价的 shell 实现见 scripts/migrations-meta.sh。
package migration

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// EmptyTreeSHA256 是空迁移目录的标准树哈希（PRD §8 candidate.json 示例值）。
const EmptyTreeSHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

// File 是一个待处理的迁移文件。
type File struct {
	Version  int64  // 从文件名前缀解析出的版本号
	Name     string // 文件名（bass name，含 .up.sql）
	Path     string // 绝对/相对路径
	Content  []byte
	Checksum string // sha256(Content) 的 hex
}

// LoadFiles 从 dir 读取全部 *.up.sql 并解析版本号，按文件名升序返回。
// 任何非法文件名（不匹配 ^\d{4}_[a-z0-9_]+\.up\.sql$）都会报错。
func LoadFiles(dir string) ([]File, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read migrations dir failed: %w", err)
	}
	var files []File
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if strings.HasSuffix(name, ".sql") && !strings.HasSuffix(name, ".up.sql") {
			// expand-only 铁律：仓库内禁止任何非 .up.sql 的 SQL 文件（down/跨方言脚本均拦截）。
			return nil, fmt.Errorf("migration file %q violates expand-only rule: only \\d{4}_[a-z0-9_]+\\.up\\.sql allowed", name)
		}
		if !strings.HasSuffix(name, ".up.sql") {
			continue
		}
		ver, ok := parseVersion(e.Name())
		if !ok {
			return nil, fmt.Errorf("migration filename %q violates ^\\d{4}_[a-z0-9_]+\\.up\\.sql$", e.Name())
		}
		p := filepath.Join(dir, e.Name())
		content, err := os.ReadFile(p)
		if err != nil {
			return nil, fmt.Errorf("read migration file %s failed: %w", e.Name(), err)
		}
		sum := sha256.Sum256(content)
		files = append(files, File{
			Version:  ver,
			Name:     e.Name(),
			Path:     p,
			Content:  content,
			Checksum: hex.EncodeToString(sum[:]),
		})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Name < files[j].Name })
	// 版本号必须随文件名升序严格递增（禁止重复与交叉命名）。
	for i := 1; i < len(files); i++ {
		if files[i].Version <= files[i-1].Version {
			return nil, fmt.Errorf("migration version %04d of %q conflicts with %q", files[i].Version, files[i].Name, files[i-1].Name)
		}
	}
	return files, nil
}

// TreeSHA256 按跨模块契约计算迁移树哈希。
func TreeSHA256(files []File) string {
	h := sha256.New()
	for _, f := range files {
		h.Write([]byte(f.Checksum))
		h.Write([]byte("  "))
		h.Write([]byte(f.Name))
		h.Write([]byte("\n"))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// NameWithoutExt 返回用于 schema_migrations.name 的短名（如 0002_add_task_priority）。
func (f File) NameWithoutExt() string {
	return strings.TrimSuffix(f.Name, ".up.sql")
}

func parseVersion(name string) (int64, bool) {
	if len(name) < len("0000_.up.sql") {
		return 0, false
	}
	for i := 0; i < 4; i++ {
		if name[i] < '0' || name[i] > '9' {
			return 0, false
		}
	}
	if name[4] != '_' {
		return 0, false
	}
	rest := name[5:]
	if !strings.HasSuffix(rest, ".up.sql") {
		return 0, false
	}
	body := strings.TrimSuffix(rest, ".up.sql")
	if body == "" {
		return 0, false
	}
	for _, r := range body {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_') {
			return 0, false
		}
	}
	v := int64(0)
	for i := 0; i < 4; i++ {
		v = v*10 + int64(name[i]-'0')
	}
	return v, true
}
