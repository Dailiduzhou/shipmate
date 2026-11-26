package main

// redact.go — notifier 告警与日志的统一脱敏入口。
//
// 凭据、Token、私钥、连接串、云 AK/SK、ANSI 转义与控制字符统一经
// internal/redact 处理；本文件保留 notifier 告警兼容规则与 UTF-8 安全截断。
//
// 保留的 notifier 侧差异（收敛 follow-up F-2，foundation 归口，需全仓向量会审后再抹平）：
//   • 占位符风格：PEM 输出 [REDACTED-PRIVATE-KEY]（internal 为 [REDACTED:pem_private_key]）；
//   • 宽度差：legacy 层额外遮 16–35 位 ghp_/gho_/… 与 20–21 位 github_pat_，
//     以及不带前缀的 “bearer|basic|token <凭据>” 短形态（internal 最窄仅覆盖部分）；
//   • 以上差异的零残留基线由 redact_test.go 与 mirror_consistency_test.go 双向固化。

import (
	"regexp"
	"strings"
	"unicode/utf8"

	sharedredact "github.com/Dailiduzhou/shipmate/internal/redact"
)

var (
	legacyGitHubTokenRe = regexp.MustCompile(`(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{16,}|github_pat_[A-Za-z0-9_]{20,}`)
	legacyAuthRe        = regexp.MustCompile(`(?i)\b(bearer|basic|token)\s+[A-Za-z0-9\-._~+/]+=*`)
)

// StripControlChars 剥离 ANSI 转义序列及除 \n、\t 外的控制字符。
func StripControlChars(s string) string {
	return string(sharedredact.StripControl([]byte(s)))
}

// RedactText 在文本离开 notifier 前执行公共脱敏规则，并保留 notifier
// 既有告警占位符及旧式 GitHub/Auth Token 形态的零残留语义。
func RedactText(s string) string {
	s = sharedredact.RedactString(s)
	s = strings.ReplaceAll(s, sharedredact.Placeholder(sharedredact.KindPEMPrivateKey), "[REDACTED-PRIVATE-KEY]")
	s = legacyGitHubTokenRe.ReplaceAllString(s, "[REDACTED-TOKEN]")
	s = legacyAuthRe.ReplaceAllString(s, "$1 [REDACTED-AUTH]")
	return s
}

// RedactSummary 面向告警正文脱敏并按字节截断（上限默认 2000）。
// 截断落在多字节序列中间时回退到完整 rune 边界，不产出非法字节序列。
func RedactSummary(s string, maxBytes int) string {
	if maxBytes <= 0 {
		maxBytes = 2000
	}
	s = RedactText(s)
	if len(s) <= maxBytes {
		return s
	}
	cut := s[:maxBytes]
	if lastStart := len(cut) - 1; lastStart >= 0 {
		for lastStart > 0 && !utf8.RuneStart(cut[lastStart]) {
			lastStart--
		}
		if r, size := utf8.DecodeRuneInString(cut[lastStart:]); r == utf8.RuneError || lastStart+size > len(cut) {
			cut = cut[:lastStart]
		}
	}
	return cut + "…[truncated]"
}
