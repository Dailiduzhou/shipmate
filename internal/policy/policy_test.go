package policy

import (
	"strings"
	"testing"
)

// 黄金夹具由真实 `git diff` 产出（Pro Git 命令字面量与仓库内生成输出的
// 外部校验值）， BlobSHA/对象哈希均为真实 git 计算结果。

const goldenDiff = `diff --git a/context.txt b/context.txt
new file mode 100644
index 0000000..b3d020a
--- /dev/null
+++ b/context.txt
@@ -0,0 +1,3 @@
+line1
+line2-changed
+line3
diff --git a/docs/proposals/p2.md b/docs/proposals/p2.md
new file mode 100644
index 0000000..8981389
--- /dev/null
+++ b/docs/proposals/p2.md
@@ -0,0 +1 @@
+proposal 2 body
diff --git a/main.go b/main.go
index 38dd16d..721e27b 100644
--- a/main.go
+++ b/main.go
@@ -1,3 +1,5 @@
 package main
` + " \n" + `-func main() {}
+import "fmt"
+
+func main() { fmt.Println("hi") }
diff --git a/nonl.txt b/nonl.txt
index 8d493ea..b84c429 100644
--- a/nonl.txt
+++ b/nonl.txt
@@ -1 +1 @@
-end-no-newline
\ No newline at end of file
+still-no-newline-but-longer
\ No newline at end of file
diff --git a/old.txt b/old.txt
deleted file mode 100644
index 83db48f..0000000
--- a/old.txt
+++ /dev/null
@@ -1,3 +0,0 @@
-line1
-line2
-line3
diff --git a/sql_ok.txt b/sql_ok.txt
new file mode 100644
index 0000000..4f7dfc0
--- /dev/null
+++ b/sql_ok.txt
@@ -0,0 +1 @@
+UPDATE t SET x=1;
diff --git a/sub/ren.txt b/sub/renamed.txt
similarity index 100%
rename from sub/ren.txt
rename to sub/renamed.txt
`

func goldenBase() map[string]string {
	return map[string]string{
		"main.go":     "package main\n\nfunc main() {}\n",
		"old.txt":     "line1\nline2\nline3\n",
		"nonl.txt":    "end-no-newline",
		"sub/ren.txt": "renamed content\n",
		"evil.txt":    "DROP TABLE x;",
	}
}

func TestParseGoldens(t *testing.T) {
	changes, err := ParseUnifiedDiff(goldenDiff)
	if err != nil {
		t.Fatalf("解析黄金补丁失败: %+v", err)
	}
	if len(changes) != 7 {
		t.Fatalf("期望 7 个文件分节, got %d", len(changes))
	}
	byPath := map[string]FileChange{}
	for _, ch := range changes {
		byPath[string(ch.Kind)+"|"+ch.NewPath+ch.OldPath] = ch
		if err := CheckPatchShape([]FileChange{ch}); err != nil {
			t.Fatalf("黄金补丁分节形态校验失败 %+v: %+v", ch, err)
		}
	}
	kinds := map[string]ChangeKind{}
	for _, ch := range changes {
		key := ch.NewPath
		if key == "" {
			key = ch.OldPath
		}
		if k, dup := kinds[key]; dup {
			t.Fatalf("重复路径 %s (%s)", key, k)
		}
		kinds[key] = ch.Kind
	}
	want := map[string]ChangeKind{
		"context.txt":          KindAdded,
		"docs/proposals/p2.md": KindAdded,
		"sql_ok.txt":           KindAdded,
		"main.go":              KindModified,
		"nonl.txt":             KindModified,
		"old.txt":              KindDeleted,
		"sub/renamed.txt":      KindRenamed,
	}
	for p, k := range want {
		if kinds[p] != k {
			t.Fatalf("路径 %s 形态 = %s, want %s", p, kinds[p], k)
		}
	}
}

func TestResolveApplyGoldens(t *testing.T) {
	changes, err := ParseUnifiedDiff(goldenDiff)
	if err != nil {
		t.Fatalf("parse: %+v", err)
	}
	base := goldenBase()
	resolved, err := ResolveChanges(changes, func(path string) ([]byte, error) {
		c, ok := base[path]
		if !ok {
			t.Fatalf("意外请求基准文件 %s", path)
		}
		return []byte(c), nil
	})
	if err != nil {
		t.Fatalf("ResolveChanges: %+v", err)
	}
	expect := map[string]struct {
		content string
		sha     string
	}{
		"context.txt":          {"line1\nline2-changed\nline3\n", "b3d020a822680833708124dadc72c432b142c462"},
		"docs/proposals/p2.md": {"proposal 2 body\n", "8981389341cee55d16a79b18881cc6d213c83957"},
		"main.go":              {"package main\n\nimport \"fmt\"\n\nfunc main() { fmt.Println(\"hi\") }\n", "721e27b2c71471547a37ce95c93c9c78bbec5847"},
		"nonl.txt":             {"still-no-newline-but-longer", "b84c429bc89bb94d68814b9115b79f4b8f4dd2d6"},
		"sql_ok.txt":           {"UPDATE t SET x=1;\n", "4f7dfc002957ec4c91958011a21d4123ede093e8"},
		"sub/renamed.txt":      {"renamed content\n", "447368bb0c612513c7842a6b74dfe5f21dba983e"},
	}
	for _, rc := range resolved {
		if rc.Kind == KindDeleted {
			continue
		}
		w, ok := expect[rc.Path]
		if !ok {
			t.Fatalf("意外变更路径 %s", rc.Path)
		}
		if string(rc.Content) != w.content {
			t.Fatalf("路径 %s 应用结果不精确:\n got %q\nwant %q", rc.Path, rc.Content, w.content)
		}
		if got := BlobSHA(rc.Content); got != w.sha {
			t.Fatalf("路径 %s BlobSHA = %s, want %s（内容应用必须逐字节精确）", rc.Path, got, w.sha)
		}
	}
	// old.txt 被删除。
	deleted := false
	for _, rc := range resolved {
		if rc.Kind == KindDeleted && rc.DelPath == "old.txt" {
			deleted = true
		}
	}
	if !deleted {
		t.Fatalf("old.txt 应被删除")
	}
}

func TestCandidateTreeAndVerifyGoldens(t *testing.T) {
	changes, err := ParseUnifiedDiff(goldenDiff)
	if err != nil {
		t.Fatalf("parse: %+v", err)
	}
	base := goldenBase()
	resolved, rerr := ResolveChanges(changes, func(path string) ([]byte, error) {
		return []byte(base[path]), nil
	})
	if rerr != nil {
		t.Fatalf("resolve: %+v", rerr)
	}
	baseTree := make(TreeIndex, len(base))
	for p, c := range base {
		baseTree[p] = TreeEntry{Path: p, Mode: "100644", SHA: BlobSHA([]byte(c))}
	}
	candidate, err := BuildCandidateTree(baseTree, resolved)
	if err != nil {
		t.Fatalf("BuildCandidateTree: %+v", err)
	}
	if err := VerifyTreeDiff(baseTree, candidate, resolved); err != nil {
		t.Fatalf("VerifyTreeDiff 应通过: %+v", err)
	}
	if candidate["main.go"].Mode != "100644" || candidate["sub/renamed.txt"].Mode != "100644" {
		t.Fatalf("候选树 mode 位异常")
	}
	if _, exists := candidate["old.txt"]; exists {
		t.Fatalf("old.txt 应被删除")
	}
	if _, exists := candidate["sub/ren.txt"]; exists {
		t.Fatalf("改名源应被移除")
	}
	if candidate["evil.txt"].SHA != baseTree["evil.txt"].SHA {
		t.Fatalf("未涉及文件必须逐字节保持")
	}
}

func TestBlobSHAGoldens(t *testing.T) {
	cases := []struct {
		content string
		sha     string
	}{
		{"test content\n", "d670460b4b4aece5915caf5c68d12f560a9fe3e4"},
		{"abc", "f2ba8f84ab5c1bce84a7b441cb1959cfc7093b7f"},
		{"héllo wörld\n", "9d4a8bab579c9317dc648e018736aec79914b21a"},
		{"", "e69de29bb2d1d6434b8b29ae775ad8c2e48c5391"},
	}
	for _, c := range cases {
		if got := BlobSHA([]byte(c.content)); got != c.sha {
			t.Fatalf("BlobSHA(%q) = %s, want %s", c.content, got, c.sha)
		}
	}
}

// ---- 补丁形态负例（SEC08） ----

func rejectAt(t *testing.T, diff string, wantCode string, wantSubstr string) {
	t.Helper()
	changes, perr := ParseUnifiedDiff(diff)
	if perr != nil {
		if wantCode != "" && perr.ErrCode != wantCode {
			t.Fatalf("错误码 = %s (%s), want %s", perr.ErrCode, perr.Detail, wantCode)
		}
		if wantSubstr != "" && !strings.Contains(perr.Detail, wantSubstr) {
			t.Fatalf("详情 %q 缺少子串 %q", perr.Detail, wantSubstr)
		}
		return
	}
	if serr := CheckPatchShape(changes); serr != nil {
		if wantCode != "" && serr.ErrCode != wantCode {
			t.Fatalf("错误码 = %s (%s), want %s", serr.ErrCode, serr.Detail, wantCode)
		}
		if wantSubstr != "" && !strings.Contains(serr.Detail, wantSubstr) {
			t.Fatalf("详情 %q 缺少子串 %q", serr.Detail, wantSubstr)
		}
		return
	}
	t.Fatalf("补丁 %q 应被拒绝：解析与形态校验均通过（changes=%+v）", diff, changes)
}

const symlinkDiff = `diff --git a/mylink b/mylink
new file mode 120000
index 0000000..4cbb553
--- /dev/null
+++ b/mylink
@@ -0,0 +1 @@
+target.txt
\ No newline at end of file
`

const gitlinkDiff = `diff --git a/vendor/sub b/vendor/sub
new file mode 160000
index 0000000..4cbb553
--- /dev/null
+++ b/vendor/sub
@@ -0,0 +1 @@
+0000000000000000000000000000000000000001
`

const execBitDiff = `diff --git a/run.sh b/run.sh
old mode 100644
new mode 100755
index 5f41f1e..5f41f1e 100644
--- a/run.sh
+++ b/run.sh
@@ -1 +1 @@
-old body
+new body
`

const diffBinarySection = "diff --git a/x b/x\nBinary files a/x and b/x differ\n"

const diffTraversal = "diff --git \"a/../x\" \"b/../x\"\nnew file mode 100644\n--- /dev/null\n+++ b/../x\n@@ -0,0 +1 @@\n+bad\n"

func TestPatchShapeNegatives(t *testing.T) {
	rejectAt(t, symlinkDiff, ErrCodePatchInvalid, "120000")
	rejectAt(t, gitlinkDiff, ErrCodePatchInvalid, "160000")
	rejectAt(t, execBitDiff, ErrCodePatchInvalid, "100755")
	rejectAt(t, "diff --git a/x b/x\nindex 111..222 100755\n--- a/x\n+++ b/x\n@@ -1 +1 @@\n-a\n+b\n",
		ErrCodePatchInvalid, "100755")
	rejectAt(t, "Binary files a/logo.png and b/logo.png differ", ErrCodeRequestInvalid, "diff --git")
	rejectAt(t, diffBinarySection, ErrCodePatchInvalid, "二进制")
	rejectAt(t, diffTraversal, ErrCodePatchInvalid, "..")
	// 新增文件内容为非法 UTF-8 字节：在内容落实（ResolveChanges）阶段拒绝。
	{
		diff := "diff --git a/x b/x\nnew file mode 100644\n--- /dev/null\n+++ b/x\n@@ -0,0 +1 @@\n+" + "\xff\xfe" + "\n"
		changes, perr := ParseUnifiedDiff(diff)
		if perr != nil {
			t.Fatalf("解析前置失败: %+v", perr)
		}
		if _, rerr := ResolveChanges(changes, func(string) ([]byte, error) { return nil, nil }); rerr == nil || rerr.ErrCode != ErrCodePatchInvalid {
			t.Fatalf("非 UTF-8 内容必须被拒绝: %+v", rerr)
		}
	}
	rejectAt(t, "", ErrCodeRequestInvalid, "为空")
	rejectAt(t, "not a diff at all", ErrCodeRequestInvalid, "diff --git")
	rejectAt(t, "diff --git a/x b/x\ncopy from x\ncopy to y\n", ErrCodePatchInvalid, "copy")
	// 纯插入无上下文 hunk（位置歧义，SEC08 负例）。
	rejectAt(t, "diff --git a/f.txt b/f.txt\n--- a/f.txt\n+++ b/f.txt\n@@ -2,0 +3 @@\n+NEW0\n",
		ErrCodeRequestInvalid, "纯插入")
	// 无 hunk 的 modified 分节。
	rejectAt(t, "diff --git a/x b/x\n--- a/x\n+++ b/x\n", ErrCodeRequestInvalid, "hunk")
	// ---/+++ 路径不一致但未声明 rename。
	rejectAt(t, "diff --git a/x b/y\n--- a/x\n+++ b/y\n@@ -1 +1 @@\n-a\n+b\n",
		ErrCodeRequestInvalid, "rename")
}

func TestApplyRejectsMismatchedContent(t *testing.T) {
	base := []byte("alpha\nbeta\ngamma\n")
	// '-' 删除行与基准内容不匹配 → 拒绝。
	changes, _ := ParseUnifiedDiff("diff --git a/f b/f\n--- a/f\n+++ b/f\n@@ -1,3 +1,3 @@\n alpha\n-WRONG\n+replacement\n gamma\n")
	if changes == nil {
		t.Fatalf("解析失败于前置步骤")
	}
	_, err := ResolveChanges(changes, func(string) ([]byte, error) { return base, nil })
	if err == nil || err.ErrCode != ErrCodeRequestInvalid {
		t.Fatalf("上下文不匹配必须被拒: %+v", err)
	}
	// hunk 乱序。
	_, aerr := ApplyHunks(base, []Hunk{
		{OldStart: 3, OldCount: 1, NewStart: 3, NewCount: 1, Lines: []HunkLine{{Op: '-', Text: "gamma"}}},
		{OldStart: 1, OldCount: 1, NewStart: 1, NewCount: 1, Lines: []HunkLine{{Op: '-', Text: "alpha"}}},
	})
	if aerr == nil {
		t.Fatalf("乱序 hunk 必须被拒")
	}
	// 中间行出现缺换行。
	_, aerr = ApplyHunks(base, []Hunk{
		{OldStart: 1, OldCount: 2, NewStart: 1, NewCount: 3, Lines: []HunkLine{
			{Op: ' ', Text: "alpha"},
			{Op: '-', Text: "beta"},
			{Op: '+', Text: "beta", NewNoNL: true},
			{Op: '+', Text: "extra"},
		}},
	})
	if aerr == nil {
		t.Fatalf("非末行无换行必须被拒")
	}
}

func TestQuotedPathWithSpace(t *testing.T) {
	diff := "diff --git \"a/with space.txt\" \"b/with space.txt\"\nnew file mode 100644\nindex 0000000..49b24fb\n--- /dev/null\n+++ b/with space.txt\t\n@@ -0,0 +1 @@\n+feep2 content\n"
	changes, err := ParseUnifiedDiff(diff)
	if err != nil {
		t.Fatalf("带引号路径解析失败: %+v", err)
	}
	if changes[0].NewPath != "with space.txt" {
		t.Fatalf("路径解析 = %q, want with space.txt", changes[0].NewPath)
	}
	if got := BlobSHA(changes[0].NewContent); got != "49b24fb82852d1e07d27782c93cd352919d2791f" {
		t.Fatalf("内容装配错误: %s", got)
	}
}

func TestRenameWithModificationGolden(t *testing.T) {
	diff := `diff --git a/multi.txt b/multi-renamed.txt
similarity index 66%
rename from multi.txt
rename to multi-renamed.txt
index de98044..7be73ce 100644
--- a/multi.txt
+++ b/multi-renamed.txt
@@ -1,3 +1,3 @@
 a
-b
+B
 c
`
	changes, err := ParseUnifiedDiff(diff)
	if err != nil || len(changes) != 1 || changes[0].Kind != KindRenamed {
		t.Fatalf("改名解析失败: %+v changes=%+v", err, changes)
	}
	resolved, rerr := ResolveChanges(changes, func(string) ([]byte, error) { return []byte("a\nb\nc\n"), nil })
	if rerr != nil {
		t.Fatalf("resolve: %+v", rerr)
	}
	if string(resolved[0].Content) != "a\nB\nc\n" || resolved[0].DelPath != "multi.txt" || resolved[0].Path != "multi-renamed.txt" {
		t.Fatalf("改名应用结果错误: %+v", resolved[0])
	}
}

// ---- 受保护控制路径（SEC03） ----

func TestProtectedPaths(t *testing.T) {
	blocked := []string{
		".github/workflows/ci.yaml",
		".github/CODEOWNERS",
		"CODEOWNERS",
		"docs/CODEOWNERS",
		"policies/base.yaml",
		"tests/smoke/http_test.go",
		"tests/smoke/sub/x.go",
		".gitleaks.toml",
		".gitleaks-signature.json",
		"factor/.gitleaks.toml",
		".trivyignore",
		"cfg/.trivyignore",
	}
	for _, p := range blocked {
		if hit, rule := IsProtectedPath(p); !hit {
			t.Fatalf("受保护路径 %s 必须被命中", p)
		} else if rule == "" {
			t.Fatalf("规则名缺失")
		}
	}
	allowed := []string{
		"main.go", "docs/proposals/p1.md", ".githubrc", "test/smoke_test.go",
		"migrations/0003_x.up.sql", "gitleaks.txt",
	}
	for _, p := range allowed {
		if hit, _ := IsProtectedPath(p); hit {
			t.Fatalf("普通路径 %s 不应命中受保护规则", p)
		}
	}
}

func TestCheckProtectedPathsCatchesAllKinds(t *testing.T) {
	// 增、改、删、改名前后的受保护路径都必须拦截。
	changes := []FileChange{
		{Kind: KindAdded, NewPath: "docs/proposals/ok.md"},
		{Kind: KindAdded, NewPath: ".github/workflows/ci.yaml"},
		{Kind: KindModified, OldPath: "CODEOWNERS", NewPath: "CODEOWNERS"},
		{Kind: KindDeleted, OldPath: "tests/smoke/a_test.go"},
		{Kind: KindRenamed, OldPath: "main.go", NewPath: "policies/new.go"},
	}
	err := CheckProtectedPaths(changes)
	if err == nil || err.ErrCode != ErrCodeProtectedPath {
		t.Fatalf("受保护路径必须荣获 ERR_POLICY_PROTECTED_PATH: %+v", err)
	}
	if err := CheckProtectedPaths(changes[:1]); err != nil {
		t.Fatalf("docs/proposals 建议路径不应被拦截: %+v", err)
	}
}

// ---- 数据库迁移追加只读校验（SEC03/DATA02） ----

func migrationBase() TreeIndex {
	return TreeIndex{
		"migrations/0001_init.up.sql":      {Path: "migrations/0001_init.up.sql", Mode: "100644", SHA: strings.Repeat("a", 40)},
		"migrations/0002_add_tasks.up.sql": {Path: "migrations/0002_add_tasks.up.sql", Mode: "100644", SHA: strings.Repeat("b", 40)},
		"docs/proposals/p1.md":             {Path: "docs/proposals/p1.md", Mode: "100644", SHA: strings.Repeat("c", 40)},
	}
}

func addedChange(t *testing.T, path, content string) ResolvedChange {
	t.Helper()
	rc := ResolvedChange{Kind: KindAdded, Path: path, Content: []byte(content)}
	if err := CheckTextContent(rc.Content); err != nil {
		t.Fatalf("内容非法: %+v", err)
	}
	return rc
}

func TestMigrationAppendOnly(t *testing.T) {
	base := migrationBase()
	mustBlock := func(name string, changes ...ResolvedChange) {
		t.Helper()
		err := CheckMigrations(base, changes)
		if err == nil || err.ErrCode != ErrCodeProtectedPath {
			t.Fatalf("%s 必须被 ERR_POLICY_PROTECTED_PATH 阻断: %+v", name, err)
		}
	}
	mustBlock("修改历史迁移", ResolvedChange{Kind: KindModified, Path: "migrations/0001_init.up.sql", Content: []byte("-- hijack\n")})
	mustBlock("删除历史迁移", ResolvedChange{Kind: KindDeleted, DelPath: "migrations/0001_init.up.sql"})
	mustBlock("重命名历史迁移", ResolvedChange{Kind: KindRenamed, DelPath: "migrations/0001_init.up.sql", Path: "migrations/0100_x.up.sql", Content: []byte("SELECT 1;\n")})
	mustBlock("重复版本", addedChange(t, "migrations/0002_dup.up.sql", "SELECT 1;\n"))
	mustBlock("版本跳跃", addedChange(t, "migrations/0004_add_c.up.sql", "SELECT 1;\n"))
	mustBlock("命名不合", addedChange(t, "migrations/up.sql", "SELECT 1;\n"))
	mustBlock("命名不合-大写", addedChange(t, "migrations/0003_FOO.up.sql", "SELECT 1;\n"))
	mustBlock("命名不合-连字符", addedChange(t, "migrations/0003-foo.up.sql", "SELECT 1;\n"))
	mustBlock("嵌套目录", addedChange(t, "migrations/sub/0003_a.up.sql", "SELECT 1;\n"))

	// 两份连续新增（0003、0004）合法。
	if err := CheckMigrations(base, []ResolvedChange{
		addedChange(t, "migrations/0003_add_col.up.sql", "ALTER TABLE t ADD COLUMN c int;\n"),
		addedChange(t, "migrations/0004_add_idx.up.sql", "CREATE INDEX ix_t_c ON t (c);\n"),
	}); err != nil {
		t.Fatalf("连续迁移被误拦: %+v", err)
	}
	// 不触碰 migrations/ 的变更不校验 SQL。
	if err := CheckMigrations(base, []ResolvedChange{addedChange(t, "docs/proposals/p2.md", "DROP TABLE 只是文档示例\n")}); err != nil {
		t.Fatalf("docs 变更不应触发迁移校验: %+v", err)
	}
	// 空 migrations/ 基准首个版本。
	if err := CheckMigrations(TreeIndex{}, []ResolvedChange{addedChange(t, "migrations/0001_init.up.sql", "SELECT 1;\n")}); err != nil {
		t.Fatalf("空基准首版被误拦: %+v", err)
	}
	if err := CheckMigrations(TreeIndex{}, []ResolvedChange{addedChange(t, "migrations/0002_init.up.sql", "SELECT 1;\n")}); err == nil {
		t.Fatalf("空基准版本 2 应被拦（须从 0001 起）")
	}
}

func TestMigrationSQLLint(t *testing.T) {
	base := migrationBase()
	block := func(sql string) {
		t.Helper()
		err := CheckMigrations(base, []ResolvedChange{addedChange(t, "migrations/0003_add_c.up.sql", sql)})
		if err == nil || err.ErrCode != ErrCodeProtectedPath {
			t.Fatalf("SQL 必须被阻断: %q err=%+v", sql, err)
		}
	}
	pass := func(sql string) {
		t.Helper()
		if err := CheckMigrations(base, []ResolvedChange{addedChange(t, "migrations/0003_add_c.up.sql", sql)}); err != nil {
			t.Fatalf("合法迁移被误拦: %q err=%+v", sql, err)
		}
	}

	block("DROP TABLE t;")
	block("drop table if exists t;")
	block("ALTER TABLE t DROP COLUMN c;")
	block("ALTER TABLE t DROP c;")
	block(`ALTER TABLE IF EXISTS ONLY "public"."t" ADD COLUMN opt int, DROP c;`)
	block("DROP INDEX ix_c;")
	block("DROP SCHEMA public CASCADE;")
	block("alter table t drop constraint pk_t;")
	block("TRUNCATE t;")
	block("TRUNCATE TABLE t;")
	block("ALTER TABLE t RENAME TO t2;")
	block("ALTER TABLE t RENAME COLUMN a TO b;")
	block("ALTER TABLE t ALTER COLUMN c TYPE bigint;")
	block("ALTER TABLE t ALTER COLUMN c SET DATA TYPE bigint USING c::bigint;")
	block("ALTER TABLE t ALTER COLUMN c TYPE text;")
	block("ALTER TABLE t ADD COLUMN c int NOT NULL;")
	block("ALTER TABLE t ADD COLUMN c numeric(10,2) NOT NULL;")
	block("ALTER TABLE t ADD COLUMN (a int, b int NOT NULL);")
	block("ALTER TABLE t\n  -- 注释: 追加列\n  ADD COLUMN c int NOT NULL;")
	block("/* 块注释里藏 DROP */\nALTER TABLE t ADD COLUMN c int NOT NULL;")
	block("ALTER TABLE \"my table\" RENAME TO t2;")

	pass("ALTER TABLE t ADD COLUMN c int;")
	pass("ALTER TABLE t ADD COLUMN c int NOT NULL DEFAULT 0;")
	pass("ALTER TABLE t ADD COLUMN c varchar(64) NOT NULL DEFAULT 'x';")
	pass("ALTER TABLE t ADD COLUMN (a int, b int NOT NULL DEFAULT 1);")
	pass("CREATE TABLE t (id int NOT NULL);") // 表内列定义不受 ADD COLUMN 规则约束
	pass("CREATE INDEX ix ON t (c);")
	pass("ALTER TABLE t ADD COLUMN c int;\nALTER TABLE t ALTER COLUMN c SET NOT NULL;") // 先补默认后置非空的 expand 模式
	pass("-- DROP TABLE 只是注释\nSELECT 1;")
	pass("INSERT INTO docs VALUES ('how to DROP TABLE safely');")
	pass(`ALTER TABLE "t" ADD COLUMN note text DEFAULT 'DROP COLUMN c';`)
	pass("SELECT 'NOT NULL' AS demo;")
	pass("CREATE TABLE r (note $$x$$, v int NOT NULL);")
}

// ---- Tree 二次复验负例 ----

func TestVerifyTreeDiffNegatives(t *testing.T) {
	base := TreeIndex{
		"a.txt": {Path: "a.txt", Mode: "100644", SHA: strings.Repeat("1", 40)},
		"b.txt": {Path: "b.txt", Mode: "100644", SHA: strings.Repeat("2", 40)},
	}
	mk := func(p, sha, mode string) TreeEntry { return TreeEntry{Path: p, SHA: sha, Mode: mode} }

	// 例 1：补丁声明改 a.txt，但候选树被植入 b.txt 的额外改动。
	cand := TreeIndex{"a.txt": mk("a.txt", strings.Repeat("3", 40), "100644"), "b.txt": mk("b.txt", strings.Repeat("9", 40), "100644")}
	changes := []ResolvedChange{{Kind: KindModified, Path: "a.txt", Content: []byte("new")}}
	if err := VerifyTreeDiff(base, cand, changes); err == nil || err.ErrCode != ErrCodePatchInvalid {
		t.Fatalf("补丁外变更必须被复验拒绝: %+v", err)
	}
	// 例 2：候选树 mode 位漂移为 100755。
	cand2 := TreeIndex{"a.txt": mk("a.txt", strings.Repeat("3", 40), "100755"), "b.txt": base["b.txt"]}
	changes2 := []ResolvedChange{{Kind: KindModified, Path: "a.txt", Content: []byte("new")}}
	if err := VerifyTreeDiff(base, cand2, changes2); err == nil || !strings.Contains(err.Detail, "100755") {
		t.Fatalf("mode 位漂移必须被拒绝: %+v", err)
	}
	// 例 3：声明删除 b.txt 但候选树仍保留。
	cand3 := TreeIndex{"a.txt": base["a.txt"], "b.txt": base["b.txt"]}
	if err := VerifyTreeDiff(base, cand3, []ResolvedChange{{Kind: KindDeleted, DelPath: "b.txt"}}); err == nil {
		t.Fatalf("未删除路径必须被拒绝")
	}
	// 例 4：候选拥有补丁外新增路径。
	cand4 := TreeIndex{"a.txt": base["a.txt"], "b.txt": base["b.txt"], "new.txt": mk("new.txt", strings.Repeat("4", 40), "100644")}
	if err := VerifyTreeDiff(base, cand4, nil); err == nil {
		t.Fatalf("补丁外新增必须被拒绝")
	}
	// 干净场景通过。
	if err := VerifyTreeDiff(base, TreeIndex{"a.txt": base["a.txt"], "b.txt": base["b.txt"]}, nil); err != nil {
		t.Fatalf("无差异场景不应报错: %+v", err)
	}
}

func TestBuildCandidateTreeConsistency(t *testing.T) {
	base := TreeIndex{"x.txt": {Path: "x.txt", Mode: "100644", SHA: strings.Repeat("1", 40)}}
	// Added 撞已存在。
	if _, err := BuildCandidateTree(base, []ResolvedChange{{Kind: KindAdded, Path: "x.txt", Content: []byte("a")}}); err == nil {
		t.Fatalf("新增撞已存在路径必须拒绝")
	}
	// Modified 未命中基准。
	if _, err := BuildCandidateTree(base, []ResolvedChange{{Kind: KindModified, Path: "ghost.txt", Content: []byte("a")}}); err == nil {
		t.Fatalf("修改不存在的路径必须拒绝")
	}
	// Deleted 未命中基准。
	if _, err := BuildCandidateTree(base, []ResolvedChange{{Kind: KindDeleted, DelPath: "ghost.txt"}}); err == nil {
		t.Fatalf("删除不存在的路径必须拒绝")
	}
	// Renamed 目标已存在。
	if _, err := BuildCandidateTree(base, []ResolvedChange{{Kind: KindRenamed, DelPath: "x.txt", Path: "x.txt", Content: []byte("a")}}); err == nil {
		t.Fatalf("改名撞已存在路径必须拒绝")
	}
}

func TestTextContentAndReadPath(t *testing.T) {
	if err := CheckTextContent([]byte{0xff, 0xfe}); err == nil {
		t.Fatalf("非法 UTF-8 必须拒绝")
	}
	if err := CheckTextContent([]byte("a\x00b")); err == nil {
		t.Fatalf("NUL 必须拒绝")
	}
	if err := CheckTextContent([]byte("普通文本\n")); err != nil {
		t.Fatalf("普通文本不应拒绝: %+v", err)
	}
	if err := CheckRepoReadPath("../etc/passwd"); err == nil || err.ErrCode != ErrCodeRequestInvalid {
		t.Fatalf("repo.read 越界必须拒绝: %+v", err)
	}
	if err := CheckRepoReadPath("/abs"); err == nil {
		t.Fatalf("repo.read 绝对路径必须拒绝")
	}
	if err := CheckRepoReadPath("./ok"); err == nil {
		t.Fatalf("repo.read 当前目录组件必须拒绝")
	}
	if err := CheckRepoReadPath("docs/readme.md"); err != nil {
		t.Fatalf("repo.read 普通路径: %+v", err)
	}
	if err := CheckRepoReadPath(""); err != nil {
		t.Fatalf("根目录列举（空串）应允许: %+v", err)
	}
}

func TestDiffSummary(t *testing.T) {
	base := TreeIndex{"a": {Path: "a", Mode: "100644", SHA: "1"}, "b": {Path: "b", Mode: "100644", SHA: "2"}}
	cand := TreeIndex{"a": {Path: "a", Mode: "100644", SHA: "9"}}
	s := DiffSummary(base, cand)
	if !strings.Contains(s, "a") || !strings.Contains(s, "b") {
		t.Fatalf("摘要应包含变更路径: %q", s)
	}
}
