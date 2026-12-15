package main

import (
	"fmt"
	"strings"
)

func diagnoseHints(texts ...string) []string {
	text := strings.ToLower(strings.Join(texts, "\n"))
	var hints []string
	for _, rule := range []struct {
		keys []string
		hint string
	}{
		{[]string{"read-only file system", "erofs", "permission denied"}, "容器根文件系统只读且以 UID 10001 运行：请把临时文件/SQLite 写到 /tmp，或改用外部数据库。"},
		{[]string{"err_candidate_rejected", "livez", "readyz", "connection refused"}, "候选容器未就绪：请确认应用监听 0.0.0.0:8080，并实现 GET /livez、GET /readyz、GET /version。"},
		{[]string{"graceful shutdown", "sigterm", "503 while draining"}, "优雅退出检查未通过：收到 SIGTERM 时须立即让 GET /readyz 返回 503，并在排空后以退出码 0 结束。"},
		{[]string{"err_manifest_unauthorized", "host policy"}, "宿主授权校验拒绝：检查 host-policy.json 中的 app_repo_id、ops_repo_id、release_workflow_id、approval_mode 与 image_registry_prefixes。"},
		{[]string{"could not find a version", "temporary failure in name resolution", "eai_again", "enotfound"}, "构建沙箱默认断网（--net=none）：请用 shipmate preload 生成依赖预下载清单，并通过 buildexecd -predownload-file 注入。"},
		{[]string{"err_policy_protected_path"}, "修改命中受保护控制路径（如 .github/**、CODEOWNERS、policies/**）：请由人工直接审查合入，或将建议写入 docs/proposals/*.md。"},
		{[]string{"err_session_pool_exhausted"}, "Runtime 会话令牌池已耗尽：请清理已结束会话或在宿主扩充 bx-sessions.json 令牌池。"},
	} {
		for _, key := range rule.keys {
			if strings.Contains(text, key) {
				hints = append(hints, rule.hint)
				break
			}
		}
	}
	return hints
}

func (c *cli) printHints(hints []string) {
	if len(hints) == 0 {
		return
	}
	fmt.Fprintln(c.out, "排障建议：")
	for _, hint := range hints {
		fmt.Fprintln(c.out, "-", hint)
	}
}
