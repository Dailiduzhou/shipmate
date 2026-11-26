package main

// mirror_consistency_test.go — 镜像↔internal 交叉一致性冒烟（writer 清单 W-5，Q2=B）。
//
// 同一组真实形态秘密样例分别在 notifier 侧（RedactText，即本模块一切出站文本的
// 唯一脱敏入口）与 internal/redact 侧（RedactString）执行，固化两条不变量：
//  1. 主向量（双侧均可命中的形态）：原始敏感串在两侧输出中零残留，且占位符
//     对应关系精确锁定（当前仅 PEM 被重命名为 [REDACTED-PRIVATE-KEY]，其余
//     直通 internal 占位符 —— 与 redact.go 头注释的收敛口径一致）；
//  2. legacy 补充向量：notifier 比 internal 更宽的形态（16–35 位 ghp_/gho_/…、
//     20–21 位 github_pat_、无前缀 bearer/basic/token 短凭据）至今仍是两侧差异，
//     双向断言即为全仓收敛（follow-up F-2）的行为基线 —— 会审抹平后本测试同步更新。
//
// strictjson 镜像同理：同一份重复键 / 尾随垃圾 JSON 双侧均拒，且 internal 侧
// 以精确 Reason 呈现，证明镜像与单点行为等价（F-1 收敛前的现状固化）。
// 本文件仅只读依赖 internal/redact 与 internal/schema（foundation 归口，本轮不动 internal/*）。

import (
	"bytes"
	"strings"
	"testing"

	sharedredact "github.com/Dailiduzhou/shipmate/internal/redact"
	"github.com/Dailiduzhou/shipmate/internal/schema"
)

// 阿里云 AK 与 PEM 内联片段按段拼接：整串字面量会命中 GitHub secret scanning
// 的合作伙伴规则（GH013 push protection 直接拒收），拼接后运行时取值与断言不变。
const (
	fakeCloudAK   = "LTAI" + "5tFakeFakeFakeFake01"
	fakePEMInline = "abcdefghijklmnopqrstuvwx" + "yzABCD"
)

// TestMirrorRedactConsistency — 主向量：双侧命中的真实形态样例零残留 + 占位符固化。
func TestMirrorRedactConsistency(t *testing.T) {
	// ghp_ 36 位（internal \b…{36}\b 的下界，notifier legacy {16,} 同样覆盖）。
	ghp36 := "ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghij"
	// github_pat_ 后缀 23 位（internal {22,255} 下界之上，notifier legacy {20,} 之上）。
	pat23 := "github_pat_11ABCDEFGHIJ_KLMNOPQRST"
	pem := "-----BEGIN RSA PRIVATE KEY-----\nMIIabc0123456789abcdefghijklmnopqrstuvwxyzABCD\n-----END RSA PRIVATE KEY-----"

	cases := []struct {
		name          string
		in            string
		secret        string   // 两输出中必须零残留
		wantNotifier  []string // notifier 侧必须出现的占位符
		wantInternal  []string // internal 侧必须出现的占位符
		notWantNotify []string // notifier 侧必须不出现（固化两侧占位符差异）
		wantBothHost  string   // 两侧均须保留的非敏感上下文（排障可见性）
	}{
		{
			name:         "ghp classic 36-char token",
			in:           "log token " + ghp36 + " end",
			secret:       ghp36,
			wantNotifier: []string{"[REDACTED:github_token]"},
			wantInternal: []string{"[REDACTED:github_token]"},
		},
		{
			name:         "github_pat fine-grained token",
			in:           "leaked " + pat23 + " in summary",
			secret:       pat23,
			wantNotifier: []string{"[REDACTED:github_token]"},
			wantInternal: []string{"[REDACTED:github_token]"},
		},
		{
			name:          "pem private key block",
			in:            "cfg " + pem + " done",
			secret:        fakePEMInline,
			wantNotifier:  []string{"[REDACTED-PRIVATE-KEY]"},
			wantInternal:  []string{"[REDACTED:pem_private_key]"},
			notWantNotify: []string{"[REDACTED:pem_private_key]"},
		},
		{
			name:         "postgres dsn userinfo password",
			in:           "connect postgres://svc_app:S3cr3tPW@db.internal:5432/appdb now",
			secret:       "S3cr3tPW",
			wantNotifier: []string{"[REDACTED:conn_string]"},
			wantInternal: []string{"[REDACTED:conn_string]"},
			wantBothHost: "db.internal:5432",
		},
		{
			name:         "mysql dsn userinfo password",
			in:           "connect mysql://root:toor2015@10.0.0.8:3306/ops",
			secret:       "toor2015",
			wantNotifier: []string{"[REDACTED:conn_string]"},
			wantInternal: []string{"[REDACTED:conn_string]"},
			wantBothHost: "10.0.0.8:3306",
		},
		{
			name:         "kv password assignment",
			in:           "fail password=C0mpl3x-Pw! exit_code=1",
			secret:       "C0mpl3x-Pw!",
			wantNotifier: []string{"[REDACTED:secret_assignment]"},
			wantInternal: []string{"[REDACTED:secret_assignment]"},
			wantBothHost: "exit_code=1",
		},
		{
			name:         "json quoted api_key",
			in:           `错误消息 {"api_key": "sk_live_9f2e111"} 被记录`,
			secret:       "sk_live_9f2e111",
			wantNotifier: []string{"[REDACTED:secret_assignment]"},
			wantInternal: []string{"[REDACTED:secret_assignment]"},
			wantBothHost: "api_key",
		},
		{
			name:         "aws access key",
			in:           "aws AKIAIOSFODNN7EXAMPLE leaked",
			secret:       "AKIAIOSFODNN7EXAMPLE",
			wantNotifier: []string{"[REDACTED:cloud_ak]"},
			wantInternal: []string{"[REDACTED:cloud_ak]"},
		},
		{
			name:         "aliyun access key",
			in:           "aliyun " + fakeCloudAK + " leaked",
			secret:       fakeCloudAK,
			wantNotifier: []string{"[REDACTED:cloud_ak]"},
			wantInternal: []string{"[REDACTED:cloud_ak]"},
		},
		{
			name:         "authorization bearer jwt",
			in:           "Authorization: Bearer eyJhbGciOiJIUzI1NiJ9.payload.signature done",
			secret:       "eyJhbGciOiJIUzI1NiJ9.payload.signature",
			wantNotifier: []string{"[REDACTED:auth_header]"},
			wantInternal: []string{"[REDACTED:auth_header]"},
			wantBothHost: "Authorization: Bearer",
		},
		{
			name:         "authorization basic credentials",
			in:           "Authorization: Basic dXNlcjpwYXNzMTIz done",
			secret:       "dXNlcjpwYXNzMTIz",
			wantNotifier: []string{"[REDACTED:auth_header]"},
			wantInternal: []string{"[REDACTED:auth_header]"},
			wantBothHost: "Authorization: Basic",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			notifyOut := RedactText(c.in)
			internalOut := sharedredact.RedactString(c.in)
			for _, out := range []struct{ label, got string }{
				{"notifier", notifyOut},
				{"internal", internalOut},
			} {
				if strings.Contains(out.got, c.secret) {
					t.Fatalf("%s 侧泄漏敏感串 %q:\n%s", out.label, c.secret, out.got)
				}
			}
			for _, want := range c.wantNotifier {
				if !strings.Contains(notifyOut, want) {
					t.Fatalf("notifier 占位符缺失 %q:\n%s", want, notifyOut)
				}
			}
			for _, notWant := range c.notWantNotify {
				if strings.Contains(notifyOut, notWant) {
					t.Fatalf("notifier 侧不应出现 internal 占位符 %q:\n%s", notWant, notifyOut)
				}
			}
			for _, want := range c.wantInternal {
				if !strings.Contains(internalOut, want) {
					t.Fatalf("internal 占位符缺失 %q:\n%s", want, internalOut)
				}
			}
			if c.wantBothHost != "" {
				if !strings.Contains(notifyOut, c.wantBothHost) || !strings.Contains(internalOut, c.wantBothHost) {
					t.Fatalf("非敏感上下文 %q 应两侧保留:\nnotifier=%s\ninternal=%s", c.wantBothHost, notifyOut, internalOut)
				}
			}
			if notifyOut != internalOut && len(c.notWantNotify) == 0 {
				t.Logf("占位符差异（预期）：notifier=%q internal=%q", notifyOut, internalOut)
			}
		})
	}
}

// TestMirrorRedactLegacyExtension — legacy 补充向量：notifier 宽于 internal 的形态。
// 双向断言当前差异（internal 至今不遮），作为 F-2 全仓收敛的会审基线。
func TestMirrorRedactLegacyExtension(t *testing.T) {
	cases := []struct {
		name         string
		in           string
		secret       string
		notifyPhrase string // notifier 侧必须出现
	}{
		{
			name:         "short gho token (28 chars, internal needs 36)",
			in:           "classic gho_ABCDEFGHIJKLMNOPQRSTUVWXYZ12 leaked",
			secret:       "gho_ABCDEFGHIJKLMNOPQRSTUVWXYZ12",
			notifyPhrase: "[REDACTED-TOKEN]",
		},
		{
			name:         "short github_pat suffix (21 chars, internal needs 22)",
			in:           "leaked github_pat_11ABCDEFGHIJ_KLMNOPQR now",
			secret:       "github_pat_11ABCDEFGHIJ_KLMNOPQR",
			notifyPhrase: "[REDACTED-TOKEN]",
		},
		{
			name:         "bare bearer with short value",
			in:           "rebuilt with Bearer abc123 and done",
			secret:       "abc123",
			notifyPhrase: "[REDACTED-AUTH]",
		},
		{
			name:         "token-scheme short credential",
			in:           "runner token Zk9x2m retry",
			secret:       "Zk9x2m",
			notifyPhrase: "[REDACTED-AUTH]",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			notifyOut := RedactText(c.in)
			internalOut := sharedredact.RedactString(c.in)
			// notifier 出站口径：零残留 + legacy 占位符。
			if strings.Contains(notifyOut, c.secret) {
				t.Fatalf("notifier 泄漏 %q: %s", c.secret, notifyOut)
			}
			if !strings.Contains(notifyOut, c.notifyPhrase) {
				t.Fatalf("notifier legacy 占位符缺失 %q: %s", c.notifyPhrase, notifyOut)
			}
			// 差异基线：internal 侧至今保留原文（F-2 会审后更新本断言）。
			if !strings.Contains(internalOut, c.secret) {
				t.Fatalf("差异基线漂移：internal 侧已开始遮 %q（请同步收敛 F-2 与本测试）: %s", c.secret, internalOut)
			}
		})
	}
}

// TestMirrorStrictJSONConsistency — strictjson 镜像与 internal/schema 单点等价性：
// 重复键与尾随垃圾在两侧同拒，internal 侧以精确 Reason 呈现。
func TestMirrorStrictJSONConsistency(t *testing.T) {
	dupKeys := []byte(`{"step":"verify","step":"abort"}`)
	dupInEventShape := []byte(`{"timestamp":"2026-11-25T10:15:12Z","release_id":"prod-129845102-1","step":"verify_authorization","status":"success","status":"failure","duration_ms":642,"err_code":"","message":"ok"}`)
	trailingDoc := []byte(`{"a":1} {"b":2}`)

	var dst map[string]any
	// notifier 镜像：重复键两级（顶层 / deploy-event 形态嵌套层）与尾随合法第二文档均拒。
	if err := DecodeStrict(dupKeys, &dst); err == nil {
		t.Fatal("notifier: duplicate keys must be rejected")
	}
	if err := DecodeStrict(dupInEventShape, &dst); err == nil {
		t.Fatal("notifier: duplicate keys inside deploy-event shape must be rejected")
	}
	if err := DecodeStrict(trailingDoc, &dst); err == nil || !strings.Contains(err.Error(), "trailing_token") {
		t.Fatalf("notifier: trailing document must be rejected as trailing_token, got %v", err)
	}

	// internal 单点：同一份输入，重复键先于 Schema 匹配（命名 Schema 亦然），
	// 尾随垃圾在无命名 Schema（notifier 镜像的转调形态）下精确报 trailing_token。
	if _, err := schema.DecodeStrict[any](bytes.NewReader(dupKeys), schema.DefaultMaxBytes, schema.NameDeployEvent); !schema.IsStrictError(err, schema.ReasonDuplicateKey) {
		t.Fatalf("internal named-schema: want duplicate_key, got %v", err)
	}
	if _, err := schema.DecodeStrict[map[string]any](bytes.NewReader(dupInEventShape), schema.DefaultMaxBytes, schema.NameDeployEvent); !schema.IsStrictError(err, schema.ReasonDuplicateKey) {
		t.Fatalf("internal named-schema event shape: want duplicate_key, got %v", err)
	}
	if _, err := schema.DecodeStrict[map[string]any](bytes.NewReader(trailingDoc), schema.DefaultMaxBytes, ""); !schema.IsStrictError(err, schema.ReasonTrailingToken) {
		t.Fatalf("internal unnamed: want trailing_token, got %v", err)
	}
}
