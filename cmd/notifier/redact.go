package main

// redact.go — 敏感信息打码与控制字符清洗。
//
// 本文件是 internal/redact 契约的进程内镜像（internal/AGENTS.md §二.3）：GitHub Token、Bearer/Basic
// 头、PEM 私钥块、数据库 DSN 密码段、云厂商 AK/SK 形态、键值对秘密与终端转义序列。
// internal/redact 由 foundation 任务归口交付；合并后本文件收敛为对 internal/redact 的单点转调，
// 行为向量（打码零残留）由 redact_test.go 固化，两侧实现共用同一组夹具断言。

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

// 先剥离 ANSI 转义序列（ESC ( [ 参数 N; 参数 字母 及 ESC 其他单字符形态），再剔除其余控制字符。
var (
	ansiEscapeRe = regexp.MustCompile(`\x1b(?:\[[0-9;?]*[ -/]*[@-~]|[0-9A-Za-z=><\\]|\(\S)`)

	pemPrivKeyRe = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)

	githubTokenRe = regexp.MustCompile(`(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{16,}|github_pat_[A-Za-z0-9_]{20,}`)

	bearerBasicRe = regexp.MustCompile(`(?i)\b(bearer|basic|token)\s+[A-Za-z0-9\-._~+/]+=*`)

	// 通用 URL userinfo 凭据段：scheme://user:password@host
	urlUserinfoRe = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.\-]*://[^/\s:@]+:[^/\s@]+@`)

	// 键值对形态：password/secret/token/api_key 等右侧值整体打码。
	kvSecretsRe = regexp.MustCompile(`(?i)\b(password|passwd|pwd|pass|secret|token|api[_\-]?key|access[_\-]?key(?:[_\-]?id)?|client[_\-]?secret|webhook[_\-]?secret|session[_\-]?token|db[_\-]?password)\b(["']?\s*[:=]\s*["']?)([^\s"',;&}]{1,512})`)

	cloudAKSKRe = regexp.MustCompile(`\b(?:AKIA[0-9A-Z]{16}|ASIA[0-9A-Z]{16}|LTAI[A-Za-z0-9]{12,}|AKID[A-Za-z0-9]{10,}|sk-[A-Za-z0-9]{16,})\b`)
)

// StripControlChars 剥离除 \n、\t 外的 ASCII 控制字符与 DEL，先处理转义序列防终端逃逸。
func StripControlChars(s string) string {
	s = ansiEscapeRe.ReplaceAllString(s, "")
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\n' || c == '\t' || c >= 0x20 && c != 0x7f {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// RedactText 对文本脱敏：清洗控制字符后依次打码 PEM 私钥、GitHub Token、Bearer/Basic 凭据、
// URL userinfo、键值对秘密与云厂商 AK/SK。
func RedactText(s string) string {
	s = StripControlChars(s)
	s = pemPrivKeyRe.ReplaceAllString(s, "[REDACTED-PRIVATE-KEY]")
	s = githubTokenRe.ReplaceAllString(s, "[REDACTED-TOKEN]")
	s = bearerBasicRe.ReplaceAllString(s, "$1 [REDACTED-AUTH]")
	s = urlUserinfoRe.ReplaceAllString(s, "[REDACTED-URL-CREDS]@")
	s = kvSecretsRe.ReplaceAllString(s, "$1$2[REDACTED] ")
	s = cloudAKSKRe.ReplaceAllString(s, "[REDACTED-KEY]")
	return s
}

// RedactSummary 面向告警正文的专用通道：脱敏后按字节截断（上限默认 2000）。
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
