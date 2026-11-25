package policy

import (
	"strings"
	"unicode/utf8"
)

// maxPathBytes 为单条仓库相对路径的长度上限。
const maxPathBytes = 512

// CheckPatchShape 校验补丁形态白名单：仅允许普通 UTF-8 文本文件
// （Git mode 100644）的新增、修改、删除与重命名。
//
// 硬拦截（SEC08）：符号链接（120000）、子模块/gitlink（160000）、
// 可执行位/权限变更（如 100755）、其他非白名单 mode、路径穿越（..）、
// 绝对路径、`.git` 目录写入、控制字符路径、超长路径。
func CheckPatchShape(changes []FileChange) *Error {
	for _, ch := range changes {
		oldMode := ch.OldMode
		if oldMode == "" {
			oldMode = "100644"
		}
		newMode := ch.NewMode
		if newMode == "" {
			newMode = "100644"
		}
		for _, m := range []struct {
			side string
			mode string
		}{
			{"old", oldMode},
			{"new", newMode},
		} {
			if m.mode != "100644" {
				return patchf("拒绝 %s 侧 git mode %s（仅允许普通文件 100644）：git %s mode %q",
					ch.NewPath, m.mode, m.side, m.mode)
			}
		}
		if ch.NewPath != "" {
			if err := checkRepoRelPath(ch.NewPath); err != nil {
				return err
			}
		}
		if ch.OldPath != "" {
			if err := checkRepoRelPath(ch.OldPath); err != nil {
				return err
			}
		}
		// Added 的内容已在装配时存在；Modified/Renamed 的内容在
		// ResolveChanges 中核验。此处不重复校验（信任边界单次校验）。
	}
	return nil
}

// checkRepoRelPath 校验仓库相对路径：拒绝越界、绝对路径、控制字符与
// .git 目录。
func checkRepoRelPath(p string) *Error {
	if p == "" {
		return requestf("路径为空")
	}
	if len(p) > maxPathBytes {
		return requestf("路径超过 %d 字节: %q", maxPathBytes, p)
	}
	if strings.HasPrefix(p, "/") {
		return patchf("拒绝绝对路径: %q", p)
	}
	if strings.Contains(p, "\\") {
		return requestf("路径包含反斜杠: %q", p)
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			return requestf("路径包含控制字符: %q", p)
		}
	}
	for _, comp := range strings.Split(p, "/") {
		switch comp {
		case "", ".":
			return requestf("路径包含空/当前目录组件: %q", p)
		case "..":
			return patchf("拒绝路径穿越 ..: %q", p)
		case ".git":
			return patchf("拒绝写入 .git 目录: %q", p)
		}
	}
	return nil
}

// CheckRepoReadPath 校验 repo.read 的读取路径（同样拒绝 .. 与绝对路径；
// 越界读取在入参层直接整单拒绝，而非跳过）。
func CheckRepoReadPath(p string) *Error {
	if len(p) > maxPathBytes {
		return requestf("路径超过 %d 字节: %q", maxPathBytes, p)
	}
	if strings.HasPrefix(p, "/") {
		return requestf("拒绝绝对路径: %q", p)
	}
	for _, comp := range strings.Split(p, "/") {
		switch comp {
		case ".":
			return requestf("路径包含当前目录组件: %q", p)
		case "..":
			return requestf("拒绝路径穿越 ..: %q", p)
		}
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			return requestf("路径包含控制字符: %q", p)
		}
	}
	return nil
}

// CheckTextContent 拒绝非 UTF-8 或含 NUL 的“二进制”内容。
func CheckTextContent(content []byte) *Error {
	if !utf8.Valid(content) {
		return patchf("拒绝二进制/非 UTF-8 文件内容")
	}
	if strings.IndexByte(string(content), 0) >= 0 {
		return patchf("拒绝二进制/非 UTF-8 文件内容（含 NUL 字节）")
	}
	return nil
}
