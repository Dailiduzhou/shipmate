// Package redact 提供凭据/Token/私钥/连接串正则打码器、显式注册 Canary 样本
// 零残留替换、ANSI 终端转义与控制字符清洗，以及环境变量“仅提取键名”扫描器。
//
// 本包处理的所有文本（CI 日志切片、快照观测、告警正文）在跨出信任边界前必须
// 经过 Redact；环境变量采集仅输出键名数组，绝不读取、存储或输出真实值。
package redact

import (
	"bytes"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"unicode"
)

// 打码器替换标记类型。占位符格式固定为 [REDACTED:<kind>]，对已打码文本重复运行保持稳定。
type Kind string

const (
	KindGitHubToken   Kind = "github_token"
	KindAuthHeader    Kind = "auth_header"
	KindPEMPrivateKey Kind = "pem_private_key"
	KindConnString    Kind = "conn_string"
	KindCloudAK       Kind = "cloud_ak"
	KindSecretAssign  Kind = "secret_assignment"
	KindCanary        Kind = "canary"
)

// Placeholder 返回指定类别的打码占位符。
func Placeholder(k Kind) string { return "[REDACTED:" + string(k) + "]" }

// rule 是一条预编译打码规则；repl 引用 re 的捕获组保留上下文。
type rule struct {
	re   *regexp.Regexp
	repl string
}

// Redactor 维护 Canary 样本集与打码规则集，可并发使用；
// RedactString 在只读路径上取共享快照执行，RegisterCanary 走写锁。
type Redactor struct {
	mu       sync.RWMutex
	canaries []string
	rules    []rule
}

// New 返回携带默认规则集（GitHub Token、认证头、PEM 私钥、连接串、云 AK/SK、
// 敏感赋值）的 Redactor；Canary 样本需显式注册。
func New() *Redactor {
	r := &Redactor{}
	r.rules = defaultRules()
	return r
}

// defaultRedactor 是包级默认实例，Redact/RedactString/RegisterCanary 委托于此。
var defaultRedactor = New()

// RegisterCanary 显式注册 Canary 秘密样本（字面量匹配，多行样本按整段替换），
// 空样本被忽略。SEC05/SEC08 验收以 Canary 零残留为判据。
func RegisterCanary(samples ...string) { defaultRedactor.RegisterCanary(samples...) }

// Redact 按包级默认实例打码字节流。
func Redact(b []byte) []byte { return defaultRedactor.Redact(b) }

// RedactString 按包级默认实例打码字符串。
func RedactString(s string) string { return defaultRedactor.RedactString(s) }

// RegisterCanary 向实例注册 Canary 秘密样本（字面量整段替换）。
func (r *Redactor) RegisterCanary(samples ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, s := range samples {
		if s == "" {
			continue
		}
		r.canaries = append(r.canaries, s)
	}
	// 长样本优先替换，避免短样本截断覆盖长样本造成残留。
	sort.SliceStable(r.canaries, func(i, j int) bool {
		return len(r.canaries[i]) > len(r.canaries[j])
	})
}

// RedactString 打码字符串并去除 ANSI 终端转义与除 \n、\t 外的控制字符。
func (r *Redactor) RedactString(s string) string {
	return string(r.Redact([]byte(s)))
}

// Redact 依次执行：Canary 字面量替换 → 规则正则替换 → ANSI/控制字符清洗。
// 已打码占位符对后续规则保持稳定（幂等）。整个序列在单次 RLock 下完成，
// 保证 Canary 快照与规则集在执行期间不被并发的 RegisterCanary 修改。
func (r *Redactor) Redact(b []byte) []byte {
	if len(b) == 0 {
		return b
	}
	r.mu.RLock()
	defer r.mu.RUnlock()

	out := string(b)
	for _, c := range r.canaries {
		out = strings.ReplaceAll(out, c, Placeholder(KindCanary))
	}
	for _, ru := range r.rules {
		out = ru.re.ReplaceAllString(out, ru.repl)
	}
	// 控制字符清洗在打码之后执行：占位符不含控制字符，顺序不影响语义。
	return StripControl([]byte(out))
}

// defaultRules 定义默认打码规则（顺序敏感：块级结构先于行内 Token）。
func defaultRules() []rule {
	return []rule{
		// 1. 多行 PEM 私钥块（RSA/EC/DSA/OPENSSH/ENCRYPTED/PGP 整段零残留）。
		{
			re:   regexp.MustCompile(`(?s)-----BEGIN (?:[A-Z0-9]+ )*PRIVATE KEY(?: BLOCK)?-----.*?-----END (?:[A-Z0-9]+ )*PRIVATE KEY(?: BLOCK)?-----`),
			repl: Placeholder(KindPEMPrivateKey),
		},
		// 2. GitHub Token：经典 ghp_/gho_/ghu_/ghs_/ghr_ 36 位与细粒度 github_pat_。
		{
			re:   regexp.MustCompile(`\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{36}\b|\bgithub_pat_[A-Za-z0-9_]{22,255}\b`),
			repl: Placeholder(KindGitHubToken),
		},
		// 3. Authorization 头与裸 Bearer/Basic 凭据。
		{
			re:   regexp.MustCompile(`(?i)(authorization["']?\s*[:=]\s*(?:bearer|basic|token|apikey)\s+)[A-Za-z0-9._~+/=-]{8,}={0,2}`),
			repl: "$1" + Placeholder(KindAuthHeader),
		},
		{
			re:   regexp.MustCompile(`(?i)\b(bearer|basic)\s+([A-Za-z0-9._~+/=-]{16,})\b`),
			repl: "$1 " + Placeholder(KindAuthHeader),
		},
		// 4. URI userinfo 内嵌密码（postgres://、mysql://、redis://、amqp:// 等）。
		{
			re:   regexp.MustCompile(`(?i)(\b[a-z][a-z0-9+.-]*://[^:/@\s]+:)([^@\s/]{2,})(@)`),
			repl: "$1" + Placeholder(KindConnString) + "$3",
		},
		// 5. 云厂商 AK/SK 形态（AWS AKIA/ASIA/ABIA/ACCA、阿里 LTAI、腾讯 AKID）。
		{
			re:   regexp.MustCompile(`\b(?:AKIA|ASIA|ABIA|ACCA)[A-Z0-9]{16}\b|\bLTAI[A-Za-z0-9]{12,20}\b|\bAKID[A-Za-z0-9]{13,40}\b`),
			repl: Placeholder(KindCloudAK),
		},
		// 6. 敏感键名赋值（password=、token:、"secret_key": 等形态，含引号值）。
		{
			re:   regexp.MustCompile(`(?i)(\b[a-z0-9_]*(?:password|passwd|pwd|secret|token|credential|api[_-]?key|apikey|access[_-]?key|private[_-]?key)[a-z0-9_]*["']?\s*[:=]\s*["']?)([^\s"']{4,256})`),
			repl: "$1" + Placeholder(KindSecretAssign),
		},
	}
}

// ---------------------------------------------------------------------------
// ANSI 终端转义序列与控制字符清洗
// ---------------------------------------------------------------------------

var (
	csiRe = regexp.MustCompile(`\x1b\[[0-9:;<=>?!"' */-]*[@-~]`)
	oscRe = regexp.MustCompile(`\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)
	escRe = regexp.MustCompile(`\x1b[@-_]`)
)

// StripControl 剥离 ANSI 终端转义序列（CSI/OSC/单字节 ESC）与除 \n、\t 外的全部
// ASCII 控制字符（含 \r 与 DEL），防止日志终端逃逸或提示词注入控制符。
func StripControl(b []byte) []byte {
	if bytes.IndexByte(b, 0x1b) >= 0 {
		b = oscRe.ReplaceAll(b, nil)
		b = csiRe.ReplaceAll(b, nil)
		b = escRe.ReplaceAll(b, nil)
	}
	out := make([]byte, 0, len(b))
	for _, c := range b {
		switch {
		case c == '\n' || c == '\t':
			out = append(out, c)
		case c < 0x20 || c == 0x7f:
			// 其余 C0 控制字符与 DEL 一律剥离；高位 UTF-8 字节原样保留。
		default:
			out = append(out, c)
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// 环境变量“仅提取键名”扫描器
// ---------------------------------------------------------------------------

var envKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// EnvKeyNames 返回当前进程全部环境变量的键名（去重排序）；
// 函数实现保证值字节从不进入任何返回值或内部状态（仅切片键名）。
func EnvKeyNames() []string {
	seen := map[string]struct{}{}
	keys := make([]string, 0, 16)
	for _, kv := range os.Environ() {
		key := envKeyOf(kv)
		if key == "" {
			continue
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// ParseEnvKeys 解析 .env 形态内容（支持 export 前缀与 # 注释行），仅返回合法键名
// 数组（去重排序）。键名后的 '=' 与全部值字节在读入后即刻丢弃，绝不返回、
// 绝不记录 —— 供静态分析器 required_env_keys 只读采集使用。
func ParseEnvKeys(content []byte) []string {
	seen := map[string]struct{}{}
	keys := make([]string, 0, 8)
	for _, line := range strings.Split(string(content), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		key := envKeyOf(line)
		if key == "" {
			continue
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// envKeyOf 提取 KEY=VALUE 行的键名部分；不合法键名返回空串。值绝不返回。
func envKeyOf(kv string) string {
	eq := strings.IndexByte(kv, '=')
	if eq <= 0 {
		return ""
	}
	key := strings.TrimSpace(kv[:eq])
	if key == "" || strings.ContainsAny(key, "\t") || !envKeyRe.MatchString(key) {
		return ""
	}
	return key
}

// IsPrintable 报告文本是否不含未清洗的控制字符（供日志门禁自检）。
func IsPrintable(s string) bool {
	for _, r := range s {
		if r == '\n' || r == '\t' {
			continue
		}
		if r < 0x20 || r == 0x7f {
			return false
		}
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}
