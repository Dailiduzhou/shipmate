package sandbox

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// MaxPathBytes 为单条相对路径长度上限（fsck 常量，含中间目录组件）。
const MaxPathBytes = 4096

// ValidateRelPath 校验一条工作区相对路径：
//   - 必须是相对路径（绝对路径 / `..` 逃逸 / 空段 / NUL / 反斜杠一律拒绝）；
//   - 返回按 filepath.Clean 规范化后的工作区内安全路径。
//
// 该函数只做静态字符串校验，不触碰文件系统；符号链接校验由 ValidateNoSymlink 完成。
func ValidateRelPath(relPath string) (string, error) {
	if relPath == "" {
		return "", ErrRelPathEscape
	}
	if len(relPath) > MaxPathBytes {
		return "", ErrRelPathEscape
	}
	if strings.ContainsRune(relPath, 0) {
		return "", ErrRelPathEscape
	}
	if strings.ContainsRune(relPath, '\\') {
		// 反斜杠在 POSIX 语义下是普通字符，但极易构成跨平台歧义路径，一律拒绝。
		return "", ErrRelPathEscape
	}
	if filepath.IsAbs(relPath) {
		return "", ErrRelPathEscape
	}
	cleaned := filepath.Clean(relPath)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", ErrRelPathEscape
	}
	for _, part := range strings.Split(cleaned, string(filepath.Separator)) {
		if part == "" || part == "." || part == ".." {
			return "", ErrRelPathEscape
		}
		// 目录内禁用 Windows 保留设备名与控制字符组件（风险面收敛）。
		if strings.ContainsAny(part, ":*?\"<>|") {
			return "", ErrRelPathEscape
		}
	}
	return cleaned, nil
}

// ValidateNoSymlink 对既存的每个祖先组件执行 Lstat，只要存在符号链接即拒绝，
// 防止任何“经符号链接写入/逃逸工作区”路径（SEC08 symlink 维度）。
// missing 祖先组件被视为安全（将由调用方创建普通目录）。
func ValidateNoSymlink(rootDir, relPath string) error {
	components := strings.Split(filepath.ToSlash(relPath), "/")
	probe := rootDir
	for _, part := range components {
		probe = filepath.Join(probe, part)
		info, err := os.Lstat(probe)
		if errors.Is(err, os.ErrNotExist) {
			continue // 尚不存在的部分不含链接
		}
		if err != nil {
			return err
		}
		m := info.Mode()
		if m&os.ModeSymlink != 0 || m&(os.ModeDevice|os.ModeCharDevice|os.ModeNamedPipe) != 0 || m&os.ModeSocket != 0 {
			return ErrNotRegularFile
		}
	}
	return nil
}

// SafeJoin 返回 rootDir 与已校验 relPath 的物理连接路径。
// 调用方必须先经过 ValidateRelPath。
func SafeJoin(rootDir, validatedRelPath string) string {
	return filepath.Join(rootDir, filepath.FromSlash(validatedRelPath))
}
