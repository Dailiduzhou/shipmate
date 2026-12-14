package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
)

func (c *cli) doctor(ctx context.Context, args []string) error {
	f := c.flags("doctor")
	gh, rt := githubFlags(f), runtimeFlags(f, "")
	bin := f.String("deployer-bin", "student-deployer", "部署器路径")
	machine := f.Bool("json", false, "输出 JSON")
	if err := parse(f, args); err != nil {
		return err
	}
	type check struct {
		Name    string `json:"name"`
		Status  string `json:"status"`
		Message string `json:"message"`
	}
	var results []check
	failed := false
	add := func(name, status, message string) {
		failed = failed || status == "FAIL"
		results = append(results, check{name, status, c.redact.RedactString(message)})
	}
	tool := func(name string) {
		if _, err := exec.LookPath(name); err != nil {
			add(name, "WARN", name+" 未安装或不在 PATH 中")
		} else {
			add(name, "OK", name)
		}
	}
	for _, name := range []string{"go", "docker", "git"} {
		tool(name)
	}
	if g, err := c.connect(gh, true); err != nil {
		add("github", "FAIL", err.Error())
	} else if g.token == "" {
		add("github", "WARN", "未设置 GitHub 令牌")
	} else if login, err := g.GetUser(ctx); err != nil {
		add("github", "FAIL", err.Error())
	} else {
		add("github", "OK", "login="+login)
	}
	if rt.base != "" {
		if r, err := c.connect(rt, true); err != nil {
			add("runtime", "FAIL", err.Error())
		} else {
			code, err := r.request(ctx, "GET", "/v1/tasks", nil, nil)
			switch {
			case code == 200 && r.token != "":
				add("runtime", "OK", "runtime reachable, authenticated")
			case code == 401 && r.token == "":
				add("runtime", "OK", "runtime reachable, auth enforced")
			case err != nil:
				add("runtime", "FAIL", err.Error())
			default:
				add("runtime", "FAIL", fmt.Sprintf("Runtime 鉴权响应异常 HTTP %d", code))
			}
		}
	}
	tool(*bin)
	if *machine {
		if err := json.NewEncoder(c.out).Encode(map[string]any{"checks": results, "ok": !failed}); err != nil {
			return err
		}
	} else {
		for _, v := range results {
			fmt.Fprintf(c.out, "[%s] %s\n", v.Status, v.Message)
		}
	}
	if failed {
		return errReported
	}
	return nil
}
