package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/Dailiduzhou/shipmate/internal/schema"
)

func (g *api) latestBuild(ctx context.Context, repo string) (workflowRun, error) {
	runs, err := g.ListWorkflowRuns(ctx, repo, "image-publish.yaml", "main", "push")
	if err != nil {
		return workflowRun{}, err
	}
	// GitHub returns the most recent workflow runs first.
	for _, r := range runs {
		if r.ID > 0 && r.Status == "completed" && r.Conclusion == "success" && r.Event == "push" && r.HeadBranch == "main" && (r.Path == "" || r.Path == ".github/workflows/image-publish.yaml") {
			return r, nil
		}
	}
	return workflowRun{}, errors.New("未找到 main 上成功的 image-publish.yaml push 构建")
}

func (c *cli) release(ctx context.Context, args []string) error {
	f := c.flags("release")
	repos, auth := repoFlags(f), githubFlags(f)
	config := f.String("config-revision", "prod-cfg-v1", "宿主配置版本")
	migration := f.String("migration-mode", "none", "none 或 expand")
	target := f.Int64("migration-target", -1, "迁移目标，-1 取候选最高版本")
	id := f.Int64("build-run-id", 0, "指定可信构建 run ID")
	confirm := f.Bool("confirm", false, "solo 模式直接确认合并")
	dry := f.Bool("dry-run", false, "仅输出发布请求")
	if err := parse(f, args); err != nil {
		return err
	}
	if err := repos.validate(); err != nil {
		return err
	}
	if *target < -1 || *id < 0 {
		return errors.New("迁移目标或构建 ID 无效")
	}
	g, err := c.connect(auth, false)
	if err != nil {
		return err
	}
	build := workflowRun{ID: *id}
	if *id == 0 {
		build, err = g.latestBuild(ctx, repos.app)
		if err != nil {
			return err
		}
	}
	data, err := g.DownloadArtifactJSON(ctx, repos.app, build.ID, "candidate.json", "candidate.json")
	if err != nil {
		return err
	}
	candidate, err := schema.DecodeStrict[schema.Candidate](bytes.NewReader(data), artifactLimit, schema.NameCandidate)
	if err != nil {
		return errors.New("ERR_SCHEMA_STRICT candidate.json 校验失败")
	}
	if candidate.BuildRunID != strconv.FormatInt(build.ID, 10) || build.HeadSHA != "" && candidate.SourceSha != build.HeadSHA {
		return errors.New("candidate.json 与构建 run 或提交不匹配")
	}
	if *target == -1 {
		*target = candidate.HighestMigrationVersion
	}
	req := schema.ProdRequest{SchemaVersion: 1, AppID: candidate.AppID, SourceSha: candidate.SourceSha,
		BuildRunID: candidate.BuildRunID, Image: candidate.Image, ConfigRevision: *config, MigrationMode: *migration,
		MigrationTargetVersion: *target, MigrationsSha256: candidate.MigrationsSha256}
	raw, err := json.MarshalIndent(req, "", "  ")
	if err != nil {
		return err
	}
	if err = schema.Validate(schema.NameRequestsProd, raw); err != nil {
		return errors.New("ERR_SCHEMA_STRICT requests/prod.json 校验失败，请检查配置版本与迁移参数")
	}
	if *dry {
		_, err = fmt.Fprintln(c.out, string(raw))
		return err
	}
	return c.openRelease(ctx, g, *repos, req, append(raw, '\n'), *confirm)
}

func (c *cli) openRelease(ctx context.Context, g *api, repos repositories, req schema.ProdRequest, raw []byte, confirm bool) error {
	const path = "requests/prod.json"
	branch := "release/" + req.BuildRunID
	title := "发布 " + req.AppID + " 构建 " + req.BuildRunID
	base, err := g.GetBranchHeadSHA(ctx, repos.ops, "main")
	if err != nil {
		return err
	}
	blob, old, err := g.GetFileContent(ctx, repos.ops, path, base)
	if err != nil {
		return err
	}
	if bytes.Equal(bytes.TrimSpace(raw), bytes.TrimSpace(old)) {
		return errors.New("main 已包含相同发布请求")
	}
	if err = g.CreateBranch(ctx, repos.ops, branch, base); err != nil {
		return err
	}
	commit, err := g.PutFileContent(ctx, repos.ops, path, branch, title, raw, blob)
	if err != nil {
		return err
	}
	summary := fmt.Sprintf("app_id=%s\nimage=%s\nsource_sha=%s\nconfig_revision=%s\nmigration_mode=%s migration_target_version=%d", req.AppID, req.Image, req.SourceSha, req.ConfigRevision, req.MigrationMode, req.MigrationTargetVersion)
	pr, err := g.CreatePR(ctx, repos.ops, title, branch, "main", summary)
	if err != nil {
		return err
	}
	link := c.redact.RedactString(pr.URL)
	if repos.mode == "team" {
		fmt.Fprintf(c.out, "发布 PR %s\n请独立审查人批准并合并 PR，然后在 release.yaml 中批准 production Environment。\n", link)
		return nil
	}
	fmt.Fprintf(c.out, "[MODE: solo]\n%s\nPR %s\n", summary, link)
	if !confirm && !c.confirm("DEPLOY") {
		return errors.New("未确认，PR 保持打开，未合并")
	}
	// Bind the merge to our Contents API commit even if the branch moves during confirmation.
	if !shaPattern.MatchString(commit) {
		return errors.New("未取得发布提交 SHA，PR 保持打开")
	}
	if err = g.MergePR(ctx, repos.ops, pr.Number, title, commit); err != nil {
		return err
	}
	fmt.Fprintf(c.out, "已合并，查看发布进度 https://github.com/%s/actions\n", repos.ops)
	return nil
}
