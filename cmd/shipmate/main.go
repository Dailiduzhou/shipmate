package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"

	"github.com/Dailiduzhou/shipmate/internal/redact"
)

func main() { os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr)) }

type cli struct {
	in          io.Reader
	out, errOut io.Writer
	redact      *redact.Redactor
}

func run(args []string, in io.Reader, out, errOut io.Writer) int {
	c := &cli{in, out, errOut, redact.New()}
	c.redact.RegisterCanary(os.Getenv("GITHUB_TOKEN"), os.Getenv("SHIPMATE_RUNTIME_API_KEY"), os.Getenv("STUDENT_DEPLOYER_GITHUB_TOKEN"))
	commands := map[string]func(context.Context, []string) error{
		"doctor": c.doctor, "init": c.initApp, "deploy": c.deploy, "release": c.release, "status": c.status, "rollback": c.rollback,
		"preload": c.preload, "host": c.hostInstall,
	}
	const usage = "用法：shipmate doctor | init | deploy | release | status | rollback | preload | host install  （子命令加 --help 查看参数）"
	if len(args) == 0 || commands[args[0]] == nil {
		if len(args) > 0 && (args[0] == "help" || args[0] == "-h" || args[0] == "--help") {
			fmt.Fprintln(out, usage)
			return 0
		}
		fmt.Fprintln(errOut, usage)
		return 2
	}
	err := commands[args[0]](context.Background(), args[1:])
	if err == nil || errors.Is(err, flag.ErrHelp) {
		return 0
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() > 0 {
		return exit.ExitCode()
	}
	if !errors.Is(err, errReported) {
		fmt.Fprintln(errOut, c.safeText(err.Error()))
	}
	if errors.Is(err, errUsage) {
		return 2
	}
	return 1
}

// Strip signed query strings before displaying API-provided text.
var urlQuery = regexp.MustCompile(`(?i)(https?://[^\s"<>?]+)\?[^\s"<>]*`)

func (c *cli) safeText(text string) string {
	return c.redact.RedactString(urlQuery.ReplaceAllString(text, "$1"))
}

var errReported = errors.New("检查失败")

func (c *cli) flags(name string) *flag.FlagSet {
	f := flag.NewFlagSet("shipmate "+name, flag.ContinueOnError)
	f.SetOutput(io.Discard)
	f.Usage = func() {
		f.SetOutput(c.out)
		fmt.Fprintf(c.out, "用法：shipmate %s [选项]\n", name)
		f.PrintDefaults()
		f.SetOutput(io.Discard)
	}
	return f
}

func parse(f *flag.FlagSet, args []string) error {
	if err := f.Parse(args); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return errors.New("参数格式错误，请使用 --help 查看选项")
	}
	return nil
}

var repoPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9_.-]+$`)

func validRepo(s string) bool {
	return repoPattern.MatchString(s) && !strings.HasSuffix(s, "/.") && !strings.HasSuffix(s, "/..")
}

type repositories struct{ app, ops, mode string }

func repoFlags(f *flag.FlagSet) *repositories {
	r := new(repositories)
	f.StringVar(&r.app, "app-repo", "", "应用仓 owner/name")
	f.StringVar(&r.ops, "ops-repo", "", "运维仓 owner/name")
	f.StringVar(&r.mode, "mode", "team", "team 或 solo")
	return r
}

func (r repositories) validate() error {
	if !validRepo(r.app) || !validRepo(r.ops) || strings.EqualFold(r.app, r.ops) {
		return errors.New("--app-repo 和 --ops-repo 必须是不同的 owner/name")
	}
	if r.mode != "team" && r.mode != "solo" {
		return errors.New("--mode 仅支持 team 或 solo")
	}
	return nil
}

func (c *cli) confirm(word string) bool {
	fmt.Fprintf(c.out, "请输入 %s 确认：", word)
	line, err := bufio.NewReader(c.in).ReadString('\n')
	return (err == nil || err == io.EOF) && strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r") == word
}
