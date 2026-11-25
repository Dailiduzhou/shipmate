package sandbox

import (
	"fmt"
	"sort"
	"strings"
)

// 环境构建策略（envpolicy）：
// 沙箱环境变量 = 固定基线 + SandboxSpec 中经策略校验的白名单附加项，与宿主环境零继承。
// 任何携带“注入宿主信息 / 影响动态链接器与解释器加载路径 / 携带代理与凭据语义”的
// 请求键一律拒绝（deny 优先于 allow）。

// baselineEnv 是注入隔离区的固定环境（路径必须全部位于隔离区内或只读系统挂载内）。
func baselineEnv(homeDir string) []string {
	return []string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"HOME=" + homeDir,
		"TMPDIR=/tmp",
		"LANG=C.UTF-8",
		"LC_ALL=C.UTF-8",
		"TERM=dumb",
		"TZ=UTC",
	}
}

// denyEnvPrefixes 禁用键前缀：动态链接器 / 解释器 / shell 注入 / 凭据与代理类载体。
var denyEnvPrefixes = []string{
	"LD_",   // LD_PRELOAD / LD_LIBRARY_PATH / LD_AUDIT ...
	"DYLD_", // macOS 动态链接器
	"__",    // libc / glibc 内部注入变量
	"GCONV_", "MALLOC_",
	"BASH_", "ENV", "SHELLOPTS", "BASHOPTS", "PS4",
	"PROMPT_COMMAND", "ZDOTDIR", "PERL", "RUBY", "PYTHONSTARTUP", "NODE_OPTIONS",
	"NPM_CONFIG_", "YARN_",
	"GIT_", // 禁止任何 git 身份 / 凭据 / 配置注入（包括 GIT_SSH / GIT_ASKPASS）
	"SSH_", // SSH_AUTH_SOCK / SSH_AGENT_PID 等
	"AWS_", "GCP_", "GOOGLE_", "AZURE_", "ALIYUN_", "KSYUN_", "KS_", "TENCENT_",
	"GITHUB_", "GH_",
	"HTTPS_PROXY", "HTTP_PROXY", "ALL_PROXY", "NO_PROXY", "https_proxy", "http_proxy", "all_proxy", "no_proxy",
	"DOCKER_", "CONTAINER_", "KUBERNETES_", "K8S_",
	"XDG_", "DBUS_", "SESSION_MANAGER",
}

var denyEnvExact = map[string]struct{}{
	"LD_LIBRARY_PATH": {}, "LD_PRELOAD": {}, "SHELL": {}, "IFS": {},
	"HOSTNAME": {}, "USER": {}, "LOGNAME": {}, "PWD": {}, "OLDPWD": {},
	"BROWSER": {}, "EDITOR": {}, "VISUAL": {},
}

// allowEnvPrefixes 为允许调度器附加声明的白名单（按前缀匹配）：
// 语言工具链行为开关与构建元数据；deny 前缀优先生效。
var allowEnvPrefixes = []string{
	"GO", "CGO", "GOCACHE", "GOMODCACHE", "GOPATH", "GOPROXY", "GOSUMDB", "GOTOOLCHAIN",
	"CC", "CXX", "AR", "STRIP", "MAKE", "CMAKE", "GRADLE", "MAVEN", "MVN", "JAVA",
	"NODE", "NPM", "PIP", "UV", "POETRY", "CARGO", "RUST", "VCPKG", "MSB", "DOTNET",
	"BUILD_", "APP_", "EXTRA_",
	"LC_", "TZ", "PGVER",
}

// ValidateEnvKey 判定一个环境变量键是否允许从 SandboxSpec 注入。
func ValidateEnvKey(key string) bool {
	if key == "" || strings.ContainsAny(key, "= \t\n\x00") {
		return false
	}
	if strings.ToUpper(key) != key {
		// 环境变量键大小写敏感，策略命名空间强制仅大写，消除 ld_preload 类绕过。
		return false
	}
	if _, bad := denyEnvExact[key]; bad {
		return false
	}
	for _, p := range denyEnvPrefixes {
		if strings.HasPrefix(key, p) {
			return false
		}
	}
	for _, p := range allowEnvPrefixes {
		if strings.HasPrefix(key, p) {
			return true
		}
	}
	return false
}

// SanitizeEnvValue 拒绝含 NUL / 控制字符的环境变量值（防注入与日志逃逸）。
func SanitizeEnvValue(v string) bool {
	for _, r := range v {
		if r < 0x20 && r != '\t' {
			return false
		}
		if r == 0x7f {
			return false
		}
	}
	return !strings.ContainsRune(v, 0)
}

// BuildSandboxEnv 返回注入隔离区的环境切片（排序稳定确保确定性）。
// extra 必须已通过 ValidateEnvKey / SanitizeEnvValue，本函数再次全量强制。
func BuildSandboxEnv(homeDir string, extra map[string]string) ([]string, error) {
	env := append([]string{}, baselineEnv(homeDir)...)
	for k, v := range extra {
		if !ValidateEnvKey(k) {
			return nil, fmt.Errorf("%w: env key %q not allowlisted", ErrInvalidSpec, k)
		}
		if !SanitizeEnvValue(v) {
			return nil, fmt.Errorf("%w: env value for %q rejected", ErrInvalidSpec, k)
		}
		env = append(env, k+"="+v)
	}
	sort.Strings(env)
	return env, nil
}
