// Package cifilter 输出侧日志净化器：剥离 ANSI 终端转义序列与控制字符、
// 去除凭据形态（默认接线 foundation internal/redact 的 DefaultRedactor，
// 亦可注入替换）、并按字节预算在 UTF-8 边界截断。
//
// 处理顺序固定为：控制字符清洗 → 脱敏 → 截断。脱敏必须在截断之前完成，
// 避免凭据样本因截断边界而残留在输出中。
package cifilter

import (
	"strings"
	"unicode/utf8"

	"github.com/Dailiduzhou/shipmate/internal/redact"
)

// DefaultMaxBytes 为未显式配置时单条日志切片的字节预算。
const DefaultMaxBytes = 8 * 1024

// truncSuffix 是截断标记，计入预算之内。
const truncSuffix = "\n...[truncated]"

// Redactor 为可注入的脱敏函数；未注入时使用 DefaultRedactor（接线
// foundation internal/redact），凭据净化在默认路径上不可被跳过。
type Redactor func(string) string

// Filter 按 Options 指定的脱敏器与预算净化日志文本。
type Filter struct {
	redact   Redactor
	maxBytes int
}

// DefaultRedactor 为默认脱敏器：委托 foundation internal/redact 的包级
// 默认实例（Canary 样本经 redact.RegisterCanary 显式注册）。具名导出，
// 供生产装配与测试直接引用，消除 nil 注入退化为恒等函数的静默兜底。
func DefaultRedactor(s string) string { return redact.RedactString(s) }

// New 构造日志净化器。redactor 为 nil 时使用 DefaultRedactor（foundation
// internal/redact 接线），不存在跳过脱敏的装配路径。
func New(redactor Redactor, maxBytes int) *Filter {
	if redactor == nil {
		redactor = DefaultRedactor
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}
	return &Filter{redact: redactor, maxBytes: maxBytes}
}

// MaxBytes 返回当前字节预算。
func (f *Filter) MaxBytes() int { return f.maxBytes }

// Result 为净化后的日志与元信息。
type Result struct {
	Text        string
	Truncated   bool
	InputBytes  int
	OutputBytes int
}

// Clean 净化一条日志文本。
func (f *Filter) Clean(raw string) Result {
	s := StripANSIAndControl(raw)
	s = f.redact(s)
	if len(s) <= f.maxBytes {
		return Result{Text: s, InputBytes: len(raw), OutputBytes: len(s)}
	}
	// 需要截断：标记计入预算，且落在完整的 UTF-8 起始字节上。
	mark := truncSuffix
	if f.maxBytes < len(mark)+2 {
		mark = "" // 预算过小时放弃标记，仅硬截断。
	}
	cut := f.maxBytes - len(mark)
	for cut > 0 && cut < len(s) && !utf8.RuneStart(s[cut]) {
		cut--
	}
	text := s[:cut] + mark
	return Result{Text: text, Truncated: true, InputBytes: len(raw), OutputBytes: len(text)}
}

// StripANSIAndControl 剥离 CSI/OSC/DCS 等终端转义序列与除 \n、\t 外的
// ASCII 控制字符，将 CRLF 与孤立 CR 归一化为 LF，并在解析失败时把
// 非法 UTF-8 字节替换为 U+FFFD。
func StripANSIAndControl(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		c := s[i]
		if c == 0x1b {
			i += escapeLen(s, i)
			continue
		}
		switch {
		case c == '\r':
			if i+1 < len(s) && s[i+1] == '\n' {
				i++ // 丢弃 CR，下一轮写出 LF。
				continue
			}
			b.WriteByte('\n')
			i++
		case c == '\n' || c == '\t':
			b.WriteByte(c)
			i++
		case c < 0x20 || c == 0x7f:
			i++
		default:
			r, size := utf8.DecodeRuneInString(s[i:])
			if r == utf8.RuneError && size == 1 {
				b.WriteRune(utf8.RuneError)
			} else {
				b.WriteString(s[i : i+size])
			}
			i += size
		}
	}
	return b.String()
}

// escapeLen 返回从 i 开始的转义序列的字节长度。
func escapeLen(s string, i int) int {
	n := len(s)
	if i+1 >= n {
		return 1
	}
	switch s[i+1] {
	case '[': // CSI：参数 0x30–0x3F + 中间字节 0x20–0x2F，终止符 0x40–0x7E。
		j := i + 2
		for j < n && ((s[j] >= 0x30 && s[j] <= 0x3f) || (s[j] >= 0x20 && s[j] <= 0x2f)) {
			j++
		}
		if j < n && s[j] >= 0x40 && s[j] <= 0x7e {
			return j + 1 - i
		}
		return j - i
	case ']', 'P', 'X', '^', '_': // OSC/DCS/SOS/PM/APC：BEL 或 ST 终止。
		j := i + 2
		for j < n {
			if s[j] == 0x07 {
				return j + 1 - i
			}
			if s[j] == 0x1b && j+1 < n && s[j+1] == '\\' {
				return j + 2 - i
			}
			j++
		}
		return j - i
	default:
		// 两字符转义（NEL/RI/charset 引入等）；charset 引入符后跟一个中间字节
		// 与终止符，如 ESC ( B，一并吞灭。
		if s[i+1] >= 0x20 && s[i+1] <= 0x2f {
			j := i + 2
			for j < n && s[j] >= 0x20 && s[j] <= 0x2f {
				j++
			}
			if j < n {
				return j + 1 - i
			}
			return j - i
		}
		return 2
	}
}
