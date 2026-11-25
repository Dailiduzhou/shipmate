package sandbox

import (
	"strings"
	"testing"
)

func TestValidateRelPathTable(t *testing.T) {
	valid := []string{
		"a.txt", "src/main.go", "a/b/c/d.go", "dir with space/f.txt", "中文目录/文件.go",
		"a//b", "a/./b", // 规范化后合法
		"a/../b", // 清洗后仍在工作区内
		strings.Repeat("x", 100),
	}
	for _, p := range valid {
		if _, err := ValidateRelPath(p); err != nil {
			t.Errorf("ValidateRelPath(%q) = %v, want nil", p, err)
		}
	}
	invalid := []string{
		"", "/abs/path", "..", "./..", "../escape", "foo/../../escape",
		"a\\b", "nul\x00byte", "x:" + "y", "con:file", "a:b",
		"a/*/b",
		strings.Repeat("x", 5000),
	}
	for _, p := range invalid {
		if _, err := ValidateRelPath(p); err == nil {
			t.Errorf("ValidateRelPath(%q) = nil, want error", p)
		}
	}
}

func TestValidateRelPathDots(t *testing.T) {
	// 显式逃逸向量全表
	for _, p := range []string{"..", "../a", "a/..", "../", "a/../../b", "./../../b"} {
		if _, err := ValidateRelPath(p); err == nil {
			t.Errorf("path %q should be rejected", p)
		}
	}
}

func TestSafeJoinStaysInRoot(t *testing.T) {
	root := t.TempDir()
	clean, err := ValidateRelPath("go.mod")
	if err != nil {
		t.Fatal(err)
	}
	joined := SafeJoin(root, clean)
	if !strings.HasPrefix(joined, root) {
		t.Fatalf("joined path %q escapes root %q", joined, root)
	}
}
