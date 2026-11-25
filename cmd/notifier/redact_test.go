package main

// redact_test.go — 脱敏打码零残留向量（internal/redact 契约镜像）：
// GitHub Token、Bearer/Basic、PEM 私钥、DSN 密码段、键值对秘密、云 AK/SK、控制字符与 ANSI。

import (
	"strings"
	"testing"
)

func TestRedactGitHubTokens(t *testing.T) {
	in := "leaked ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ12 and classic gho_000000000000000000AAA and fine github_pat_11ABC_moresuffix012345"
	out := RedactText(in)
	for _, leak := range []string{"ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ12", "gho_000000000000000000AAA", "github_pat_11ABC_moresuffix012345"} {
		if strings.Contains(out, leak) {
			t.Fatalf("leaked %q: %s", leak, out)
		}
	}
}

func TestRedactBearerAndBasicHeaders(t *testing.T) {
	out := RedactText("Authorization: Bearer eyJhbGciOiJIUzI1NiJ9.payload.sig and Basic dXNlcjpwYXNz")
	if strings.Contains(out, "eyJhbGciOiJIUzI1NiJ9.payload.sig") || strings.Contains(out, "dXNlcjpwYXNz") {
		t.Fatalf("auth material leaked: %s", out)
	}
	if !strings.Contains(out, "Bearer") {
		t.Fatalf("scheme word should be retained: %s", out)
	}
}

func TestRedactPEMPrivateKey(t *testing.T) {
	pem := `-----BEGIN RSA PRIVATE KEY-----
MIIEpAIBAAKCAQEA0123456789abcdefghijklmnopqrstuvwxyzABCD
-----END RSA PRIVATE KEY-----`
	out := RedactText("config: " + pem + " done")
	if strings.Contains(out, "MIIEpAIBAAKCAQEA") {
		t.Fatalf("PEM body leaked: %s", out)
	}
	if !strings.Contains(out, "[REDACTED-PRIVATE-KEY]") {
		t.Fatalf("PEM not masked: %s", out)
	}
}

func TestRedactDatabaseDSN(t *testing.T) {
	for _, dsn := range []string{
		"postgres://svc_app:S3cr3tPW@db.internal:5432/appdb",
		"postgresql://svc:pw%40odd@10.0.0.8:5432/prod",
		"mysql://root:toor@127.0.0.1/db",
	} {
		out := RedactText("connect " + dsn)
		if strings.Contains(out, "S3cr3tPW") || strings.Contains(out, "pw%40odd") || strings.Contains(out, "toor") {
			t.Fatalf("DSN password leaked: %s", out)
		}
		if !strings.Contains(out, "db.internal:5432") && strings.Contains(dsn, "db.internal") {
			t.Fatalf("host should be retained for diagnosis: %s", out)
		}
	}
}

func TestRedactKeyValueSecrets(t *testing.T) {
	out := RedactText(`failed with password=C0mpl3x-Pw! and "api_key": "sk_live_9f2e111" token=hunter2 exit_code=1`)
	for _, leak := range []string{"C0mpl3x-Pw!", "sk_live_9f2e111", "hunter2"} {
		if strings.Contains(out, leak) {
			t.Fatalf("leaked %q: %s", leak, out)
		}
	}
	if !strings.Contains(out, "exit_code=1") {
		t.Fatalf("non-secret kv must be retained: %s", out)
	}
}

func TestRedactCloudAKSK(t *testing.T) {
	out := RedactText("aws AKIAIOSFODNN7EXAMPLE and aliyun LTAI5tFakeFakeFakeFake01 and qcloud AKIDmLxl0hISDegreesExample00")
	for _, leak := range []string{"AKIAIOSFODNN7EXAMPLE", "LTAI5tFakeFakeFakeFake01", "AKIDmLxl0hISDegreesExample00"} {
		if strings.Contains(out, leak) {
			t.Fatalf("leaked %q: %s", leak, out)
		}
	}
}

func TestStripControlCharsAndANSI(t *testing.T) {
	in := "line\x1b[31mRED\x1b[0m\x1b]0;title\x07bell\bnull\x00 keep\ttab\nnewline"
	out := StripControlChars(in)
	if strings.ContainsAny(out, "\x1b\x07\x00\x08") {
		t.Fatalf("control char survived: %q", out)
	}
	if !strings.Contains(out, "keep\ttab") || !strings.Contains(out, "newline") {
		t.Fatalf("\\n/\\t must be retained: %q", out)
	}
	if strings.Contains(out, "RED") == false {
		t.Fatalf("body text lost: %q", out)
	}
}

func TestRedactSummaryTruncation(t *testing.T) {
	long := strings.Repeat("同舟告警", 2000)
	out := RedactSummary(long, 2000)
	if len(out) < 2000 || len(out) > 2100 {
		t.Fatalf("truncation length = %d", len(out))
	}
	if !strings.HasSuffix(out, "…[truncated]") {
		t.Fatalf("suffix missing: %q", tail(out, 20))
	}
	// UTF-8 边界：不得切出半个字符。
	for _, r := range out[:len(out)-len("…[truncated]")] {
		if r == 0xFFFD {
			t.Fatal("rune corruption at truncation boundary")
		}
	}
}

func TestRedactSummaryKeepsShortText(t *testing.T) {
	if got := RedactSummary("short", 2000); got != "short" {
		t.Fatalf("got %q", got)
	}
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}
