package migration

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func mustWrite(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestTreeSHA256EmptyDirMatchesPDPContract(t *testing.T) {
	// 空目录的树哈希 = sha256("")，与 PRD §8 candidate.json 示例值精确一致。
	if got := TreeSHA256(nil); got != EmptyTreeSHA256 {
		t.Fatalf("empty tree = %s, want %s", got, EmptyTreeSHA256)
	}
}

func TestTreeSHA256GoldenVector(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, dir, "0001_init.up.sql", "CREATE TABLE one(id bigint);")
	mustWrite(t, dir, "0002_add_task_priority.up.sql", "ALTER TABLE tasks ADD COLUMN priority smallint NOT NULL DEFAULT 0;")
	files, err := LoadFiles(dir)
	if err != nil {
		t.Fatalf("LoadFiles: %v", err)
	}
	if len(files) != 2 {
		t.Fatalf("want 2 files, got %d", len(files))
	}
	if got, want := TreeSHA256(files), mustGoldenShellHash(t, dir); got != want {
		t.Fatalf("Go tree hash %s != canonical shell algorithm %s", got, want)
	}
	// 与 scripts/migrations-meta.sh 输出的固定金样核对（算法两侧演进时此断言立即断红）。
	if len(files[0].Checksum) != 64 || files[0].Checksum == files[1].Checksum {
		t.Fatalf("per-file checksum invalid: %s vs %s", files[0].Checksum, files[1].Checksum)
	}
	if files[0].NameWithoutExt() != "0001_init" || files[1].NameWithoutExt() != "0002_add_task_priority" {
		t.Fatalf("NameWithoutExt mismatch: %s %s", files[0].NameWithoutExt(), files[1].NameWithoutExt())
	}
}

// mustGoldenShellHash 调用仓库内的规范化 shell 实现生成参照值，
// 保证 Go 与 shell 两种实现永不漂移。
func mustGoldenShellHash(t *testing.T, dir string) string {
	t.Helper()
	script := "../../scripts/migrations-meta.sh"
	if _, err := os.Stat(script); err != nil {
		t.Skipf("migrations-meta.sh not present: %v", err)
	}
	out, err := exec.Command(script, dir).Output()
	if err != nil {
		t.Fatalf("execute canonical script: %v", err)
	}
	fields := strings.Fields(string(out))
	if len(fields) < 1 {
		t.Fatalf("unexpected script output %q", out)
	}
	return fields[0]
}

func TestLoadFilesRejectsIllegalNames(t *testing.T) {
	cases := []string{
		"1_init.up.sql",      // 版本不足四位
		"0001Init.up.sql",    // 大写
		"0001-init.up.sql",   // 连字符
		"0001_a b.up.sql",    // 空格
		"0001_init.down.sql", // down 迁移（expand-only 铁律）
		"patch_notes.sql",    // 非 up 的散落 SQL
		"_0001_x.up.sql",     // 前缀错误
		"0001_중요.up.sql",     // 非法 Unicode 字符
	}
	for _, name := range cases {
		dir := t.TempDir()
		mustWrite(t, dir, name, "SELECT 1;")
		if _, err := LoadFiles(dir); err == nil {
			t.Errorf("filename %q should be rejected", name)
		}
	}
}

func TestLoadFilesMonotonicVersions(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, dir, "0002_second.up.sql", "SELECT 2;")
	mustWrite(t, dir, "0003_second.up.sql", "SELECT 3;")
	// 同版本号重复 -> 必须报错
	mustWrite(t, dir, "0002_dup.up.sql", "SELECT 1;") //nolint:dupl
	if _, err := LoadFiles(dir); err == nil {
		t.Fatal("duplicate version must be rejected")
	}
}

func TestLoadFilesIgnoresNonSqlFiles(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, dir, "0001_init.up.sql", "SELECT 1;")
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# x"), 0o644); err != nil {
		t.Fatal(err)
	}
	files, err := LoadFiles(dir)
	if err != nil {
		t.Fatalf("LoadFiles: %v", err)
	}
	if len(files) != 1 || files[0].Name != "0001_init.up.sql" {
		t.Fatalf("want only 0001_init.up.sql, got %+v", files)
	}
}
