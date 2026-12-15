package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/Dailiduzhou/shipmate/internal/atomicfile"
	"github.com/Dailiduzhou/shipmate/internal/schema"
)

type appScan struct {
	stack    string
	postgres bool
	ready    map[string]bool
}

var checks = []string{"Dockerfile", ".dockerignore", "/livez", "/readyz", "/version", "SIGTERM", "USER 10001:10001"}
var dockerUser = regexp.MustCompile(`(?im)^[ \t]*USER[ \t]+10001:10001[ \t]*\r?$`)

func scanAppDir(dir string) (appScan, error) {
	scan := appScan{stack: "unknown", ready: make(map[string]bool)}
	dir = filepath.Clean(dir)
	info, err := os.Lstat(dir)
	if err != nil {
		return scan, err
	}
	if !info.IsDir() {
		return scan, errors.New("--dir 必须是可扫描的应用目录")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return scan, err
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return scan, err
	}
	for _, part := range strings.Split(filepath.ToSlash(real), "/") {
		if part == "secrets" || strings.HasPrefix(part, ".env") {
			return scan, errors.New("--dir 不允许扫描秘密目录")
		}
	}
	var migrations, goMod bool
	priority := 0
	detect := func(stack string, score int) {
		if score > priority {
			priority, scan.stack = score, stack
		}
	}
	err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == dir {
			return nil
		}
		name := d.Name()
		if d.IsDir() {
			switch name {
			case ".git", "node_modules", ".venv", "venv", "__pycache__", "secrets":
				return fs.SkipDir
			}
			if strings.HasPrefix(name, ".env") {
				return fs.SkipDir
			}
			if path == filepath.Join(dir, "migrations") {
				migrations = true
			}
			return nil
		}
		if !d.Type().IsRegular() || strings.HasPrefix(name, ".env") {
			return nil
		}
		root := filepath.Dir(path) == dir
		score := 1
		if root {
			score = 2
			switch name {
			case "go.mod":
				goMod = true
				detect("go", 5)
			case "package.json":
				detect("node", 4)
			case "pyproject.toml", "requirements.txt", "setup.py", "Pipfile":
				detect("python", 4)
			case ".dockerignore", "Dockerfile":
				scan.ready[name] = true
			}
		}
		switch filepath.Ext(name) {
		case ".py":
			detect("python", score)
		case ".go":
			detect("go", score)
		case ".js", ".ts", ".mjs", ".cjs", ".jsx", ".tsx":
			detect("node", score)
		default:
			if !root || name != "Dockerfile" {
				return nil
			}
		}
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		defer file.Close()
		text, err := io.ReadAll(io.LimitReader(file, 512<<10))
		if err != nil {
			return err
		}
		if bytes.IndexByte(text, 0) >= 0 {
			return nil
		}
		if name == "Dockerfile" {
			scan.ready["USER 10001:10001"] = dockerUser.Match(text)
			return nil
		}
		for _, key := range []string{"/livez", "/readyz", "/version", "SIGTERM"} {
			if bytes.Contains(text, []byte(key)) {
				scan.ready[key] = true
			}
		}
		return nil
	})
	scan.postgres = goMod && migrations
	return scan, err
}

func defaultID(repo string) string {
	_, name, _ := strings.Cut(repo, "/")
	id := strings.Trim(regexp.MustCompile(`[^a-z0-9-]+`).ReplaceAllString(strings.ToLower(name), "-"), "-")
	if id == "" {
		return "app"
	}
	if id[0] < 'a' {
		id = "app-" + id
	}
	return strings.TrimRight(id[:min(len(id), 63)], "-")
}

type initOptions struct {
	*repositories
	id, profile, domain, dir, out string
	appID, opsID, workflowID      string
	stateRoot                     string
	blue, green                   uint64
	apply                         bool
}

func (o *initOptions) configureSlots(ports string) error {
	if ports == "" && o.stateRoot == "" {
		return nil
	}
	blue, green, _ := strings.Cut(ports, ":")
	b, errB := strconv.ParseUint(blue, 10, 16)
	g, errG := strconv.ParseUint(green, 10, 16)
	if errB != nil || errG != nil || b < 1024 || g < 1024 || b == g {
		return errors.New("--slot-ports 需指定两个不同的 1024..65535 端口，例如 18180:18181")
	}
	o.blue, o.green = b, g
	if o.stateRoot == "" {
		o.stateRoot = "/var/lib/shipmate/" + o.id
	}
	if !regexp.MustCompile(`^/[a-zA-Z0-9_./-]+$`).MatchString(o.stateRoot) || filepath.Clean(o.stateRoot) != o.stateRoot {
		return errors.New("--state-root 需为规范的绝对目录路径，仅允许字母、数字、_、-、. 和 /")
	}
	return nil
}

func (o *initOptions) resolve(ctx context.Context, g *api) error {
	app, err := g.GetRepo(ctx, o.app)
	if err != nil {
		return err
	}
	ops, err := g.GetRepo(ctx, o.ops)
	if err != nil {
		return err
	}
	w, err := g.GetWorkflow(ctx, o.ops, "release.yaml")
	// GetWorkflow returns the HTTP status in the error text. Only first-time
	// onboarding may proceed without an existing release workflow.
	if err != nil && !(o.apply && strings.HasSuffix(err.Error(), " HTTP 404")) {
		return err
	}
	o.appID, o.opsID, o.workflowID = strconv.FormatInt(app.ID, 10), strconv.FormatInt(ops.ID, 10), strconv.FormatInt(w.ID, 10)
	return nil
}

func (o initOptions) policy() ([]byte, error) {
	owner, _, _ := strings.Cut(o.app, "/")
	p := map[string]any{
		"schema_version": 1, "app_id": o.id, "environment": "production", "approval_mode": o.mode, "app_profile": o.profile,
		"app_repo_id": o.appID, "ops_repo_id": o.opsID, "release_workflow_id": o.workflowID,
		"image_registry_prefixes":  []string{"ghcr.io/" + strings.ToLower(owner) + "/"},
		"allowed_config_revisions": []string{"prod-cfg-v1"}, "ops_scripts_sha256": map[string]string{},
	}
	raw, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return nil, err
	}
	if err = schema.Validate(schema.NameHostPolicy, raw); err != nil {
		return nil, fmt.Errorf("host-policy.json 校验失败，检查 app-id、profile 和数字 ID（%w）", err)
	}
	return append(raw, '\n'), nil
}

func (c *cli) initApp(ctx context.Context, args []string) error {
	f := c.flags("init")
	o := initOptions{repositories: repoFlags(f)}
	auth := githubFlags(f)
	f.StringVar(&o.dir, "dir", ".", "只读扫描目录")
	f.StringVar(&o.out, "out", "./shipmate-init", "脚手架输出目录")
	f.StringVar(&o.id, "app-id", "", "应用标识，默认取仓库名")
	f.StringVar(&o.profile, "profile", "auto", "auto、web-stateless 或 postgres-app")
	f.StringVar(&o.domain, "domain", "localhost", "外部域名")
	f.StringVar(&o.appID, "app-repo-id", "0", "应用仓数字 ID")
	f.StringVar(&o.opsID, "ops-repo-id", "0", "运维仓数字 ID")
	f.StringVar(&o.workflowID, "release-workflow-id", "0", "发布工作流数字 ID")
	resolve := f.Bool("resolve-github", false, "从 GitHub 读取仓库和工作流 ID")
	f.BoolVar(&o.apply, "apply", false, "解析 GitHub ID 并在应用仓和运维仓创建接入 PR")
	ports := f.String("slot-ports", "", "隔离蓝绿槽位端口，例如 18180:18181")
	f.StringVar(&o.stateRoot, "state-root", "", "与 --slot-ports 配合使用，默认 /var/lib/shipmate/<app-id>")
	if err := parse(f, args); err != nil {
		return err
	}
	if err := o.validate(); err != nil {
		return err
	}
	if !regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?$`).MatchString(o.domain) {
		return errors.New("--domain 请填写不含协议和路径的域名")
	}
	if o.id == "" {
		o.id = defaultID(o.app)
	}
	if err := o.configureSlots(*ports); err != nil {
		return err
	}
	scan, err := scanAppDir(o.dir)
	if err != nil {
		return err
	}
	if o.profile == "auto" {
		o.profile = "web-stateless"
		if scan.postgres {
			o.profile = "postgres-app"
		}
	}
	var g *api
	if *resolve || o.apply {
		g, err = c.connect(auth, false)
		if err != nil {
			return err
		}
		if err = o.resolve(ctx, g); err != nil {
			return err
		}
	}
	raw, err := o.policy()
	if err != nil {
		return err
	}
	fmt.Fprintf(c.out, "应用 %s  技术栈 %s  profile=%s  mode=%s\n", c.redact.RedactString(o.id), scan.stack, o.profile, o.mode)
	missing := false
	for _, key := range checks {
		status := "已有"
		if !scan.ready[key] {
			status = "缺少"
			missing = true
		}
		fmt.Fprintf(c.out, "[%s] %s\n", status, key)
	}
	if missing {
		fmt.Fprintln(c.out, "运行 shipmate deploy，让 Agent 通过 PR 补齐缺失项。")
	}
	files := o.templates(scan.stack)
	files["ops/policies/host-policy.json"] = string(raw)
	if err = writeTemplates(o.out, files); err != nil {
		return err
	}
	fmt.Fprintln(c.out, "下一步请看", c.redact.RedactString(filepath.Join(o.out, "NEXT_STEPS.md")))
	if o.apply {
		if o.workflowID == "0" {
			fmt.Fprintln(c.out, "运维仓尚无 release.yaml，release_workflow_id 暂为 0。合并运维仓 PR 后请重新运行 shipmate init --resolve-github，并提交更新后的 host-policy.json。")
		}
		if err := c.onboard(ctx, g, o.app, files, "app/.github/workflows/ci.yaml", "app/.github/workflows/image-publish.yaml"); err != nil {
			return err
		}
		return c.onboard(ctx, g, o.ops, files, "ops/.github/workflows/release.yaml", "ops/policies/host-policy.json")
	}
	return nil
}

func (c *cli) onboard(ctx context.Context, g *api, repo string, files map[string]string, names ...string) error {
	const branch = "shipmate/init"
	base, err := g.GetBranchHeadSHA(ctx, repo, "main")
	if err != nil {
		return err
	}
	// Compare against the exact commit used for the branch. Avoid an empty PR
	// (and an orphan branch) when main already has every requested file.
	changed := false
	for _, name := range names {
		_, path, _ := strings.Cut(name, "/")
		blob, old, err := g.GetFileContent(ctx, repo, path, base)
		if err != nil {
			return err
		}
		data := []byte(files[name])
		if bytes.Equal(old, data) {
			continue
		}
		if !changed {
			if err := g.CreateBranch(ctx, repo, branch, base); err != nil {
				return err
			}
			changed = true
		}
		if _, err := g.PutFileContent(ctx, repo, path, branch, "接入 Shipmate "+path, data, blob); err != nil {
			return err
		}
	}
	if !changed {
		fmt.Fprintln(c.out, c.redact.RedactString(repo), "main 已包含接入配置，跳过 PR")
		return nil
	}
	pr, err := g.CreatePR(ctx, repo, "接入 Shipmate", branch, "main", "请审查工作流权限和部署配置。")
	if err != nil {
		return err
	}
	fmt.Fprintln(c.out, "接入 PR", c.safeText(pr.URL))
	return nil
}

// Each file is replaced by rename, never by following an existing destination symlink.
func writeTemplates(out string, files map[string]string) error {
	if err := os.MkdirAll(out, 0755); err != nil {
		return err
	}
	for name, data := range files {
		dir := out
		for _, part := range strings.Split(filepath.Dir(name), "/") {
			if part == "." {
				continue
			}
			dir = filepath.Join(dir, part)
			if err := os.Mkdir(dir, 0755); err != nil && !os.IsExist(err) {
				return err
			}
			info, err := os.Lstat(dir)
			if err != nil || !info.IsDir() {
				return fmt.Errorf("输出路径不是普通目录 %s", dir)
			}
		}
		if err := atomicfile.Write(filepath.Join(out, name), []byte(data), 0644); err != nil {
			return err
		}
	}
	return nil
}
