package policy

import "strings"

// line 为带换行语义的文件行（NL=false 仅允许出现在文件末行）。
type line struct {
	text string
	nl   bool
}

func splitFileLines(content []byte) []line {
	if len(content) == 0 {
		return nil
	}
	parts := strings.SplitAfter(string(content), "\n")
	out := make([]line, 0, len(parts))
	for _, p := range parts {
		if p == "" {
			continue // SplitAfter 在以 \n 结尾时产生的尾后空段。
		}
		out = append(out, line{text: strings.TrimSuffix(p, "\n"), nl: strings.HasSuffix(p, "\n")})
	}
	return out
}

func joinFileLines(lines []line) []byte {
	var b strings.Builder
	for _, l := range lines {
		b.WriteString(l.text)
		if l.nl {
			b.WriteByte('\n')
		}
	}
	return []byte(b.String())
}

// ApplyHunks 在纯内存数据（基准文件内容字节）上应用 hunk，产出逐字节
// 精确的新文件内容。校验：hunk 有序不重叠、上下文与基准内容一致、
// 旧侧行数与头部声明一致、\ No newline 标记仅作用于文件末行。
func ApplyHunks(base []byte, hunks []Hunk) ([]byte, *Error) {
	baseLines := splitFileLines(base)
	var out []line
	pos := 0 // 下一个未消费的基准行下标。
	for _, h := range hunks {
		start0 := h.OldStart - 1
		// 新文件形式的 @@ -0,0 hunki 由 Added 分支处理，不进入本函数。
		if start0 < pos {
			return nil, requestf("hunk 乱序或重叠: 期望起点 >= %d，实际 @@ -%d,%d", pos+1, h.OldStart, h.OldCount)
		}
		if start0 > len(baseLines) {
			return nil, requestf("hunk 起点 %d 超出基准文件行数 %d", h.OldStart, len(baseLines))
		}
		out = append(out, baseLines[pos:start0]...)
		pos = start0
		produced := make([]line, 0, len(h.Lines))
		for _, hl := range h.Lines {
			switch hl.Op {
			case ' ':
				if pos >= len(baseLines) {
					return nil, requestf("补丁上下文超出文件末尾: %q", hl.Text)
				}
				bl := baseLines[pos]
				if bl.text != hl.Text {
					return nil, requestf("补丁上下文不匹配（第 %d 行）: 期望 %q，实际 %q", pos+1, hl.Text, bl.text)
				}
				if hl.OldNoNL || hl.NewNoNL {
					// 无行末换行标记只能指向基准文件最后一行。
					if pos != len(baseLines)-1 {
						return nil, requestf("\\ No newline 标记只能作用于文件末行")
					}
					bl = line{text: hl.Text, nl: false}
				} else if !bl.nl {
					return nil, requestf("基准末行缺少换行而补丁未声明 \\ No newline（第 %d 行）", pos+1)
				}
				produced = append(produced, bl)
				pos++
			case '-':
				if pos >= len(baseLines) {
					return nil, requestf("补丁删除行超出文件末尾: %q", hl.Text)
				}
				bl := baseLines[pos]
				if bl.text != hl.Text {
					return nil, requestf("补丁删除行不匹配（第 %d 行）: 期望 %q，实际 %q", pos+1, hl.Text, bl.text)
				}
				if hl.OldNoNL {
					if pos != len(baseLines)-1 || bl.nl {
						return nil, requestf("\\ No newline 标记与基准内容不符（第 %d 行）", pos+1)
					}
				} else if !bl.nl {
					return nil, requestf("基准末行缺少换行而补丁未声明 \\ No newline（第 %d 行）", pos+1)
				}
				pos++
			case '+':
				produced = append(produced, line{text: hl.Text, nl: !hl.NewNoNL})
			}
		}
		out = append(out, produced...)
	}
	out = append(out, baseLines[pos:]...)
	// 终局一致性：未换行只允许出现在拼接结果的最后一行。
	for i := 0; i < len(out); i++ {
		if !out[i].nl && i != len(out)-1 {
			return nil, requestf("拼接结果在非末行 %d 出现缺失换行", i+1)
		}
	}
	return joinFileLines(out), nil
}

// ResolvedChange 为结合基准内容完成形态/内容解析后的最终变更。
type ResolvedChange struct {
	Kind    ChangeKind
	DelPath string // 被删除（或改名前）的路径；非删除/改名为空
	Path    string // 变更后最终路径
	Content []byte // Added/Modified/Renamed 的新内容；Deleted 为 nil
}

// ResolveChanges 对解析出的 FileChange 逐个落实内容：Modified 与带改动
// 的 Renamed 需要基准文件内容（经 fetch 回调注入，纯内存数据），并完成
// UTF-8 与 NUL 检查（补丁形态：拒绝二进制/非 UTF-8）。
func ResolveChanges(changes []FileChange, fetchBase func(path string) ([]byte, error)) ([]ResolvedChange, *Error) {
	resolved := make([]ResolvedChange, 0, len(changes))
	for _, ch := range changes {
		rc := ResolvedChange{Kind: ch.Kind, DelPath: "", Path: ch.NewPath}
		switch ch.Kind {
		case KindAdded:
			rc.Content = ch.NewContent
			if err := CheckTextContent(rc.Content); err != nil {
				return nil, err
			}
		case KindModified:
			base, err := fetchBase(ch.OldPath)
			if err != nil {
				return nil, &Error{ErrCode: ErrCodeRequestInvalid, Status: StatusRequestInvalid,
					Detail: "获取基准文件 " + ch.OldPath + " 失败: " + err.Error()}
			}
			content, aerr := ApplyHunks(base, ch.Hunks)
			if aerr != nil {
				return nil, aerr
			}
			rc.Content = content
			if err := CheckTextContent(rc.Content); err != nil {
				return nil, err
			}
		case KindDeleted:
			rc.DelPath = ch.OldPath
			rc.Path = ""
		case KindRenamed:
			rc.DelPath = ch.OldPath
			base, err := fetchBase(ch.OldPath)
			if err != nil {
				return nil, &Error{ErrCode: ErrCodeRequestInvalid, Status: StatusRequestInvalid,
					Detail: "获取基准文件 " + ch.OldPath + " 失败: " + err.Error()}
			}
			var content []byte
			if len(ch.Hunks) == 0 {
				content = base // 纯改名：内容逐字节保持。
			} else {
				c, aerr := ApplyHunks(base, ch.Hunks)
				if aerr != nil {
					return nil, aerr
				}
				content = c
			}
			rc.Content = content
			if err := CheckTextContent(rc.Content); err != nil {
				return nil, err
			}
		default:
			return nil, requestf("未知补丁形态 %q", ch.Kind)
		}
		resolved = append(resolved, rc)
	}
	return resolved, nil
}
