package gitops

import (
	"bytes"
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"regexp"
	"strings"

	"github.com/Dailiduzhou/shipmate/internal/policy"
	"github.com/Dailiduzhou/shipmate/internal/redact"
)

// 仅导出根构建清单、源码、Web 资源和正向迁移。
const workspaceFileStem = `([a-zA-Z0-9_-]+/)*[a-zA-Z0-9_-][a-zA-Z0-9_.-]*`

var workspacePath = regexp.MustCompile(`^(` + workspaceFileStem + `\.(go|py|js|mjs|cjs|ts)|` +
	`templates/` + workspaceFileStem + `\.html|static/` + workspaceFileStem + `\.(css|html)|` +
	`migrations/[a-zA-Z0-9_-]+\.up\.sql)$`)

func allowedWorkspacePath(name string) bool {
	switch name {
	case "Dockerfile", ".dockerignore", "go.mod", "go.sum", "requirements.txt", "pyproject.toml",
		"package.json", "package-lock.json", "tsconfig.json":
		return true
	}
	if !workspacePath.MatchString(name) {
		return false
	}
	for _, segment := range strings.Split(name, "/") {
		switch segment {
		case "node_modules", "venv", ".venv", "__pycache__", "secrets", ".git", ".github":
			return false
		}
	}
	return true
}

// Workspace 在会话绑定的提交上只读预演，与 Submit 共用补丁解析和树复验。
func (s *Submitter) Workspace(ctx context.Context, head, diff string) (map[string][]byte, error) {
	var changes []policy.FileChange
	if diff != "" {
		parsed, err := parseProposal(diff)
		if err != nil {
			return nil, err
		}
		changes = parsed
	}
	tree, _, err := s.fetchBaseTree(ctx, head)
	if err != nil {
		return nil, err
	}
	updated := make(map[string][]byte)
	if diff != "" {
		candidate, resolved, perr := s.resolveTree(ctx, tree, changes)
		if perr != nil {
			return nil, perr
		}
		tree = candidate
		for _, rc := range resolved {
			updated[rc.Path] = rc.Content
		}
	}
	files := make(map[string][]byte)
	total := 0
	for name, entry := range tree {
		if !allowedWorkspacePath(name) {
			continue
		}
		if entry.Mode != normalFileMode || len(files) >= 128 || len(name) > 512 {
			return nil, errRead
		}
		data, ok := updated[name]
		if !ok {
			blob, fetchErr := s.fetchBlob(ctx, entry.SHA)
			if fetchErr != nil {
				return nil, fetchErr
			}
			data = blob
		}
		total += len(data)
		if len(data) > MaxReadFile || total > MaxReadTotal || !safeWorkspaceFile(name, data) {
			return nil, errRead
		}
		files[name] = data
	}
	return files, nil
}

// 检查时区分 Go 变量引用和密码字面量。只在扫描副本中擦除赋值符，
// 凭据形态、Canary、注释及字符串仍须通过完整检查。构建始终使用原始字节。
func safeWorkspaceFile(name string, data []byte) bool {
	if policy.CheckTextContent(data) != nil {
		return false
	}
	if bytes.Equal(data, redact.Redact(data)) {
		return true
	}
	if !strings.HasSuffix(name, ".go") {
		return false
	}
	fs := token.NewFileSet()
	file, err := parser.ParseFile(fs, name, data, 0)
	if err != nil {
		return false
	}
	scan := bytes.Clone(data)
	ast.Inspect(file, func(node ast.Node) bool {
		switch n := node.(type) {
		case *ast.AssignStmt:
			if n.Tok == token.ASSIGN && len(n.Rhs) == 1 {
				if id, ok := n.Rhs[0].(*ast.Ident); ok && id.Obj != nil {
					scan[fs.PositionFor(n.TokPos, false).Offset] = ' '
				}
			}
		case *ast.ValueSpec:
			if len(n.Values) == 1 {
				if lit, ok := n.Values[0].(*ast.BasicLit); ok && lit.Value == `"/run/secrets/db_app_password"` {
					start := fs.PositionFor(n.Names[0].End(), false).Offset
					end := fs.PositionFor(lit.Pos(), false).Offset
					if pos := bytes.IndexByte(scan[start:end], '='); pos >= 0 {
						scan[start+pos] = ' '
					}
				}
			}
		}
		return true
	})
	return bytes.Equal(scan, redact.Redact(scan))
}
