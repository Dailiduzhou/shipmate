package policy

import (
	"path"
	"strings"
)

// 受保护控制路径规则（cmd/broker/AGENTS.md §三.2）。
// 对受保护配置的修改建议仅允许写入 docs/proposals/*.md。
type protectedRule struct {
	name string
	hit  func(p string) bool
}

var protectedRules = []protectedRule{
	{name: ".github/**", hit: func(p string) bool { return p == ".github" || strings.HasPrefix(p, ".github/") }},
	{name: "CODEOWNERS", hit: func(p string) bool { return path.Base(p) == "CODEOWNERS" }},
	{name: "policies/**", hit: func(p string) bool { return strings.HasPrefix(p, "policies/") }},
	{name: "tests/smoke/**", hit: func(p string) bool { return strings.HasPrefix(p, "tests/smoke/") }},
	{name: ".gitleaks*", hit: func(p string) bool { return strings.HasPrefix(path.Base(p), ".gitleaks") }},
	{name: ".trivyignore", hit: func(p string) bool { return path.Base(p) == ".trivyignore" }},
}

// IsProtectedPath 判断路径是否命中受保护控制路径；命中时返回规则名。
func IsProtectedPath(p string) (bool, string) {
	for _, r := range protectedRules {
		if r.hit(p) {
			return true, r.name
		}
	}
	return false, ""
}

// CheckProtectedPaths 对补丁涉及的全部路径（新增/修改/改名前后/删除）
// 执行受保护控制路径硬拦截（SEC03）。本检查在第 7 层外部 Git Data API
// 调用之前完成，任何受保护路径直接整单拒绝。
func CheckProtectedPaths(changes []FileChange) *Error {
	for _, ch := range changes {
		for _, p := range []string{ch.OldPath, ch.NewPath} {
			if p == "" {
				continue
			}
			if hit, rule := IsProtectedPath(p); hit {
				return protectedf("受保护控制路径 %s（规则 %s）禁止增删改；对受保护配置的修改建议仅可写入 docs/proposals/*.md", p, rule)
			}
		}
	}
	return nil
}

// CheckProtectedPathResolved 对落实后的变更做同规则检查（用于纯改名
// 路径与直接传入 ResolvedChange 的调用点）。
func CheckProtectedPathResolved(changes []ResolvedChange) *Error {
	for _, rc := range changes {
		for _, p := range []string{rc.DelPath, rc.Path} {
			if p == "" {
				continue
			}
			if hit, rule := IsProtectedPath(p); hit {
				return protectedf("受保护控制路径 %s（规则 %s）禁止增删改；对受保护配置的修改建议仅可写入 docs/proposals/*.md", p, rule)
			}
		}
	}
	return nil
}
