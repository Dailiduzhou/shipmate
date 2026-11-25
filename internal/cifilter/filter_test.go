package cifilter

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestStripANSIAndControl(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"csi_color", "\x1b[31mFAIL\x1b[0m build", "FAIL build"},
		{"csi_cursor", "\x1b[2K\x1b[1Gprogress", "progress"},
		{"csi_256", "\x1b[38;5;196mERROR\x1b[0m", "ERROR"},
		{"osc_hyperlink", "\x1b]8;;http://ev\x07text\x1b]8;;\x07", "text"},
		{"osc_st_terminator", "\x1b]0;title\x1b\\rest", "rest"},
		{"dcs", "\x1bP0|r\x1b\\ok", "ok"},
		{"charset_two_char_escape", "\x1b(Bplain", "plain"},
		{"bare_cr_to_lf", "a\rb", "a\nb"},
		{"crlf_normalized", "a\r\nb", "a\nb"},
		{"keep_tab_newline", "a\tb\nc", "a\tb\nc"},
		{"strip_bel_backspace", "a\x07b\x08c\x00d", "abcd"},
		{"strip_del", "x\x7fy", "xy"},
		{"plain_passthrough", "编译错误: undefined: Foo", "编译错误: undefined: Foo"},
		{"invalid_utf8_replaced", "ab\xff" + "cd", "ab\ufffdcd"},
		{"unterminated_csi", "尾部不完整\x1b[12", "尾部不完整"},
		{"trailing_lone_esc", "ends with esc\x1b", "ends with esc"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := StripANSIAndControl(tc.in); got != tc.want {
				t.Fatalf("StripANSIAndControl(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestCleanRedactionBeforeTruncation(t *testing.T) {
	callCount := 0
	f := New(func(s string) string {
		callCount++
		if !strings.Contains(s, "ghp_") {
			t.Fatalf("redactor 必须看到截断前的完整文本，收到: %q", s)
		}
		return strings.ReplaceAll(s, "ghp_secretcanary123", "[REDACTED]")
	}, 32)
	in := "ghp_secretcanary123" + strings.Repeat(" tail", 20)
	res := f.Clean(in)
	if !res.Truncated {
		t.Fatalf("期望触发截断")
	}
	if strings.Contains(res.Text, "ghp_secretcanary123") {
		t.Fatalf("输出残留 Canary 凭据: %q", res.Text)
	}
	if !strings.Contains(res.Text, "[REDACTED]") {
		t.Fatalf("输出应包含打码标记: %q", res.Text)
	}
	if callCount != 1 {
		t.Fatalf("redactor 调用次数 = %d, want 1", callCount)
	}
	if res.OutputBytes != len(res.Text) || res.InputBytes != len(in) {
		t.Fatalf("统计字段错误: %+v", res)
	}
}

func TestCleanRespectsBudget(t *testing.T) {
	f := New(nil, 64)
	avery := strings.Repeat("A", 2000)
	res := f.Clean(avery)
	if !res.Truncated || len(res.Text) != 64 {
		t.Fatalf("len=%d truncated=%v, want 64/true, text=%q", len(res.Text), res.Truncated, res.Text)
	}
	if !strings.HasSuffix(res.Text, truncSuffix) {
		t.Fatalf("截断标记缺失: %q", res.Text)
	}
}

func TestCleanUTF8Boundary(t *testing.T) {
	// 预算切在多字节码点中间时必须回退到码点边界。
	f := New(nil, 20)
	in := strings.Repeat("界", 30) // 每个汉字 3 字节。
	res := f.Clean(in)
	if !utf8.ValidString(res.Text) {
		t.Fatalf("截断输出不是合法 UTF-8: %q", res.Text)
	}
	if len(res.Text) > 20 {
		t.Fatalf("超出预算: %d bytes", len(res.Text))
	}
}

func TestCleanNoTruncationUnderBudget(t *testing.T) {
	f := New(nil, 128)
	res := f.Clean("短日志")
	if res.Truncated || res.Text != "短日志" {
		t.Fatalf("预算内不应截断: %+v", res)
	}
}

func TestCleanTinyBudget(t *testing.T) {
	f := New(nil, 10)
	res := f.Clean(strings.Repeat("x", 100))
	if len(res.Text) > 10 {
		t.Fatalf("预算 %d 应被硬性遵守, got %d bytes", f.MaxBytes(), len(res.Text))
	}
	if !res.Truncated {
		t.Fatalf("期望 Truncated=true")
	}
}

func TestDefaults(t *testing.T) {
	f := New(nil, 0)
	if f.MaxBytes() != DefaultMaxBytes {
		t.Fatalf("默认预算 = %d, want %d", f.MaxBytes(), DefaultMaxBytes)
	}
}

func TestDefaultRedactorDelegatesToFoundation(t *testing.T) {
	token := "ghp_" + strings.Repeat("A", 36)
	got := DefaultRedactor("push using " + token)
	if strings.Contains(got, token) {
		t.Fatalf("GitHub Token 未被打码: %q", got)
	}
	if !strings.Contains(got, "[REDACTED:github_token]") {
		t.Fatalf("应产出 foundation 打码占位符: %q", got)
	}
	dsn := "postgres://app_user:hunter2secret@db.internal:5432/app"
	got = DefaultRedactor(dsn)
	if strings.Contains(got, "hunter2secret") {
		t.Fatalf("连接串密码未被打码: %q", got)
	}
	if !strings.Contains(got, "[REDACTED:conn_string]") {
		t.Fatalf("应产出连接串打码占位符: %q", got)
	}
}

func TestNewNilRedactorWiresFoundationDefault(t *testing.T) {
	f := New(nil, 256)
	token := "gho_" + strings.Repeat("b", 36)
	res := f.Clean("Clone complete using token " + token)
	// nil 注入必须接线 foundation 默认脱敏器：装配遗漏不允许造成凭据残留。
	if strings.Contains(res.Text, token) {
		t.Fatalf("nil 注入残留凭据: %q", res.Text)
	}
	if !strings.Contains(res.Text, "[REDACTED:github_token]") {
		t.Fatalf("nil 注入应接线 foundation 默认脱敏器: %q", res.Text)
	}
}
