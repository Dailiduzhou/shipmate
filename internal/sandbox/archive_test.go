package sandbox

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// buildSampleTree 构造含普通目录树/符号链接/嵌套 .git/设备语义代用物的样本工作区。
func buildSampleTree(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	mkdir := func(rel string) {
		if err := os.MkdirAll(filepath.Join(root, filepath.FromSlash(rel)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(rel, content string) {
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mkdir("cmd/server")
	write("cmd/server/main.go", "package main\n")
	write("go.mod", "module app\n")
	mkdir("docs")
	write("docs/readme-em 汉字.md", "# 中文文件")
	mkdir("empty-dir")
	// 符号链接（必须剔除）
	if err := os.Symlink("/etc/passwd", filepath.Join(root, "passwd-link")); err != nil {
		t.Fatal(err)
	}
	// 顶层 .git 目录（vcs-internal 剔除）
	mkdir(".git/objects")
	write(".git/config", "[core]")
	// 内嵌 git 仓的子目录（gitlink/子模块语义：整棵子树剔除）
	mkdir("vendor/submod")
	write("vendor/submod/payload.txt", "in-submodule")
	if err := os.WriteFile(filepath.Join(root, "vendor", "submod", ".git"), []byte("gitdir: /elsewhere"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 普通深层目录正常保留
	mkdir("internal/gen")
	write("internal/gen/gen.go", "// gen\n")
	return root
}

func packToBytes(t *testing.T, root string, limits ArchiveLimits) ([]byte, ArchiveStats) {
	t.Helper()
	var buf bytes.Buffer
	stats, err := WriteDirArchive(&buf, root, limits)
	if err != nil {
		t.Fatalf("WriteDirArchive: %v", err)
	}
	return buf.Bytes(), stats
}

func packHash(t *testing.T, root string, limits ArchiveLimits) string {
	t.Helper()
	raw, _ := packToBytes(t, root, limits)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func TestArchiveDeterminism(t *testing.T) {
	root1 := buildSampleTree(t)
	h1 := packHash(t, root1, DefaultArchiveLimits())
	// 复制整树到另一位置（不同 mtime/权限位）再打包：字节必须完全一致。
	root2 := t.TempDir()
	if err := copyTree(root1, root2); err != nil {
		t.Fatal(err)
	}
	// 扰动时间戳与权限
	_ = filepath.Walk(root2, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			_ = os.Chtimes(p, time.Now().Add(3*time.Hour), time.Now().Add(5*time.Hour))
			_ = os.Chmod(p, 0o600)
		}
		return nil
	})
	h2 := packHash(t, root2, DefaultArchiveLimits())
	if h1 != h2 {
		t.Fatal("archive bytes differ across hosts/mtimes/perms — determinism violated")
	}
	// 第三次原地再打包（同树两次）也必须一致
	h3 := packHash(t, root1, DefaultArchiveLimits())
	if h1 != h3 {
		t.Fatal("archive bytes differ on same tree re-pack")
	}
}

func TestArchiveRejectsAndSkips(t *testing.T) {
	root := buildSampleTree(t)
	raw, stats := packToBytes(t, root, DefaultArchiveLimits())
	reasons := map[string]bool{}
	for _, sk := range stats.Skipped {
		reasons[sk.Reason] = true
	}
	if !reasons["symlink"] {
		t.Error("symlink must be skipped")
	}
	if !reasons["vcs-internal"] {
		t.Error("top-level .git must be skipped")
	}
	if !reasons["gitlink-embedded"] {
		t.Error("embedded-repo subdir must be skipped as gitlink")
	}
	// 归档内绝无符号链接/设备/逃逸/被剔除对象
	tr := tar.NewReader(bytes.NewReader(raw))
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		switch hdr.Typeflag {
		case tar.TypeReg, tar.TypeDir:
		default:
			t.Fatalf("illegal entry type %q in archive: %s", string(hdr.Typeflag), hdr.Name)
		}
		if strings.HasPrefix(hdr.Name, "/") || strings.HasPrefix(hdr.Name, "../") {
			t.Fatalf("escape path %q in archive", hdr.Name)
		}
		if strings.HasPrefix(hdr.Name, ".git/") || strings.HasPrefix(hdr.Name, "passwd-link") ||
			strings.HasPrefix(hdr.Name, "vendor/submod") {
			t.Fatalf("excluded object leaked into archive: %s", hdr.Name)
		}
		if hdr.ModTime.Unix() != 0 {
			t.Fatalf("mtime not normalized: %s %v", hdr.Name, hdr.ModTime)
		}
		if hdr.Uid != archiveUID || hdr.Gid != archiveGID {
			t.Fatalf("uid/gid not normalized: %s %d/%d", hdr.Name, hdr.Uid, hdr.Gid)
		}
	}
	// 保留对象断言
	names := map[string]bool{}
	tr2 := tar.NewReader(bytes.NewReader(raw))
	for {
		hdr, err := tr2.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names[hdr.Name] = true
	}
	for _, must := range []string{"go.mod", "cmd/server/main.go", "internal/gen/gen.go", "docs/readme-em 汉字.md", "empty-dir/"} {
		if !names[must] {
			t.Errorf("expected archive entry missing: %s", must)
		}
	}
	if stats.FileCount != 4 {
		t.Errorf("FileCount = %d, want 4", stats.FileCount)
	}
}

func TestArchiveSizeCaps(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "small.txt"), []byte("s"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "huge.txt"), bytes.Repeat([]byte("H"), 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	// 单文件上限
	_, stats := packToBytes(t, root, ArchiveLimits{MaxFileBytes: 2048, MaxTotalBytes: 1 << 20, MaxFileCount: 1000})
	if !skippedPos(stats.Skipped, "huge.txt", "oversize-file") {
		t.Fatalf("oversize file not skipped: %+v", stats.Skipped)
	}
	// 总量上限：按入序（字典序小者先入）后到者被确定性剔除，
	// huge 先入恰好填满预算，后到的 small 超限。
	_, stats = packToBytes(t, root, ArchiveLimits{MaxFileBytes: 1 << 20, MaxTotalBytes: 4096, MaxFileCount: 1000})
	if !skippedPos(stats.Skipped, "small.txt", "total-cap") {
		t.Fatalf("total-cap file not skipped: %+v", stats.Skipped)
	}
	// 数量上限：同样按入序，huge 先入占满名额。
	_, stats = packToBytes(t, root, ArchiveLimits{MaxFileBytes: 1 << 20, MaxTotalBytes: 1 << 20, MaxFileCount: 1})
	if !skippedPos(stats.Skipped, "small.txt", "filecount-cap") {
		t.Fatalf("filecount-cap not enforced: %+v", stats.Skipped)
	}
	// 空工作区必须失败
	emptyRoot := t.TempDir()
	var buf bytes.Buffer
	if _, err := WriteDirArchive(&buf, emptyRoot, DefaultArchiveLimits()); !errors.Is(err, ErrWorkspaceEmpty) {
		t.Fatalf("empty workspace must ErrWorkspaceEmpty, got %v", err)
	}
}

func skippedPos(sk []SkipRecord, path, reason string) bool {
	for _, s := range sk {
		if s.Path == path && s.Reason == reason {
			return true
		}
	}
	return false
}

func TestArchiveExtractRoundTrip(t *testing.T) {
	root := buildSampleTree(t)
	raw, _ := packToBytes(t, root, DefaultArchiveLimits())
	// 直接用内存归档写盘后复原
	src := filepath.Join(t.TempDir(), "snap.tar")
	if err := os.WriteFile(src, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	parent := t.TempDir()
	if _, err := ExtractSanitizedArchive(parent, src, DefaultArchiveLimits()); !errors.Is(err, os.ErrExist) {
		t.Fatalf("existing destination must be refused: %v", err)
	}
	dst := filepath.Join(parent, "extracted")
	stats, err := ExtractSanitizedArchive(dst, src, DefaultArchiveLimits())
	if err != nil {
		t.Fatal(err)
	}
	if stats.FileCount != 4 {
		t.Fatalf("extract file count %d, want 4", stats.FileCount)
	}
	if dir, err := os.Stat(dst); err != nil || dir.Mode().Perm() != 0o700 {
		t.Fatalf("destination must be private: %v %v", dir, err)
	}
	if b, err := os.ReadFile(filepath.Join(dst, "go.mod")); err != nil || string(b) != "module app\n" {
		t.Fatalf("round trip content mismatch: %v %q", err, b)
	}
	if _, err := os.Lstat(filepath.Join(dst, "passwd-link")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("symlink must not be materialized")
	}
	if _, err := os.Lstat(filepath.Join(dst, "vendor")); err == nil {
		t.Fatal("gitlink subdir must not be materialized (was excluded at pack time)")
	}
	fi, err := os.Stat(filepath.Join(dst, cmdServerMain()))
	if err != nil || fi.Mode().Perm() != 0o644 {
		t.Fatalf("normalized perm expected 0644: %v %v", err, fi)
	}
}

func TestExtractSanitizedIntoRequiresEmptyDestination(t *testing.T) {
	root := buildSampleTree(t)
	raw, _ := packToBytes(t, root, DefaultArchiveLimits())
	src := filepath.Join(t.TempDir(), "snap.tar")
	if err := os.WriteFile(src, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	occupied := filepath.Join(t.TempDir(), "occupied")
	if err := os.MkdirAll(occupied, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(occupied, "prev.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ExtractSanitizedInto(occupied, src, DefaultArchiveLimits()); err == nil {
		t.Fatal("non-empty destination must be refused")
	}

	empty := filepath.Join(t.TempDir(), "empty")
	if err := os.MkdirAll(empty, 0o755); err != nil {
		t.Fatal(err)
	}
	stats, err := ExtractSanitizedInto(empty, src, DefaultArchiveLimits())
	if err != nil {
		t.Fatal(err)
	}
	if stats.FileCount != 4 {
		t.Fatalf("extract file count %d, want 4", stats.FileCount)
	}
	if b, err := os.ReadFile(filepath.Join(empty, "go.mod")); err != nil || string(b) != "module app\n" {
		t.Fatalf("extracted content mismatch: %v %q", err, b)
	}
	if _, err := os.Lstat(filepath.Join(empty, "passwd-link")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("symlink must not be materialized")
	}
}

func cmdServerMain() string { return filepath.FromSlash("cmd/server/main.go") }

func TestArchiveExcludesGitPointer(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{".git", "source.txt"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("fixture"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	raw, stats := packToBytes(t, root, DefaultArchiveLimits())
	if stats.FileCount != 1 || stats.SkippedAgg["vcs-internal"] != 1 || bytes.Contains(raw, []byte(".git")) {
		t.Fatal("archive must contain only the source file")
	}
}

func TestSanitizeTarStreamUnknownHost(t *testing.T) {
	// 构造一份“来自不可信 KCI”的原始 tar：包含正常文件、逃逸路径、symlink 与硬链接。
	var malicious bytes.Buffer
	tw := tar.NewWriter(&malicious)
	mk := func(hdr *tar.Header, content string) {
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if content != "" {
			if _, err := tw.Write([]byte(content)); err != nil {
				t.Fatal(err)
			}
		}
	}
	now := time.Now()
	mk(&tar.Header{Name: "ok.txt", Mode: 0o644, Size: 5, ModTime: now, Typeflag: tar.TypeReg}, "hello")
	mk(&tar.Header{Name: ".git", Mode: 0o644, Size: 3, Typeflag: tar.TypeReg}, "ref")
	mk(&tar.Header{Name: "dir/.git/config", Mode: 0o644, Size: 3, Typeflag: tar.TypeReg}, "cfg")
	mk(&tar.Header{Name: "../escape.txt", Mode: 0o644, Size: 3, ModTime: now, Typeflag: tar.TypeReg}, "bad")
	_ = tw.WriteHeader(&tar.Header{Name: "lnk", Mode: 0o777, Typeflag: tar.TypeSymlink, ModTime: now, Linkname: "/etc/passwd"})
	_ = tw.WriteHeader(&tar.Header{Name: "hard", Mode: 0o644, Typeflag: tar.TypeLink, ModTime: now, Linkname: "ok.txt"})
	mk(&tar.Header{Name: "/absolute-entry.txt", Mode: 0o644, Size: 2, ModTime: now, Typeflag: tar.TypeReg}, "no")
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}

	var out1 bytes.Buffer
	stats, err := SanitizeTarStream(&out1, bytes.NewReader(malicious.Bytes()), DefaultArchiveLimits())
	if err != nil {
		t.Fatalf("sanitize: %v", err)
	}
	reasonPath := map[string]string{}
	for _, s := range stats.Skipped {
		reasonPath[s.Path] = s.Reason
	}
	if reasonPath["lnk"] != "symlink-or-special" {
		t.Errorf("symlink entry must be rejected: %+v", stats.Skipped)
	}
	if reasonPath["hard"] != "symlink-or-special" {
		t.Errorf("hardlink entry must be rejected: %+v", stats.Skipped)
	}
	if reasonPath["/absolute-entry.txt"] != "path-escape" {
		t.Errorf("absolute entry must be rejected: %+v", stats.Skipped)
	}
	if reasonPath["../escape.txt"] != "path-escape" {
		t.Errorf("parent escape entry must be rejected: %+v", stats.Skipped)
	}
	// 输出归档内只应有普通对象且规范化
	tr := tar.NewReader(bytes.NewReader(out1.Bytes()))
	sawOK := false
	count := 0
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		count++
		if hdr.Name == "ok.txt" {
			sawOK = true
		}
		if hdr.Uid != archiveUID || hdr.ModTime.Unix() != 0 {
			t.Fatalf("normalization failed: %s uid=%d mtime=%v", hdr.Name, hdr.Uid, hdr.ModTime)
		}
		if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeDir {
			t.Fatalf("illegal output type for %s", hdr.Name)
		}
	}
	if !sawOK || count != 1 || stats.SkippedAgg["vcs-internal"] != 2 {
		t.Fatal("sanitized archive must contain only the source file")
	}
	// 同输入再过一遍：完全一致的确定性输出
	var out2 bytes.Buffer
	if _, err := SanitizeTarStream(&out2, bytes.NewReader(malicious.Bytes()), DefaultArchiveLimits()); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out1.Bytes(), out2.Bytes()) {
		t.Fatal("sanitize output not deterministic")
	}
}

func copyTree(src, dst string) error {
	return filepath.Walk(src, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, rerr := filepath.Rel(src, p)
		if rerr != nil {
			return rerr
		}
		if rel == "." {
			return nil
		}
		target := filepath.Join(dst, rel)
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			link, lerr := os.Readlink(p)
			if lerr != nil {
				return lerr
			}
			return os.Symlink(link, target)
		case info.IsDir():
			return os.MkdirAll(target, info.Mode().Perm())
		case info.Mode().IsRegular():
			data, rerr := os.ReadFile(p)
			if rerr != nil {
				return rerr
			}
			return os.WriteFile(target, data, info.Mode().Perm())
		default:
			return nil
		}
	})
}
