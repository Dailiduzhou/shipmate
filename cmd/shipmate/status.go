package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"text/tabwriter"

	"github.com/Dailiduzhou/shipmate/internal/releaseauth"
	"github.com/Dailiduzhou/shipmate/internal/statemachine"
)

func deployer(ctx context.Context, bin, action string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, bin, action)
	cmd.Env = []string{}
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		switch key {
		case "GITHUB_TOKEN", "SHIPMATE_RUNTIME_API_KEY", "SHIPMATE_RUNTIME_API_KEY_FILE":
			continue
		}
		cmd.Env = append(cmd.Env, entry)
	}
	return cmd
}

func readStatus(ctx context.Context, bin string) (*statemachine.StatusReport, error) {
	data, err := deployer(ctx, bin, "status").Output()
	var exit *exec.ExitError
	frozen := errors.As(err, &exit) && exit.ExitCode() == releaseauth.ExitCodeOf(releaseauth.ErrCodeManualRequired)
	if err != nil && !frozen {
		return nil, fmt.Errorf("部署器 status 失败（%v）", err)
	}
	var s *statemachine.StatusReport
	if json.Unmarshal(data, &s) != nil || s == nil || frozen && !s.ManualRequired {
		return nil, errors.New("部署器状态 JSON 无效")
	}
	return s, nil
}

func (c *cli) printSlots(s *statemachine.StatusReport) {
	fmt.Fprintln(c.out, c.redact.RedactString(fmt.Sprintf("当前 active=%s release=%s generation=%d source_sha=%s", s.Active.Slot, s.Active.ReleaseID, s.Active.Generation, s.Active.SourceSHA)))
	if s.Previous.Slot != "" {
		fmt.Fprintln(c.out, c.redact.RedactString(fmt.Sprintf("回滚目标 previous=%s release=%s", s.Previous.Slot, s.Previous.ReleaseID)))
	} else {
		fmt.Fprintln(c.out, "无上一版本，无法回滚")
	}
}

func statusHints(s *statemachine.StatusReport) []string {
	var texts []string
	failed := s.ManualRequired
	if s.ManualRequired {
		texts = append(texts, s.ManualRequiredReason)
	}
	if !s.LocalActiveHealthy {
		texts = append(texts, s.LocalProbeDetail)
	}
	for _, line := range s.EventsTail {
		var event statemachine.Event
		if json.Unmarshal([]byte(line), &event) == nil && event.Status != "" {
			switch strings.ToLower(event.Status) {
			case "failure", "failed", "error":
				failed = true
			default:
				continue
			}
		}
		texts = append(texts, line)
	}
	hints := diagnoseHints(texts...)
	if len(hints) == 0 {
		switch {
		case !s.LocalActiveHealthy:
			return []string{"检查当前槽位的容器日志和 GET /readyz 响应，确认部署器使用了正确的槽位端口。"}
		case !s.ExternalHealthy:
			return []string{"检查 Caddy 的上游端口和外部域名，确认 GET /version 正常且 /internal/* 返回 403。"}
		case failed:
			return []string{"运行 shipmate status --json，核对 manual_required_reason 和 events_tail 中的失败步骤及错误码。"}
		}
	}
	return hints
}

func (c *cli) status(ctx context.Context, args []string) error {
	f := c.flags("status")
	bin := f.String("deployer-bin", "student-deployer", "部署器路径")
	machine := f.Bool("json", false, "输出 JSON")
	rt := runtimeFlags(f, "")
	if err := parse(f, args); err != nil {
		return err
	}
	s, err := readStatus(ctx, *bin)
	if err != nil {
		fmt.Fprintln(c.errOut, c.redact.RedactString(err.Error()))
	}
	var list struct {
		Tasks []taskSummary `json:"tasks"`
	}
	if rt.base != "" {
		r, err := c.connect(rt, false)
		if err == nil {
			err = r.get(ctx, "/v1/tasks", &list)
		}
		if err != nil || list.Tasks == nil {
			list.Tasks = nil
			if err == nil {
				err = errors.New("缺少 tasks 数组")
			}
			fmt.Fprintln(c.errOut, "Runtime 查询失败", c.redact.RedactString(err.Error()))
		}
	}
	if s == nil && list.Tasks == nil {
		return errReported
	}
	if *machine {
		for i := range list.Tasks {
			list.Tasks[i].Termination = c.safeText(list.Tasks[i].Termination)
		}
		if s != nil {
			s.ManualRequiredReason = c.safeText(s.ManualRequiredReason)
			s.LocalProbeDetail = c.safeText(s.LocalProbeDetail)
			for i, line := range s.EventsTail {
				s.EventsTail[i] = c.safeText(line)
			}
		}
		raw, err := json.Marshal(map[string]any{"deployer": s, "tasks": list.Tasks})
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(c.out, c.redact.RedactString(string(raw)))
		return err
	}
	if s != nil {
		mode := s.ApprovalMode
		if mode == "solo" {
			mode += " [单人模式]"
		}
		fmt.Fprintf(c.out, "审批模式 %s  应用类型 %s\n", c.redact.RedactString(mode), c.redact.RedactString(s.AppProfile))
		if s.ManualRequired {
			fmt.Fprintln(c.out, "[manual_required] 自动部署已冻结", c.safeText(s.ManualRequiredReason))
		}
		c.printSlots(s)
		fmt.Fprintf(c.out, "本地健康=%t  外部健康=%t  /internal/* 403=%t\n", s.LocalActiveHealthy, s.ExternalHealthy, s.ExternalInternalBlocked)
		c.printHints(statusHints(s))
	}
	if list.Tasks != nil {
		fmt.Fprintln(c.out, "近期 Agent 任务")
		w := tabwriter.NewWriter(c.out, 0, 2, 2, ' ', 0)
		fmt.Fprintln(w, "session_id\trepo\tstatus\ttermination\tpr_number")
		for _, t := range list.Tasks {
			fmt.Fprintln(w, c.safeText(fmt.Sprintf("%s\t%s\t%s\t%s\t%d", t.SessionID, t.Repo, t.Status, t.Termination, t.number())))
		}
		return w.Flush()
	}
	return nil
}
