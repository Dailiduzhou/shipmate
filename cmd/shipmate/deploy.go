package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
)

type taskSummary struct {
	SessionID   string `json:"session_id"`
	Repo        string `json:"repo"`
	Status      string `json:"status"`
	Termination string `json:"termination"`
	Proposal    *struct {
		Number  int    `json:"pr_number"`
		HeadSHA string `json:"head_sha"`
	} `json:"proposal"`
}

func (t taskSummary) number() int {
	if t.Proposal != nil {
		return t.Proposal.Number
	}
	return 0
}

type taskDetail struct {
	taskSummary
	Trace  []map[string]any `json:"trace"`
	Detail string           `json:"escalation_detail"`
	Todo   string           `json:"human_todo_md"`
}

func (c *cli) deploy(ctx context.Context, args []string) error {
	f := c.flags("deploy")
	gh, rt := githubFlags(f), runtimeFlags(f, "http://127.0.0.1:9100")
	repo := f.String("app-repo", "", "应用仓 owner/name")
	title := f.String("title", "", "改造任务标题")
	preset := f.String("preset", "", "构建预设，如 web-generic")
	branch := f.String("branch", "main", "基线分支")
	ci := f.String("ci-workflow", "ci.yaml", "PR 工作流文件")
	wait := f.Bool("wait", true, "等待 Agent 和 CI")
	poll := f.Duration("poll-interval", 3*time.Second, "轮询间隔")
	timeout := f.Duration("timeout", 15*time.Minute, "任务等待上限")
	if err := parse(f, args); err != nil {
		return err
	}
	if !validRepo(*repo) || strings.TrimSpace(*title) == "" {
		return errors.New("需要 --app-repo owner/name 和 --title")
	}
	if *poll <= 0 || *timeout <= 0 {
		return errors.New("轮询间隔和超时必须大于 0")
	}
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	g, err := c.connect(gh, false)
	if err != nil {
		return err
	}
	r, err := c.connect(rt, false)
	if err != nil {
		return err
	}
	info, err := g.GetRepo(ctx, *repo)
	if err != nil {
		return err
	}
	sha, err := g.GetBranchHeadSHA(ctx, *repo, *branch)
	if err != nil {
		return err
	}
	w, err := g.GetWorkflow(ctx, *repo, *ci)
	if err != nil {
		return err
	}
	body := map[string]any{"repo": *repo, "repo_full_name": *repo, "repo_id": info.ID, "base_sha": sha, "expected_head_sha": sha, "title": *title, "ci_workflow_ids": []int64{w.ID}}
	if *preset != "" {
		body["build_preset"] = *preset
	}
	var claim taskSummary
	code, err := r.request(ctx, "POST", "/v1/tasks", body, &claim)
	if err != nil {
		return err
	}
	sid := claim.SessionID
	if code != 202 || claim.Status != "accepted" || !regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`).MatchString(sid) || sid == "." || sid == ".." {
		return errors.New("Runtime 未返回有效的 202 accepted 会话")
	}
	fmt.Fprintln(c.out, "session_id="+c.redact.RedactString(sid))
	if !*wait {
		return nil
	}
	return c.followTask(ctx, r, sid, *repo, *poll)
}

func (c *cli) followTask(ctx context.Context, r *api, sid, repo string, interval time.Duration) error {
	seen, pr := 0, 0
	pending := false
	for {
		var t taskDetail
		if err := r.get(ctx, "/v1/tasks/"+url.PathEscape(sid), &t); err != nil {
			return err
		}
		for ; seen < len(t.Trace); seen++ {
			row := t.Trace[seen]
			line := fmt.Sprint(row["node"])
			for _, k := range []string{"ok", "pr_number", "state", "error_kind", "termination"} {
				if v, ok := row[k]; ok && v != nil && v != "" {
					line += fmt.Sprintf(" %s=%v", k, v)
				}
			}
			fmt.Fprintln(c.out, c.safeText(line))
			if n, ok := row["pr_number"].(float64); ok {
				pr = int(n)
			}
		}
		if t.number() > 0 {
			pr = t.number()
		}
		link := fmt.Sprintf("https://github.com/%s/pull/%d", repo, pr)
		if t.Status == "completed" || t.Termination != "" && t.Termination != "ci_pending" {
			if t.Termination == "success" {
				if pr < 1 {
					return errors.New("任务成功但缺少 PR 编号")
				}
				fmt.Fprintf(c.out, "成功 %s\n审查并合并应用 PR，待 image-publish.yaml 成功后执行 shipmate release --app-repo %s --ops-repo <owner/name>\n", link, repo)
				return nil
			}
			fmt.Fprintln(c.out, "termination="+c.safeText(t.Termination))
			for _, s := range []string{t.Detail, t.Todo} {
				if s != "" {
					fmt.Fprintln(c.out, c.safeText(s))
				}
			}
			texts := []string{t.Termination, t.Detail, t.Todo}
			for _, row := range t.Trace {
				if row["ok"] != true {
					texts = append(texts, fmt.Sprint(row))
				}
			}
			hints := diagnoseHints(texts...)
			if len(hints) == 0 {
				hints = []string{"用上方的 session_id 查找 Runtime 任务记录，核对最后失败的步骤和 error_kind。"}
			}
			c.printHints(hints)
			return errReported
		}
		if !pending && (t.Status == "ci_pending" || t.Termination == "ci_pending") && pr > 0 {
			fmt.Fprintln(c.out, "ci_pending 等待 CI", link)
			pending = true
		}
		select {
		case <-ctx.Done():
			return errors.New("等待超时，请用 shipmate status 查看任务")
		case <-time.After(interval):
		}
	}
}
