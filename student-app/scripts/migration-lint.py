#!/usr/bin/env python3
"""migration-lint.py — SQL 追加性与 Expand-Only 静态门禁。

student-app 仓 PR CI（pr-checks）的强阻断件，与控制面 scripts/migration-lint.py
共享同一套规则契约（scripts/AGENTS.md §三.3）：

  1. 历史不可变：基准分支已存在的任何 *.up.sql 被删除、重命名或字节变更 -> 阻断；
  2. 序号连续：新增文件必须匹配 ^\\d{4}_[a-z0-9_]+\\.up\\.sql$，且版本号
     紧接基准最高版本逐个 +1 递增；
  3. 破坏性 SQL 拦截（状态机先剥 -- 行注释与 /* .. */ 块注释并折叠空白）：
       DROP 语句与 ALTER TABLE 的 DROP 子动作（COLUMN 可省略）
       TRUNCATE
       ALTER TABLE <t> RENAME
       ALTER [TABLE <t>] ALTER COLUMN <c> [SET DATA] TYPE
       ALTER TABLE ... ADD COLUMN <c> ... NOT NULL ... 无 DEFAULT      （危险非空）
       任何非 .up.sql 的 .sql 文件（expand-only 仓库不存在回滚语言）

用法：
  migration-lint.py --baseline BASELINE_MIGRATIONS_DIR --candidate CANDIDATE_MIGRATIONS_DIR

退出码：0 = 合规；1 = 存在违例（结构化逐条输出）；2 = 参数/IO 错误。
纯标准库、确定性执行，不联网、不读取秘密。
"""

from __future__ import annotations

import argparse
import re
import sys
from dataclasses import dataclass
from pathlib import Path

NAME_RE = re.compile(r"^(\d{4})_([a-z0-9_]+)\.up\.sql$")
VERSION_NONE = 0

# —— 破坏性语句规则（对屏蔽注释、字面量后的单条语句匹配） ——

IDENTIFIER = r"(?:U& X(?: UESCAPE '')?|[^ .;,()*]+)"
RELATION = rf"{IDENTIFIER}(?: *\. *{IDENTIFIER})*"
ALTER_TABLE_HEAD_RE = re.compile(
    rf"^ALTER TABLE (?:IF EXISTS )?(?:ONLY )?(?:{RELATION}(?: *\* *| +)|\( *{RELATION} *\) *(?:\* *)?)",
    re.I,
)
DROP_ACTION_RE = re.compile(r"^DROP(?: |$)", re.I)
DOLLAR_TAG_RE = re.compile(r"\$([A-Za-z_][A-Za-z0-9_]*)?\$")
DESTRUCTIVE_RULES: list[tuple[str, re.Pattern[str]]] = [
    ("ERR_SQL_TRUNCATE", re.compile(r"\bTRUNCATE\b", re.I)),
    ("ERR_SQL_TABLE_RENAME", re.compile(r"\bALTER\s+TABLE\s+\S+\s+RENAME\b", re.I)),
    (
        "ERR_SQL_COLUMN_TYPE_CHANGE",
        re.compile(r"\bALTER\s+(TABLE\s+\S+\s+)?ALTER\s+COLUMN\s+\S+\s+(SET\s+DATA\s+)?TYPE\b", re.I),
    ),
]

RULE_ADD_COLUMN = re.compile(r"\bALTER\s+TABLE\s+(\S+)\s+ADD\s+COLUMN\s+(\S+)\s+([^;]*)", re.I)
RULE_NOT_NULL = re.compile(r"\bNOT\s+NULL\b", re.I)
RULE_DEFAULT = re.compile(r"\bDEFAULT\b", re.I)


@dataclass
class Violation:
    file: str
    rule: str
    detail: str


def fail(*msgs: str) -> int:
    for m in msgs:
        print(f"MIGRATION_LINT: {m}", file=sys.stderr)
    return 1


def list_migration_files(d: Path) -> dict[str, bytes]:
    """以"文件名 -> 内容字节"展开 migrations 目录；目录内任何非 .up.sql 的 .sql 均拒止。"""
    out: dict[str, bytes] = {}
    if not d.is_dir():
        raise SystemExit(f"migration-lint.py: directory not found: {d}")
    for p in sorted(d.iterdir()):
        if not p.is_file():
            continue
        name = p.name
        if not name.endswith(".sql"):
            continue
        if not name.endswith(".up.sql"):
            raise SystemExit(f"migration-lint.py: expand-only violation: 只有 *.up.sql 允许存在于 {d}（发现 {name}）")
        out[name] = p.read_bytes()
    return out


def statements_of(sql: str) -> list[str]:
    """屏蔽 PostgreSQL 注释、字符串和带引号标识符后，按分号切分。"""
    out: list[str] = []
    i, n = 0, len(sql)
    while i < n:
        c = sql[i]
        if sql.startswith("--", i):
            end = sql.find("\n", i + 2)
            i = n if end < 0 else end
            out.append(" ")
            continue
        if sql.startswith("/*", i):
            i += 2
            depth = 1
            while i < n and depth:
                if sql.startswith("/*", i):
                    depth += 1
                    i += 2
                elif sql.startswith("*/", i):
                    depth -= 1
                    i += 2
                else:
                    i += 1
            if depth:
                raise ValueError("unterminated block comment")
            out.append(" ")
            continue
        if c in ("'", '"'):
            escaped = c == "'" and i > 0 and sql[i - 1] in "eE" and (
                i < 2 or not (sql[i - 2].isalnum() or sql[i - 2] in "_$")
            )
            i += 1
            while i < n:
                if escaped and sql[i] == "\\":
                    i += 2
                elif sql[i:i + 2] == c * 2:
                    i += 2
                elif sql[i] == c:
                    i += 1
                    break
                else:
                    i += 1
            else:
                raise ValueError("unterminated quoted token")
            out.append(" x " if c == '"' else "''")
            continue
        if c == "$" and (m := DOLLAR_TAG_RE.match(sql, i)):
            tag = m.group(0)
            end = sql.find(tag, m.end())
            if end < 0:
                raise ValueError("unterminated dollar-quoted string")
            i = end + len(tag)
            out.append("''")
            continue
        out.append(c)
        i += 1
    return [" ".join(p.split()) for p in "".join(out).split(";") if p.strip()]


def top_level_segments(text: str) -> list[str]:
    segments = []
    depth = start = 0
    for i, ch in enumerate(text):
        if ch == "(":
            depth += 1
        elif ch == ")":
            depth = max(0, depth - 1)
        elif ch == "," and depth == 0:
            segments.append(text[start:i].strip())
            start = i + 1
    return [*segments, text[start:].strip()]


def lint_sql(name: str, content: bytes) -> list[Violation]:
    try:
        statements = statements_of(content.decode("utf-8"))
    except ValueError:
        return [Violation(name, "ERR_SQL_LEX", "invalid UTF-8 or unterminated SQL token")]
    found: list[Violation] = []
    for stmt in statements:
        table = ALTER_TABLE_HEAD_RE.match(stmt)
        if DROP_ACTION_RE.match(stmt) or (
            table and any(DROP_ACTION_RE.match(action) for action in top_level_segments(stmt[table.end():]))
        ):
            found.append(Violation(name, "ERR_SQL_DROP", "DROP statement or ALTER TABLE DROP action"))
        for rule, pat in DESTRUCTIVE_RULES:
            m = pat.search(stmt)
            if m:
                found.append(Violation(name, rule, f"{m.group(0)!r} in: {stmt[:160]}"))
        for m in RULE_ADD_COLUMN.finditer(stmt):
            column_def = m.group(3)
            if RULE_NOT_NULL.search(column_def) and not RULE_DEFAULT.search(column_def):
                found.append(
                    Violation(
                        name,
                        "ERR_SQL_ADD_NOT_NULL_WITHOUT_DEFAULT",
                        f"ADD COLUMN {m.group(2)} 带 NOT NULL 而无 DEFAULT in: {stmt[:160]}",
                    )
                )
    return found


def max_version(files: dict[str, bytes]) -> int:
    v = VERSION_NONE
    for name in files:
        m = NAME_RE.match(name)
        if m:
            v = max(v, int(m.group(1)))
    return v


def lint_names(files: dict[str, bytes]) -> list[Violation]:
    found: list[Violation] = []
    for name in files:
        if not NAME_RE.match(name):
            found.append(Violation(name, "ERR_NAME_PATTERN", f"文件名必须匹配 ^\\d{{4}}_[a-z0-9_]+\\.up\\.sql$"))
    return found


def main(argv: list[str]) -> int:
    ap = argparse.ArgumentParser(description="SQL expand-only static gate")
    ap.add_argument("--baseline", required=True, help="基准分支 migrations 目录")
    ap.add_argument("--candidate", required=True, help="候选分支 migrations 目录")
    ap.add_argument("--skip-sql-lint", action="store_true", help="仅校验结构（命名/连续性/历史不可变）")
    args = ap.parse_args(argv)

    base = list_migration_files(Path(args.baseline))
    cand = list_migration_files(Path(args.candidate))
    violations: list[Violation] = []

    # 1) 历史不可变。
    for name, content in base.items():
        if name not in cand:
            violations.append(Violation(name, "ERR_HISTORY_REMOVED_OR_RENAMED", "基准分支已存在文件被删除或重命名"))
        elif cand[name] != content:
            violations.append(Violation(name, "ERR_HISTORY_MUTATED", "基准分支已存在文件内容被修改"))

    # 2) 命名与版本连续性：新增集合必须从 baseline_max+1 起逐个 +1。
    violations.extend(lint_names(cand))
    new = sorted(set(cand) - set(base))
    want = max_version(base) + 1
    seen: set[int] = set()
    for name in new:
        m = NAME_RE.match(name)
        if not m:
            continue  # 命名违例已记录
        v = int(m.group(1))
        if v in seen:
            violations.append(Violation(name, "ERR_VERSION_DUPLICATED", f"新增文件版本 {v:04d} 重复"))
        if v != want:
            violations.append(Violation(name, "ERR_VERSION_NOT_CONTIGUOUS", f"期待版本 {want:04d}（紧接基准最高版本连续递增），实际 {v:04d}"))
        else:
            want += 1
        seen.add(v)

    # 3) 破坏性 SQL 内容拦截。
    if not args.skip_sql_lint:
        for name in sorted(cand):
            violations.extend(lint_sql(name, cand[name]))

    if violations:
        for v in violations:
            print(f"MIGRATION_LINT: {v.file}: {v.rule}: {v.detail}", file=sys.stderr)
        print(f"MIGRATION_LINT: FAIL ({len(violations)} violation(s))", file=sys.stderr)
        return 1
    print(
        f"MIGRATION_LINT: OK (baseline={len(base)} candidate={len(cand)} "
        f"new={len(new)} baseline_max={max_version(base)} candidate_max={max_version(cand)})"
    )
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
