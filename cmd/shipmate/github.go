package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/Dailiduzhou/shipmate/internal/schema"
)

type credentials struct{ base, file, env string }

func githubFlags(f *flag.FlagSet) *credentials {
	a := &credentials{env: "GITHUB_TOKEN"}
	f.StringVar(&a.base, "api-base", "https://api.github.com", "GitHub API 地址")
	f.StringVar(&a.file, "token-file", "", "GitHub 令牌文件")
	return a
}

func runtimeFlags(f *flag.FlagSet, fallback string) *credentials {
	a := &credentials{env: "SHIPMATE_RUNTIME_API_KEY"}
	a.base = os.Getenv("SHIPMATE_RUNTIME_URL")
	if a.base == "" {
		a.base = fallback
	}
	f.Func("runtime-url", "Agent Runtime 地址（SHIPMATE_RUNTIME_URL）", func(value string) error { a.base = value; return nil })
	f.StringVar(&a.file, "runtime-key-file", "", "Runtime 密钥文件")
	return a
}

func (c *cli) connect(a *credentials, optional bool) (*api, error) {
	github := a.env == "GITHUB_TOKEN"
	if !github && a.file == "" {
		a.file = os.Getenv("SHIPMATE_RUNTIME_API_KEY_FILE")
	}
	key := strings.TrimSpace(os.Getenv(a.env))
	if a.file != "" {
		b, err := os.ReadFile(a.file)
		if err != nil {
			return nil, fmt.Errorf("%s 凭据文件不可读", a.env)
		}
		key = strings.TrimSpace(string(b))
	}
	if strings.ContainsAny(key, " \t\r\n") || key == "" && (a.file != "" || !optional) {
		return nil, fmt.Errorf("请配置有效的单行 %s 凭据", a.env)
	}
	c.redact.RegisterCanary(key)
	u, err := url.Parse(a.base)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, errors.New("API 地址无效")
	}
	client := &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 || via[0].Method != "GET" || !github || req.URL.User != nil {
			return http.ErrUseLastResponse
		}
		if !strings.EqualFold(req.URL.Host, u.Host) || req.URL.Scheme != u.Scheme {
			req.Header.Del("Authorization")
		}
		return nil
	}}
	return &api{strings.TrimRight(a.base, "/"), key, github, client}, nil
}

type api struct {
	base, token string
	github      bool
	client      *http.Client
}

const artifactLimit = 1 << 20

// Do not propagate signed redirect URLs or server response bodies into diagnostics.
func (a *api) request(ctx context.Context, method, path string, body, dst any) (int, error) {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.base+path, reader)
	if err != nil {
		return 0, errors.New("请求地址无效")
	}
	if a.github {
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	}
	req.Header.Set("User-Agent", "shipmate-cli/1.0")
	if a.token != "" {
		req.Header.Set("Authorization", "Bearer "+a.token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := a.client.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return 0, errors.New("请求超时")
		}
		return 0, errors.New("无法连接 API")
	}
	defer res.Body.Close()
	code := res.StatusCode
	if code < 200 || code >= 300 {
		return code, fmt.Errorf("%s %s HTTP %d", method, strings.Split(path, "?")[0], code)
	}
	if dst == nil {
		return code, nil
	}
	if data, ok := dst.(*[]byte); ok {
		*data, err = schema.ReadBounded(res.Body, artifactLimit)
		if err != nil {
			return code, errors.New("产物读取失败或超过 1 MiB")
		}
		return code, nil
	}
	raw, err := schema.ReadBounded(res.Body, 16<<20)
	if err != nil || json.Unmarshal(raw, dst) != nil {
		return code, errors.New("API JSON 响应无效或超限")
	}
	return code, nil
}

func (a *api) get(ctx context.Context, path string, dst any) error {
	_, err := a.request(ctx, "GET", path, nil, dst)
	return err
}

func (a *api) GetUser(ctx context.Context) (string, error) {
	var u struct{ Login string }
	err := a.get(ctx, "/user", &u)
	if err == nil && u.Login == "" {
		err = errors.New("缺少 GitHub login")
	}
	return u.Login, err
}

type repository struct {
	ID            int64
	FullName      string `json:"full_name"`
	DefaultBranch string `json:"default_branch"`
}

func (a *api) GetRepo(ctx context.Context, repo string) (repository, error) {
	var r repository
	err := a.get(ctx, "/repos/"+repo, &r)
	if err == nil && r.ID <= 0 {
		err = errors.New("仓库 ID 无效")
	}
	return r, err
}

var shaPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

func (a *api) GetBranchHeadSHA(ctx context.Context, repo, branch string) (string, error) {
	var b struct{ Commit struct{ SHA string } }
	err := a.get(ctx, "/repos/"+repo+"/branches/"+url.PathEscape(branch), &b)
	if err == nil && !shaPattern.MatchString(b.Commit.SHA) {
		err = errors.New("分支 HEAD SHA 无效")
	}
	return b.Commit.SHA, err
}

type workflow struct {
	ID          int64
	Path, State string
}

func (a *api) GetWorkflow(ctx context.Context, repo, file string) (workflow, error) {
	var w workflow
	err := a.get(ctx, "/repos/"+repo+"/actions/workflows/"+url.PathEscape(file), &w)
	if err == nil && w.ID <= 0 {
		err = errors.New("workflow ID 无效")
	}
	return w, err
}

type workflowRun struct {
	ID                              int64
	Path, Event, Status, Conclusion string
	HeadBranch                      string `json:"head_branch"`
	HeadSHA                         string `json:"head_sha"`
}

func (a *api) ListWorkflowRuns(ctx context.Context, repo, file, branch, event string) ([]workflowRun, error) {
	var list struct {
		Runs []workflowRun `json:"workflow_runs"`
	}
	q := url.Values{"branch": {branch}, "event": {event}, "status": {"success"}, "per_page": {"100"}}
	err := a.get(ctx, "/repos/"+repo+"/actions/workflows/"+url.PathEscape(file)+"/runs?"+q.Encode(), &list)
	return list.Runs, err
}

func (a *api) DownloadArtifactJSON(ctx context.Context, repo string, runID int64, name, filename string) ([]byte, error) {
	var list struct {
		Artifacts []struct {
			ID      int64
			Name    string
			Expired bool
		}
	}
	path := fmt.Sprintf("/repos/%s/actions/runs/%d/artifacts", repo, runID)
	if err := a.get(ctx, path, &list); err != nil {
		return nil, err
	}
	var id int64
	for _, item := range list.Artifacts {
		if item.Name == name && !item.Expired {
			if id != 0 {
				return nil, errors.New("存在重名产物")
			}
			id = item.ID
		}
	}
	if id <= 0 {
		return nil, fmt.Errorf("找不到有效的 %s 产物", name)
	}
	var data []byte
	if err := a.get(ctx, fmt.Sprintf("/repos/%s/actions/artifacts/%d/zip", repo, id), &data); err != nil {
		return nil, err
	}
	z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil || len(z.File) != 1 || z.File[0].Name != filename || !z.File[0].Mode().IsRegular() || z.File[0].UncompressedSize64 > artifactLimit {
		return nil, errors.New("产物 ZIP 内容无效或超过 1 MiB")
	}
	f, err := z.File[0].Open()
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return schema.ReadBounded(f, artifactLimit)
}

func (a *api) GetFileContent(ctx context.Context, repo, path, ref string) (string, []byte, error) {
	var file struct{ SHA, Content string }
	code, err := a.request(ctx, "GET", "/repos/"+repo+"/contents/"+path+"?ref="+url.QueryEscape(ref), nil, &file)
	if code == 404 {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	if file.SHA == "" {
		return "", nil, errors.New("缺少文件 SHA")
	}
	data, err := base64.StdEncoding.DecodeString(file.Content)
	return file.SHA, data, err
}

func (a *api) CreateBranch(ctx context.Context, repo, branch, sha string) error {
	code, err := a.request(ctx, "POST", "/repos/"+repo+"/git/refs", map[string]string{"ref": "refs/heads/" + branch, "sha": sha}, nil)
	if code == 422 || code == 409 {
		return fmt.Errorf("分支 %s 已存在或引用冲突，请检查已有 PR", branch)
	}
	return err
}

func (a *api) PutFileContent(ctx context.Context, repo, path, branch, message string, content []byte, existingSHA string) (string, error) {
	body := map[string]string{"branch": branch, "message": message, "content": base64.StdEncoding.EncodeToString(content)}
	if existingSHA != "" {
		body["sha"] = existingSHA
	}
	var result struct{ Commit struct{ SHA string } }
	_, err := a.request(ctx, "PUT", "/repos/"+repo+"/contents/"+path, body, &result)
	return result.Commit.SHA, err
}

type pullRequest struct {
	Number int
	URL    string `json:"html_url"`
}

func (a *api) CreatePR(ctx context.Context, repo, title, head, base, body string) (pullRequest, error) {
	var pr pullRequest
	_, err := a.request(ctx, "POST", "/repos/"+repo+"/pulls", map[string]string{"title": title, "head": head, "base": base, "body": body}, &pr)
	if err == nil && (pr.Number < 1 || pr.URL == "") {
		err = errors.New("无效的 PR 响应")
	}
	return pr, err
}

func (a *api) MergePR(ctx context.Context, repo string, number int, title, sha string) error {
	var result struct{ Merged bool }
	_, err := a.request(ctx, "PUT", fmt.Sprintf("/repos/%s/pulls/%d/merge", repo, number), map[string]string{"commit_title": title, "sha": sha}, &result)
	if err == nil && !result.Merged {
		return errors.New("GitHub 未合并 PR，请检查分支保护和审批状态")
	}
	return err
}
