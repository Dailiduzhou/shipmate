package redact

import (
	"strings"
	"testing"
)

const pemFixture = `-----BEGIN RSA PRIVATE KEY-----
MIIEpAIBAAKCAQEA7Fl3sM2a9cyj0kQOaY6bMeS5k8xzL4n9T+qg/2NfT2B7xvQzGnXb3pJgOeK5
G5nvlmBkH3B2hscd8u8Z1C7dZxIlE5WY6OyeF2Amvvj4g5F0W/KPndXr5W7+qPjbAoGAMYIBfgGx
-----END RSA PRIVATE KEY-----`

func TestRedactsGitHubTokens(t *testing.T) {
	inputs := map[string]Kind{
		"token ghp_16C7e42F292c6912E7710c838347Ae178B4a":     KindGitHubToken,
		"ghs_16C7e42F292c6912E7710c838347Ae178B4a by app":    KindGitHubToken,
		"github_pat_11AAAAAAA0aaaaaaaBBBBBBB8ccCCCC1dddDDDD": KindGitHubToken,
	}
	for in, kind := range inputs {
		got := RedactString(in)
		if got == in || strings.Contains(got, "ghp_") || strings.Contains(got, "ghs_") || strings.Contains(got, "github_pat_") {
			t.Fatalf("github token leaked: %q", got)
		}
		if !strings.Contains(got, Placeholder(kind)) {
			t.Fatalf("missing placeholder %s in %q", kind, got)
		}
	}
}

func TestRedactsAuthorizationHeaders(t *testing.T) {
	in := `Authorization: Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.payload.sig`
	got := RedactString(in)
	if strings.Contains(got, "eyJhbGciOiJIUzI1NiIs") {
		t.Fatalf("bearer payload leaked: %q", got)
	}
	if !strings.Contains(got, "Authorization: Bearer "+Placeholder(KindAuthHeader)) {
		t.Fatalf("redaction lost context: %q", got)
	}
	in2 := `token: abcdefghijklmn0123456789`
	got2 := RedactString(in2)
	if !strings.Contains(got2, "[REDACTED:") || strings.Contains(got2, "abcdefgh") {
		t.Fatalf("token assignment redaction failed: %q", got2)
	}
}

func TestRedactsConnectionStringsAndSecretAssignments(t *testing.T) {
	cases := []struct{ in, mustNot string }{
		{`postgres://shipmate:hunter2@10.0.0.1:5432/app`, "hunter2"},
		{`postgresql://u:p%40ss@db.internal/app?sslmode=disable`, "p%40ss"},
		{`mysql://root:toor@localhost/db`, "toor"},
		{`redis://default:redispw@127.0.0.1:6379/0`, "redispw"},
		{`DB_PASSWORD=Sup3rS3cret`, "Sup3rS3cret"},
		{`"password": "hunter2"`, "hunter2"},
		{`user_password: opensesame99`, "opensesame99"},
		{`GITHUB_TOKEN=ghs_16C7e42F292c6912E7710c838347Ae178B4a`, "ghs_16C7"},
		{`aws_secret_access_key=wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY`, "wJalrXUtnFEMI"},
		{`api_key="0123456789abcdef"`, "0123456789abcdef"},
		{tokenizedAssignment(), "deadbeef1234"},
	}
	for _, tc := range cases {
		got := RedactString(tc.in)
		if strings.Contains(got, tc.mustNot) {
			t.Fatalf("secret %q leaked from %q → %q", tc.mustNot, tc.in, got)
		}
		if strings.Contains(got, "[REDACTED:") == false && tc.in != got {
			t.Fatalf("expected placeholder in %q", got)
		}
	}
	// 打码后键名与结构保持可读。
	got := RedactString(`"password": "hunter2"`)
	if !strings.HasPrefix(strings.TrimSpace(got), `"password"`) {
		t.Fatalf("key context lost: %q", got)
	}
}

func tokenizedAssignment() string {
	return `db_password: "deadbeef1234"`
}

func TestRedactsCloudAccessKeys(t *testing.T) {
	cases := []struct {
		in     string
		mustGo string
	}{
		{"aws key AKIAIOSFODNN7EXAMPLE ready", "AKIAIOSFODNN7EXAMPLE"},
		{"aliyun LTAI5tFakeY3sGxttttt", "LTAI5tFake"},
		{"tencent AKIDdeadbeefcafe1234", "AKIDdeadbeef"},
	}
	for _, tc := range cases {
		got := RedactString(tc.in)
		if strings.Contains(got, tc.mustGo) {
			t.Fatalf("cloud key leaked: %q", got)
		}
		if !strings.Contains(got, Placeholder(KindCloudAK)) && !strings.Contains(got, Placeholder(KindSecretAssign)) {
			t.Fatalf("missing cloud ak placeholder: %q", got)
		}
	}
}

// SEC05/SEC08：注册 Canary 样本后打码零残留，且与多行 PEM 私钥叠加覆盖。
func TestCanaryAndPEMZeroResidual(t *testing.T) {
	r := New()
	canaryLine := "CANARY-8f2a7c1d-secret-line"
	canaryMulti := "-----BEGIN OPENSSH PRIVATE KEY-----\nb3BlbnNzaC1rZXktdjEAAAAA\nCANARY-nested-payload\n-----END OPENSSH PRIVATE KEY-----"
	r.RegisterCanary(canaryLine, canaryMulti, "")

	log := "step=checkout auth=(" + canaryLine + ") key_file=" + canaryMulti + " tail=" + pemFixture
	got := r.RedactString(log)

	for _, leak := range []string{"CANARY", "MIIEpAIBAAKCAQEA7Fl3sM2a", "b3BlbnNzaC1rZXktdjEAAAAA", "-----BEGIN", "PRIVATE KEY"} {
		if strings.Contains(got, leak) {
			t.Fatalf("residual %q leaked:\n%s", leak, got)
		}
	}
	occurrences := strings.Count(got, Placeholder(KindCanary))
	if occurrences != 2 {
		t.Fatalf("expected 2 canary placeholders, got %d in: %s", occurrences, got)
	}
	if !strings.Contains(got, Placeholder(KindPEMPrivateKey)) {
		t.Fatalf("PEM fixture must be replaced by pem placeholder: %s", got)
	}
	// 包级默认实例 API 委托验证。
	RegisterCanary("PACKAGE-CANARY-zzz-99")
	if out := RedactString("x PACKAGE-CANARY-zzz-99 y"); strings.Contains(out, "PACKAGE-CANARY-zzz-99") {
		t.Fatalf("package-level canary failed: %q", out)
	}
}

func TestRedactIsIdempotent(t *testing.T) {
	in := `Authorization: Bearer abcdefghijklmnop123 db_password=hunter2 ` + pemFixture
	once := RedactString(in)
	twice := RedactString(once)
	if once != twice {
		t.Fatalf("redaction not idempotent:\n%s\n%s", once, twice)
	}
	if !strings.HasPrefix(once, "Authorization: Bearer "+Placeholder(KindAuthHeader)) {
		t.Fatalf("context broken: %s", once)
	}
}

func TestStripControl(t *testing.T) {
	in := "line1\r\nline2\x1b[31mRED\x1b[0m\tcol\x1b]0;title\x07end\x00\x7fdel"
	got := StripControl([]byte(in))
	s := string(got)
	for _, leak := range []string{"\x00", "\x1b", "\x7f", "\r", "[31m", "]0;title"} {
		if strings.Contains(s, leak) {
			t.Fatalf("control residue %q in %q", leak, s)
		}
	}
	for _, keep := range []string{"line1\nline2", "RED", "\tcol", "end", "del"} {
		if !strings.Contains(s, keep) {
			t.Fatalf("stripped too much: %q missing %q", s, keep)
		}
	}
	if !IsPrintable(s) {
		t.Fatalf("stripped output still not printable: %q", s)
	}
	if IsPrintable("bad\x1b[2J") {
		t.Fatalf("IsPrintable must detect raw control chars")
	}
}

func TestEnvKeyNamesOnly(t *testing.T) {
	keys := EnvKeyNames()
	if len(keys) == 0 {
		t.Fatalf("process env must expose at least one key")
	}
	for _, k := range keys {
		if !envKeyRe.MatchString(k) || strings.Contains(k, "=") {
			t.Fatalf("invalid env key %q", k)
		}
	}
	// 键名提取确定性：两次调用结果一致，且不包含任何 '=' 字节。
	again := EnvKeyNames()
	if strings.Join(keys, ",") != strings.Join(again, ",") {
		t.Fatalf("env key extraction nondeterministic")
	}
	seen := map[string]bool{}
	for _, k := range keys {
		if seen[k] {
			t.Fatalf("duplicate env key %q", k)
		}
		seen[k] = true
	}
}

func TestParseEnvKeysNeverReturnsValues(t *testing.T) {
	content := `# 注释行
export DB_PASSWORD_FILE=/run/secrets/db_app_password
API_KEY=topsecretvalue123
valid_key=with spaces value
bad key name=dropped

APP_CONFIG_FILE=/run/config/app.yaml
dup_key=1
dup_key=2
`
	keys := ParseEnvKeys([]byte(content))
	want := []string{"API_KEY", "APP_CONFIG_FILE", "DB_PASSWORD_FILE", "dup_key", "valid_key"}
	if len(keys) != len(want) {
		t.Fatalf("keys = %v, want %v", keys, want)
	}
	for i := range keys {
		if keys[i] != want[i] {
			t.Fatalf("sorted keys mismatch: %v", keys)
		}
	}
	joined := strings.Join(keys, " ")
	for _, leak := range []string{"topsecretvalue123", "/run/secrets/db_app_password", "with spaces value", "/run/config/app.yaml"} {
		if strings.Contains(joined, leak) {
			t.Fatalf("env value leaked: %s", joined)
		}
	}
}

func TestCanaryLongestFirst(t *testing.T) {
	r := New()
	r.RegisterCanary("short-canary-token")
	r.RegisterCanary("short-canary-token-with-longer-suffix")
	out := r.RedactString("cred=short-canary-token-with-longer-suffix holds short-canary-token")
	if strings.Contains(out, "short-canary-token") {
		t.Fatalf("longer canary not replaced first: %s", out)
	}
	if strings.Count(out, Placeholder(KindCanary)) != 2 {
		t.Fatalf("both canaries must be replaced: %s", out)
	}
}
