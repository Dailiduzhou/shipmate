package policy

import (
	"regexp"
	"strconv"
	"strings"
)

// ChangeKind 为单个文件的补丁形态。
type ChangeKind string

const (
	KindAdded    ChangeKind = "added"
	KindModified ChangeKind = "modified"
	KindDeleted  ChangeKind = "deleted"
	KindRenamed  ChangeKind = "renamed"
)

// HunkLine 为 hunk 内的一行：Op ∈ {' ', '-', '+'}；Text 为不含行终止符的
// 文本；“\ No newline at end of file” 标记映射为 OldNoNL/NewNoNL。
type HunkLine struct {
	Op      byte
	Text    string
	OldNoNL bool
	NewNoNL bool
}

// Hunk 为一段标准上下文补丁。
type Hunk struct {
	OldStart, OldCount int
	NewStart, NewCount int
	Lines              []HunkLine
}

// FileChange 为解析出的一个文件的完整补丁意图。
//
// 路径已剥离 a/、b/ 前缀并完成 C 风格解引用；Mode 为 git 数值 mode
// 字符串（如 "100644"、"100755"、"120000"），未声明时为空。
type FileChange struct {
	Kind       ChangeKind
	OldPath    string // Modified/Deleted 的目标路径；Renamed 的原路径
	NewPath    string // Added/Modified/Renamed 的最终路径
	OldMode    string
	NewMode    string
	Hunks      []Hunk // Renamed 纯改名时为空
	NewContent []byte // Added 时由补丁直接装配的完整新内容
}

var (
	hunkHeaderRe = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)
	indexLineRe  = regexp.MustCompile(`^index [0-9a-f]+\.\.[0-9a-f]+(?: ([0-9]{5,6}))?$`)
	binaryLineRe = regexp.MustCompile(`^(?:Binary files .* differ|GIT binary patch|delta |literal )`)
)

// ParseUnifiedDiff 解析 git 风格 Unified Diff，仅接受以 “diff --git ” 分节
// 开头的标准 git 输出。
//
// 拒绝：二进制段、copy 分节、结构行非法、hunk 计数不符、无上下文的纯
// 插入 hunk（@@ -l,0，位置歧义；标准 `git diff` 恒带上下文）、
// 无 ---/+++ 声明却含 hunk 的分节。
func ParseUnifiedDiff(diff string) ([]FileChange, *Error) {
	lines := strings.Split(diff, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1] // 丢弃结构性的尾随换行。
	}
	if len(lines) == 0 {
		return nil, requestf("unified_diff 为空")
	}

	var changes []FileChange
	var sec *diffSection
	flush := func() *Error {
		if sec == nil {
			return nil
		}
		fc, err := sec.toFileChange()
		if err != nil {
			return err
		}
		changes = append(changes, fc)
		sec = nil
		return nil
	}

	for i := 0; i < len(lines); i++ {
		line := strings.TrimSuffix(lines[i], "\r")
		switch {
		case strings.HasPrefix(line, "diff --git "):
			if err := flush(); err != nil {
				return nil, err
			}
			sec = &diffSection{}
		case sec == nil:
			return nil, requestf("unified diff 必须以 diff --git 分节开头，首行 %q", line)
		case binaryLineRe.MatchString(line):
			return nil, patchf("拒绝二进制补丁")
		case strings.HasPrefix(line, "old mode "):
			sec.oldMode = strings.TrimSpace(strings.TrimPrefix(line, "old mode "))
		case strings.HasPrefix(line, "new mode "):
			sec.newMode = strings.TrimSpace(strings.TrimPrefix(line, "new mode "))
		case strings.HasPrefix(line, "new file mode "):
			sec.newFileMode = strings.TrimSpace(strings.TrimPrefix(line, "new file mode "))
			sec.hasNewFileMode = true
		case strings.HasPrefix(line, "deleted file mode "):
			sec.deletedFileMode = strings.TrimSpace(strings.TrimPrefix(line, "deleted file mode "))
			sec.hasDeletedFileMode = true
		case strings.HasPrefix(line, "similarity index "), strings.HasPrefix(line, "dissimilarity index "):
			sec.isRename = true
		case strings.HasPrefix(line, "rename from "):
			p, err := unquotePath(strings.TrimSpace(strings.TrimPrefix(line, "rename from ")))
			if err != nil {
				return nil, err
			}
			sec.renameFrom = p
			sec.isRename = true
		case strings.HasPrefix(line, "rename to "):
			p, err := unquotePath(strings.TrimSpace(strings.TrimPrefix(line, "rename to ")))
			if err != nil {
				return nil, err
			}
			sec.renameTo = p
		case strings.HasPrefix(line, "copy from "), strings.HasPrefix(line, "copy to "):
			return nil, patchf("拒绝 copy 分节（仅允许新增/修改/删除/重命名）")
		case strings.HasPrefix(line, "index "):
			m := indexLineRe.FindStringSubmatch(line)
			if m == nil {
				return nil, requestf("index 行格式非法: %q", line)
			}
			if m[1] != "" {
				sec.indexMode = m[1]
			}
		case strings.HasPrefix(line, "--- "), strings.HasPrefix(line, "+++ "):
			p, isNull, err := parseMarkerLine(line)
			if err != nil {
				return nil, err
			}
			if strings.HasPrefix(line, "--- ") {
				sec.markerOldPath, sec.markerOldNull = p, isNull
			} else {
				sec.markerNewPath, sec.markerNewNull = p, isNull
			}
		case strings.HasPrefix(line, "@@ "):
			if sec == nil {
				return nil, requestf("hunk 出现在分节之外")
			}
			h, err := parseHunkHeader(line)
			if err != nil {
				return nil, err
			}
			consumed, err := consumeHunk(lines, i+1, &h)
			if err != nil {
				return nil, err
			}
			if h.OldCount == 0 && h.OldStart != 0 {
				return nil, requestf("拒绝无上下文的纯插入 hunk @@ -%d,0（位置歧义）", h.OldStart)
			}
			sec.hunks = append(sec.hunks, h)
			i = consumed - 1 // 外层 for 的 i++ 将推进回 consumed。
		default:
			return nil, requestf("无法识别的 diff 结构行 %q", line)
		}
	}
	if err := flush(); err != nil {
		return nil, err
	}
	if len(changes) == 0 {
		return nil, requestf("unified_diff 不包含任何文件变更")
	}
	return changes, nil
}

// consumeHunk 自 lines[start] 起消费 hunk 内容行，返回下一个未消费行下标。
// 行数不足/过量或行序非法直接拒绝。
func consumeHunk(lines []string, start int, h *Hunk) (int, *Error) {
	oldSeen, newSeen := 0, 0
	i := start
	applyMarker := func() *Error {
		if len(h.Lines) == 0 || !h.hasMarkerTarget() {
			return requestf("\\ No newline 标记位置非法")
		}
		last := &h.Lines[len(h.Lines)-1]
		switch last.Op {
		case '-':
			last.OldNoNL = true
		case '+':
			last.NewNoNL = true
		default: // 上下文行：旧新两侧同缺行末换行。
			last.OldNoNL, last.NewNoNL = true, true
		}
		return nil
	}
	for i < len(lines) {
		body := strings.TrimSuffix(lines[i], "\r")
		switch {
		case body == "":
			// 空行不可能是 hunk 内容行（前缀字符恒存在），视为 hunk 结束。
			if oldSeen < h.OldCount || newSeen < h.NewCount {
				return 0, requestf("hunk 行数不足: 声明 -%d,%d +%d,%d，实得 -%d +%d",
					h.OldStart, h.OldCount, h.NewStart, h.NewCount, oldSeen, newSeen)
			}
			return i, nil
		case body[0] == ' ' || body[0] == '-' || body[0] == '+':
			if (body[0] == ' ' || body[0] == '-') && oldSeen >= h.OldCount {
				return 0, requestf("hunk 旧侧行数超出声明: %q", body)
			}
			if (body[0] == ' ' || body[0] == '+') && newSeen >= h.NewCount {
				return 0, requestf("hunk 新侧行数超出声明: %q", body)
			}
			hl := HunkLine{Op: body[0], Text: body[1:]}
			if body[0] == ' ' || body[0] == '-' {
				oldSeen++
			}
			if body[0] == ' ' || body[0] == '+' {
				newSeen++
			}
			h.Lines = append(h.Lines, hl)
			i++
		case body[0] == '\\':
			if err := applyMarker(); err != nil {
				return 0, err
			}
			i++
		default:
			if oldSeen < h.OldCount || newSeen < h.NewCount {
				return 0, requestf("hunk 行数不足: 声明 -%d,%d +%d,%d，实得 -%d +%d",
					h.OldStart, h.OldCount, h.NewStart, h.NewCount, oldSeen, newSeen)
			}
			return i, nil
		}
	}
	if oldSeen < h.OldCount || newSeen < h.NewCount {
		return 0, requestf("hunk 行数不足: 声明 -%d,%d +%d,%d，实得 -%d +%d",
			h.OldStart, h.OldCount, h.NewStart, h.NewCount, oldSeen, newSeen)
	}
	return i, nil
}

func (h *Hunk) hasMarkerTarget() bool { return len(h.Lines) > 0 }

type diffSection struct {
	oldMode, newMode     string
	newFileMode          string
	deletedFileMode      string
	indexMode            string
	hasNewFileMode       bool
	hasDeletedFileMode   bool
	isRename             bool
	renameFrom, renameTo string
	markerOldPath        string
	markerNewPath        string
	markerOldNull        bool
	markerNewNull        bool
	hunks                []Hunk
}

func (s *diffSection) toFileChange() (FileChange, *Error) {
	hasMarkers := s.markerOldPath != "" || s.markerNewPath != "" || s.markerOldNull || s.markerNewNull
	if s.isRename && s.renameFrom == "" && s.renameTo == "" {
		return FileChange{}, requestf("rename 分节缺少 rename from/to")
	}
	if len(s.hunks) > 0 && !hasMarkers && !s.isRename {
		return FileChange{}, requestf("分节含 hunk 但缺少 ---/+++ 路径标记")
	}
	depth := func() string {
		if s.oldMode != "" {
			return s.oldMode
		}
		if s.hasDeletedFileMode {
			return s.deletedFileMode
		}
		return s.indexMode
	}
	newm := func() string {
		if s.newMode != "" {
			return s.newMode
		}
		if s.hasNewFileMode {
			return s.newFileMode
		}
		return s.indexMode
	}

	fc := FileChange{Hunks: s.hunks}
	switch {
	case s.isRename:
		fc.Kind = KindRenamed
		fc.OldPath, fc.NewPath = s.renameFrom, s.renameTo
		if s.markerOldPath != "" && s.markerOldPath != fc.OldPath {
			return fc, requestf("rename 分节 --- 路径 %q 与 rename from %q 不一致", s.markerOldPath, fc.OldPath)
		}
		if s.markerNewPath != "" && s.markerNewPath != fc.NewPath {
			return fc, requestf("rename 分节 +++ 路径 %q 与 rename to %q 不一致", s.markerNewPath, fc.NewPath)
		}
	case s.hasNewFileMode:
		fc.Kind = KindAdded
		fc.NewPath = s.markerNewPath
		if !s.markerOldNull {
			return fc, requestf("new file 分节 --- 必须为 /dev/null")
		}
		if len(s.hunks) != 1 {
			return fc, requestf("added 分节应恰有一个 hunk（got %d）", len(s.hunks))
		}
		if fc.NewPath == "" {
			return fc, requestf("new file 分节缺少 +++ 路径")
		}
		var b strings.Builder
		for _, hl := range s.hunks[0].Lines {
			if hl.Op != '+' {
				return fc, requestf("added 分节出现非 '+' 行")
			}
			b.WriteString(hl.Text)
			if !hl.NewNoNL {
				b.WriteByte('\n')
			}
		}
		fc.NewContent = []byte(b.String())
	case s.hasDeletedFileMode:
		fc.Kind = KindDeleted
		fc.OldPath = s.markerOldPath
		if !s.markerNewNull {
			return fc, requestf("deleted file 分节 +++ 必须为 /dev/null")
		}
		if fc.OldPath == "" {
			return fc, requestf("deleted file 分节缺少 --- 路径")
		}
		for _, h := range s.hunks {
			for _, hl := range h.Lines {
				if hl.Op != '-' {
					return fc, requestf("deleted 分节出现非 '-' 行")
				}
			}
		}
	default:
		fc.Kind = KindModified
		fc.OldPath, fc.NewPath = s.markerOldPath, s.markerNewPath
		if fc.OldPath == "" || fc.NewPath == "" {
			return fc, requestf("分节缺少 ---/+++ 路径标记")
		}
		if s.markerOldNull || s.markerNewNull {
			return fc, requestf("非 new/deleted 分节不允许 /dev/null 路径标记")
		}
		if fc.OldPath != fc.NewPath && !s.isRename {
			return fc, requestf("--- 路径 %q 与 +++ 路径 %q 不一致且未声明 rename", fc.OldPath, fc.NewPath)
		}
		if len(s.hunks) == 0 {
			return fc, requestf("modified 分节不含任何 hunk")
		}
	}
	fc.OldMode = depth()
	fc.NewMode = newm()
	return fc, nil
}

func parseMarkerLine(line string) (string, bool, *Error) {
	prefix := "--- "
	if strings.HasPrefix(line, "+++ ") {
		prefix = "+++ "
	}
	rest := strings.TrimPrefix(line, prefix)
	if i := strings.IndexByte(rest, '\t'); i >= 0 {
		rest = rest[:i] // 剥离 \t<时间戳>（git 对带空格路径的变体输出）。
	}
	if rest == "/dev/null" {
		return "", true, nil
	}
	p, err := unquotePath(rest)
	if err != nil {
		return "", false, err
	}
	if len(p) < 3 || (p[:2] != "a/" && p[:2] != "b/") {
		return "", false, requestf("路径标记 %q 缺少 a/ 或 b/ 前缀", line)
	}
	return p[2:], false, nil
}

func parseHunkHeader(line string) (Hunk, *Error) {
	m := hunkHeaderRe.FindStringSubmatch(line)
	if m == nil {
		return Hunk{}, requestf("hunk 头部格式非法: %q", line)
	}
	atoi := func(s string, def int) (int, *Error) {
		if s == "" {
			return def, nil
		}
		n, err := strconv.Atoi(s)
		if err != nil || n < 0 {
			return 0, requestf("hunk 头部数字非法: %q", line)
		}
		return n, nil
	}
	oldStart, err := atoi(m[1], 0)
	if err != nil {
		return Hunk{}, err
	}
	oldCount, err := atoi(m[2], 1)
	if err != nil {
		return Hunk{}, err
	}
	newStart, err := atoi(m[3], 0)
	if err != nil {
		return Hunk{}, err
	}
	newCount, err := atoi(m[4], 1)
	if err != nil {
		return Hunk{}, err
	}
	if oldCount == 0 && newCount == 0 {
		return Hunk{}, requestf("空 hunk: %q", line)
	}
	return Hunk{OldStart: oldStart, OldCount: oldCount, NewStart: newStart, NewCount: newCount}, nil
}

// unquotePath 解析 git 的 C 风格带引号路径（"a/spa ce"、八进制转义）；
// 未加引号时原样返回。
func unquotePath(s string) (string, *Error) {
	if !strings.HasPrefix(s, "\"") {
		return s, nil
	}
	if !strings.HasSuffix(s, "\"") || len(s) < 2 {
		return "", requestf("路径引号未闭合: %q", s)
	}
	body := s[1 : len(s)-1]
	var b strings.Builder
	for i := 0; i < len(body); i++ {
		c := body[i]
		if c != '\\' {
			b.WriteByte(c)
			continue
		}
		if i+1 >= len(body) {
			return "", requestf("路径转义序列非法: %q", s)
		}
		i++
		switch body[i] {
		case '\\', '"':
			b.WriteByte(body[i])
		case 'n':
			b.WriteByte('\n')
		case 't':
			b.WriteByte('\t')
		case 'r':
			b.WriteByte('\r')
		case 'a', 'b', 'f', 'v':
			// 控制字符路径一律拒绝，无需精确还原。
			return "", requestf("路径含控制字符转义 \\%c", body[i])
		case '0', '1', '2', '3', '4', '5', '6', '7':
			oct := string(body[i])
			for k := 0; k < 2 && i+1 < len(body) && body[i+1] >= '0' && body[i+1] <= '7'; k++ {
				i++
				oct += string(body[i])
			}
			v, err := strconv.ParseUint(oct, 8, 8)
			if err != nil {
				return "", requestf("路径八进制转义非法: %q", s)
			}
			b.WriteByte(byte(v))
		default:
			return "", requestf("路径未识别的转义 \\%c", body[i])
		}
	}
	return b.String(), nil
}
