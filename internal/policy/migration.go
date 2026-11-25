package policy

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// 迁移文件规则（cmd/broker/AGENTS.md §三.3 + scripts/migration-lint.py）：
// migrations/** 追加只读；新增文件命名 ^\d{4}_[a-z0-9_]+\.up\.sql$ 且版本
// 紧接基准最高版本连续递增；SQL 经剥注释词法扫描后硬阻断破坏性语句。

const migrationsDir = "migrations/"

var migrationNameRe = regexp.MustCompile(`^[0-9]{4}_[a-z0-9_]+\.up\.sql$`)

// Masked SQL identifiers can be qualified, including Unicode quoted names.
const sqlIdentifier = `(?:u& x(?: uescape x)?|[^ .;,()*]+)`
const sqlRelation = sqlIdentifier + `(?: *\. *` + sqlIdentifier + `)*`

var (
	sqlAlterTableHeadRe = regexp.MustCompile(`^alter table (?:if exists )?(?:only )?(?:` + sqlRelation + `(?: *\* *| +)|\( *` + sqlRelation + ` *\) *(?:\* *)?)`)
	sqlDropActionRe     = regexp.MustCompile(`^drop(?: |$)`)
	sqlTruncateRe       = regexp.MustCompile(`\btruncate\b`)
	sqlRenameRe         = regexp.MustCompile(`\balter\s+table\s+\S+\s+rename\b`)
	sqlTypeRe           = regexp.MustCompile(`\balter\s+(?:table\s+\S+\s+)?alter\s+column\s+\S+\s+(?:set\s+data\s+)?type\b`)
	sqlAddColumnRe      = regexp.MustCompile(`\badd\s+column\b`)
	sqlNotNullRe        = regexp.MustCompile(`\bnot\s+null\b`)
	sqlDefaultRe        = regexp.MustCompile(`\bdefault\b`)
)

// migrationVersion 从 migrations/ 文件路径解析版本号（与命名规范无关的
// 文件返回 -1）。
func migrationVersion(name string) int {
	if !migrationNameRe.MatchString(name) {
		return -1
	}
	v, err := strconv.Atoi(name[0:4])
	if err != nil {
		return -1
	}
	return v
}

// CheckMigrations 对比 base_sha 基准树落实迁移追加只读校验。
//
//   - 增删改任何基准树中已存在的 migrations/** 文件 →
//     ERR_POLICY_PROTECTED_PATH（历史迁移不可变）；
//   - 新增文件必须为单层 migrations/NNNN_name.up.sql 且命名合规；
//   - 新增版本号必须自基准最高版本 +1 起连续递增；
//   - 新增内容经 SQL 静态门禁阻断破坏性语句（与 migration-lint.py 一致）。
func CheckMigrations(base map[string]TreeEntry, changes []ResolvedChange) *Error {
	baseMax := 0
	for p := range base {
		if !strings.HasPrefix(p, migrationsDir) {
			continue
		}
		if v := migrationVersion(strings.TrimPrefix(p, migrationsDir)); v > baseMax {
			baseMax = v
		}
	}
	next := baseMax + 1
	// 先处理删改（不可变校验），再按序校验新增版本连续性。
	seenNew := map[int]string{}
	for _, rc := range changes {
		touchesOld := rc.DelPath != "" && strings.HasPrefix(rc.DelPath, migrationsDir)
		if touchesOld {
			return protectedf("历史迁移 %s 严禁修改、重命名或删除（migrations/** 追加只读）", rc.DelPath)
		}
		if rc.Kind == KindModified && strings.HasPrefix(rc.Path, migrationsDir) {
			return protectedf("历史迁移 %s 严禁修改、重命名或删除（migrations/** 追加只读）", rc.Path)
		}
		if !strings.HasPrefix(rc.Path, migrationsDir) {
			continue
		}
		if rc.Kind == KindAdded {
			name := strings.TrimPrefix(rc.Path, migrationsDir)
			if strings.Contains(name, "/") {
				return protectedf("迁移文件 %s 必须直接位于 migrations/ 目录下", rc.Path)
			}
			if !migrationNameRe.MatchString(name) {
				return protectedf("迁移文件名 %q 不匹配 ^\\d{4}_[a-z0-9_]+\\.up\\.sql$", name)
			}
			v := migrationVersion(name)
			if v != next {
				return protectedf("迁移 %s 版本号必须紧接基准最高版本 %d 连续递增（期望 %04d）", name, baseMax, next)
			}
			if dup, exists := seenNew[v]; exists {
				return protectedf("迁移版本 %04d 在同一补丁中重复出现（%s 与 %s）", v, dup, name)
			}
			seenNew[v] = name
			next++
			if err := lintMigrationSQL(rc.Content); err != nil {
				return err
			}
		}
	}
	return nil
}

// lintMigrationSQL 与 scripts/migration-lint.py 一致的破坏性 SQL 静态门禁：
// 状态机剥离注释与字符串字面量、折叠空白后，硬阻断 DROP/TRUNCATE/RENAME/
// 改列类型，以及无 DEFAULT 的 ADD COLUMN ... NOT NULL。
func lintMigrationSQL(content []byte) *Error {
	collapsed, err := stripSQLComments(string(content))
	if err != nil {
		return protectedf("迁移 SQL 词法解析失败: %v", err)
	}
	low := strings.ToLower(collapsed)
	for _, stmt := range strings.Split(low, ";") {
		stmt = strings.TrimSpace(stmt)
		if sqlDropActionRe.MatchString(stmt) {
			return protectedf("迁移含 DROP 破坏性语句")
		}
		if head := sqlAlterTableHeadRe.FindStringIndex(stmt); head != nil {
			for _, action := range splitSQLSegments(stmt[head[1]:]) {
				if sqlDropActionRe.MatchString(action) {
					return protectedf("迁移含 ALTER TABLE DROP 破坏性语句")
				}
			}
		}
	}
	for _, rule := range []struct {
		re   *regexp.Regexp
		desc string
	}{
		{sqlTruncateRe, "TRUNCATE 破坏性语句"},
		{sqlRenameRe, "ALTER TABLE ... RENAME"},
		{sqlTypeRe, "改列类型"},
	} {
		if loc := rule.re.FindStringIndex(low); loc != nil {
			ctx := low[loc[0]:min(loc[1]+40, len(low))]
			return protectedf("迁移含 %s: %q", rule.desc, trim(ctx))
		}
	}
	if err := lintAddColumnNotNull(low); err != nil {
		return err
	}
	return nil
}

func trim(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 80 {
		s = s[:80]
	}
	return s
}

// lintAddColumnNotNull 阻断同一列定义内含 NOT NULL 但无 DEFAULT 的
// ADD COLUMN（兼容 scripts/migration-lint.py 规则），同时剥离
// "ADD COLUMN (a int, b text NOT NULL)" 括号列表形式。
func lintAddColumnNotNull(low string) *Error {
	for _, loc := range sqlAddColumnRe.FindAllStringIndex(low, -1) {
		seg := addColumnSegment(low[loc[0]:])
		for _, col := range splitColumnDefs(seg) {
			if sqlNotNullRe.MatchString(col) && !sqlDefaultRe.MatchString(col) {
				return protectedf("迁移含无 DEFAULT 的 ADD COLUMN ... NOT NULL: %q", trim(col))
			}
		}
	}
	return nil
}

// addColumnSegment 取自 ADD COLUMN 起至本列定义结束的文本
// （顶层逗号/分号/右括号以前）。
func addColumnSegment(rest string) string {
	depth := 0
	end := len(rest)
	for j, r := range rest {
		switch r {
		case '(':
			depth++
		case ')':
			if depth == 0 {
				end = j
			}
			depth--
		case ',', ';':
			if depth == 0 {
				end = j
			}
		}
		if end != len(rest) {
			break
		}
	}
	return rest[:end]
}

// splitColumnDefs 处理 ADD COLUMN (a int, b text) 形式：当定义体以 '('
// 开头时按顶层逗号切分内部各列。
func splitColumnDefs(seg string) []string {
	seg = strings.TrimSpace(seg)
	if strings.HasPrefix(seg, "(") {
		seg = strings.TrimPrefix(seg, "(")
		if strings.HasSuffix(seg, ")") {
			seg = strings.TrimSuffix(seg, ")")
		}
		return splitSQLSegments(seg)
	}
	return []string{seg}
}

// splitSQLSegments 按顶层逗号分割，保留函数参数和括号内的列定义。
func splitSQLSegments(text string) []string {
	var out []string
	depth, start := 0, 0
	for j, r := range text {
		switch r {
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				out = append(out, strings.TrimSpace(text[start:j]))
				start = j + 1
			}
		}
	}
	return append(out, strings.TrimSpace(text[start:]))
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// stripSQLComments SQL 词法剥离：剥离 `--` 单行注释与 `/* ... */` 块注释
// （未闭合直接报错），把单引号字符串、双引号标识符与 $tag$ 美元引用
// 整体替换为标识符占位符 "x"（内容不参与关键词匹配，且不破坏
// ALTER TABLE <标识符> 的规则结构），并把空白游程折叠为单个空格。
// 关键字不做大小写折叠（调用方再 ToLower）。
func stripSQLComments(sql string) (string, error) {
	var b strings.Builder
	i := 0
	n := len(sql)
	pendingSpace := false
	flushSpace := func() {
		if pendingSpace && b.Len() > 0 {
			b.WriteByte(' ')
		}
		pendingSpace = false
	}
	writeByte := func(c byte) {
		flushSpace()
		b.WriteByte(c)
	}
	for i < n {
		c := sql[i]
		switch {
		case c == '-' && i+1 < n && sql[i+1] == '-':
			// 行注释：至行尾（换行本身随后作为空白处理）。
			for i < n && sql[i] != '\n' {
				i++
			}
			pendingSpace = true
		case c == '/' && i+1 < n && sql[i+1] == '*':
			i += 2
			depth := 1
			for i+1 < n && depth > 0 {
				switch sql[i : i+2] {
				case "/*":
					depth++
					i += 2
				case "*/":
					depth--
					i += 2
				default:
					i++
				}
			}
			if depth != 0 {
				return "", fmt.Errorf("块注释未闭合")
			}
			pendingSpace = true
		case c == '\'' || c == '"':
			quote := c
			j := i + 1
			for j < n {
				if sql[j] == quote {
					if j+1 < n && sql[j+1] == quote {
						j += 2 // 引号转义。
						continue
					}
					break
				}
				j++
			}
			if j >= n {
				return "", fmt.Errorf("字符串字面量未闭合")
			}
			i = j + 1
			pendingSpace = true
			writeByte('x')
			pendingSpace = true
		case c == '$':
			end, ok := matchDollarQuote(sql, i)
			if !ok {
				// 非美元引用：按普通字节处理（如占位符 $1）。
				writeByte(c)
				i++
				continue
			}
			i = end
			writeByte('x')
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v':
			pendingSpace = true
			i++
		default:
			writeByte(c)
			i++
		}
	}
	return b.String(), nil
}

// matchDollarQuote 判断 sql[i:] 是否构成 $tag$...$tag$ 美元引用；
// 成功时返回右定界符之后的位置。
func matchDollarQuote(sql string, i int) (int, bool) {
	n := len(sql)
	j := i + 1
	for j < n && (sql[j] == '_' || (sql[j] >= 'a' && sql[j] <= 'z') || (sql[j] >= 'A' && sql[j] <= 'Z') || (sql[j] >= '0' && sql[j] <= '9')) {
		j++
	}
	if j >= n || sql[j] != '$' {
		return 0, false
	}
	tag := sql[i : j+1] // 形如 $tag$ 或 $$
	idx := strings.Index(sql[j+1:], tag)
	if idx < 0 {
		return 0, false
	}
	return j + 1 + idx + len(tag), true
}
