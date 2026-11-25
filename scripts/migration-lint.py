#!/usr/bin/env python3
"""student-app 数据库迁移静态门禁：追加性与 Expand-Only 检查器。

用法
----
    migration-lint.py --base <基准分支 migrations 目录> --head <候选分支 migrations 目录>
    migration-lint.py --self-test          # 内置正负例夹具全量回归（供 make self-check）

退出码
------
    0   合规（历史未改、命名与序号连续、无破坏性 SQL）
    1   存在违例：向 stdout 输出结构化违例定位 JSON（rule/file/line/detail/snippet）
    2   输入或环境错误（目录不存在、不可读等）

实现说明
--------
仅依赖 Python 标准库，纯确定性逻辑。SQL 词法状态机逐字符剥离 `--` 行注释
（含嵌套 `/* ... */` 块注释）、`'...'`（`''` 转义与 `E'...'` 反斜杠转义）、
`"..."` 标识符与 `$tag$ ... $tag$` 美元引用后折叠空白，再按语句逐条套用破坏性
拦截规则，违例精确定位到原始文件行号。规则集与 `cmd/broker` 内存 Git Tree
校验器保持一致：

  1. history_immutable   基准分支已存在 .up.sql 被删除/重命名/字节内容改变
  2. naming              新文件必须匹配 ^\\d{4}_[a-z0-9_]+\\.up\\.sql$
  3. sequence            新版本号必须自基准最高版本起连续递增、无重复
  4. drop / truncate / rename / alter_column_type   破坏性语句硬阻断
  5. add_column_not_null 同一列定义内 ADD COLUMN + NOT NULL 且无 DEFAULT
"""

from __future__ import annotations

import json
import re
import sys
import tempfile
from dataclasses import dataclass
from pathlib import Path
from typing import Dict, List, Optional, Set, Tuple

MIGRATION_NAME_RE = re.compile(r"^\d{4}_[a-z0-9_]+\.up\.sql$")
MIGRATION_VERSION_RE = re.compile(r"^(\d{4})_")

IDENTIFIER = r"(?:U& X(?: UESCAPE '')?|[^ .;,()*]+)"
RELATION = rf"{IDENTIFIER}(?: *\. *{IDENTIFIER})*"
ALTER_TABLE_HEAD_RE = re.compile(
    rf"^ALTER TABLE (?:IF EXISTS )?(?:ONLY )?(?:{RELATION}(?: *\* *| +)|\( *{RELATION} *\) *(?:\* *)?)",
    re.IGNORECASE,
)
DROP_ACTION_RE = re.compile(r"^DROP(?: |$)", re.IGNORECASE)
TRUNCATE_RE = re.compile(r"\bTRUNCATE\b", re.IGNORECASE)
RENAME_RE = re.compile(r"\bALTER\s+TABLE\s+\S+\s+RENAME\b", re.IGNORECASE)
ALTER_COLUMN_TYPE_RE = re.compile(
    r"\bALTER\s+(?:TABLE\s+\S+\s+)?ALTER\s+COLUMN\s+\S+\s+(?:SET\s+DATA\s+)?TYPE\b",
    re.IGNORECASE,
)
ADD_COLUMN_RE = re.compile(r"\bADD\s+COLUMN\b", re.IGNORECASE)
NOT_NULL_RE = re.compile(r"\bNOT\s+NULL\b", re.IGNORECASE)
DEFAULT_RE = re.compile(r"\bDEFAULT\b", re.IGNORECASE)
DOLLAR_TAG_RE = re.compile(r"\$([A-Za-z_][A-Za-z0-9_]*)?\$")


@dataclass
class Stmt:
    """一条被剥离注释/字符串并折叠空白后的 SQL 语句。"""

    text: str
    start_line: int  # 原始文件中的 1 基行号


def _is_ident_char(ch: str) -> bool:
    return ch.isalnum() or ch in ("_", "$")


def lex_sql(text: str) -> Tuple[List[Stmt], List[str]]:
    """SQL 词法状态机：剥离注释与字符串字面量，折叠空白并切分语句。

    返回 (语句列表, 词法错误列表)。字符串字面量替换为占位 ``''``，
    保证 `DROP TABLE` 出现在字面量中不会被误报。
    """
    stmts: List[Stmt] = []
    problems: List[str] = []
    n = len(text)
    i = 0
    line = 1
    start_line: Optional[int] = None
    buf: List[str] = []

    def push(ch: str) -> None:
        nonlocal start_line
        if ch.isspace() or ch == " ":
            if buf and buf[-1] != " ":
                buf.append(" ")
            return
        if start_line is None:
            start_line = line
        buf.append(ch)

    def flush() -> None:
        nonlocal start_line
        s = "".join(buf).strip()
        if s:
            stmts.append(Stmt(text=s, start_line=start_line if start_line is not None else line))
        del buf[:]
        start_line = None

    while i < n:
        ch = text[i]
        nxt = text[i + 1] if i + 1 < n else ""

        if ch == "\n":
            line += 1
            i += 1
            push(" ")
            continue

        # 单行注释 -- 至行尾
        if ch == "-" and nxt == "-":
            while i < n and text[i] != "\n":
                i += 1
            continue

        # 嵌套块注释 /* ... */
        if ch == "/" and nxt == "*":
            depth = 1
            i += 2
            while i < n and depth > 0:
                if text.startswith("/*", i):
                    depth += 1
                    i += 2
                elif text.startswith("*/", i):
                    depth -= 1
                    i += 2
                else:
                    if text[i] == "\n":
                        line += 1
                    i += 1
            if depth > 0:
                problems.append("unterminated block comment")
            push(" ")
            continue

        # 双引号标识符
        if ch == '"':
            j = i + 1
            while j < n:
                if text[j] == '"' and j + 1 < n and text[j + 1] == '"':
                    j += 2
                    continue
                if text[j] == '"':
                    break
                j += 1
            if j >= n:
                problems.append("unterminated quoted identifier")
                break
            i = j + 1
            push(" ")
            push("x")
            push(" ")
            continue

        # 单引号字符串（含 '' 转义与 E'...' 反斜杠转义）
        if ch == "'":
            escaped = False
            if (
                i > 0
                and text[i - 1] in "eE"
                and (i - 1 == 0 or not _is_ident_char(text[i - 2]))
            ):
                escaped = True
            j = i + 1
            while j < n:
                if escaped and text[j] == "\\":
                    j += 2
                    continue
                if text[j] == "'" and j + 1 < n and text[j + 1] == "'":
                    j += 2
                    continue
                if text[j] == "'":
                    break
                j += 1
            if j >= n:
                problems.append("unterminated string literal")
                break
            push("'")  # 字面量占位
            push("'")
            i = j + 1
            continue

        # 美元引用 $tag$ ... $tag$
        if ch == "$":
            m = DOLLAR_TAG_RE.match(text, i)
            if m:
                tag = m.group(0)
                close = text.find(tag, m.end())
                if close < 0:
                    problems.append("unterminated dollar-quoted string")
                    break
                line += text.count("\n", m.end(), close)
                i = close + len(tag)
                continue
            # 裸 $ 视为普通字符
            i += 1
            push(ch)
            continue

        if ch == ";":
            flush()
            i += 1
            continue

        push(ch)
        i += 1

    flush()
    return stmts, problems


def _top_level_segments(stmt_text: str) -> List[str]:
    """按括号深度为 0 的逗号切段（用于同一列定义内 ADD COLUMN 判定）。"""
    segs: List[str] = []
    depth = 0
    cur: List[str] = []
    for ch in stmt_text:
        if ch == "(":
            depth += 1
        elif ch == ")":
            depth = max(0, depth - 1)
        if ch == "," and depth == 0:
            segs.append("".join(cur))
            del cur[:]
            continue
        cur.append(ch)
    if cur:
        segs.append("".join(cur))
    return [s.strip() for s in segs if s.strip()]


def _collect(root: Path) -> Dict[str, bytes]:
    if not root.is_dir():
        raise FileNotFoundError(f"migrations directory not found: {root}")
    out: Dict[str, bytes] = {}
    for p in sorted(root.rglob("*")):
        if p.is_file():
            out[p.relative_to(root).as_posix()] = p.read_bytes()
    return out


def _version_of(name: str) -> Optional[int]:
    m = MIGRATION_VERSION_RE.match(name)
    return int(m.group(1)) if m else None


def lint(base_dir: Path, head_dir: Path) -> List[Dict]:
    """对比基准与候选 migrations 目录，返回违例列表（空为合规）。"""
    base = _collect(base_dir)
    head = _collect(head_dir)
    violations: List[Dict] = []

    # 规则 1：历史不可变（删除/重命名/内容改变）
    for rel in sorted(base):
        if not rel.endswith(".up.sql"):
            continue
        if rel not in head:
            violations.append(
                {
                    "rule": "history_immutable",
                    "file": rel,
                    "line": 0,
                    "detail": "baseline migration removed or renamed",
                    "snippet": "",
                }
            )
        elif base[rel] != head[rel]:
            violations.append(
                {
                    "rule": "history_immutable",
                    "file": rel,
                    "line": 0,
                    "detail": "baseline migration byte content changed",
                    "snippet": "",
                }
            )

    # 规则 2/3：新文件命名规范与序号连续
    new_files = sorted(set(head) - set(base))
    new_versions: List[int] = []
    for rel in new_files:
        if not MIGRATION_NAME_RE.match(rel):
            violations.append(
                {
                    "rule": "naming",
                    "file": rel,
                    "line": 0,
                    "detail": f"file must match {MIGRATION_NAME_RE.pattern}",
                    "snippet": "",
                }
            )
            continue
        new_versions.append(_version_of(rel))

    base_versions = sorted(
        _version_of(r) for r in base if MIGRATION_NAME_RE.match(r)
    )
    base_max = base_versions[-1] if base_versions else 0
    if new_versions:
        dupes = len(new_versions) != len(set(new_versions))
        expected = list(range(base_max + 1, base_max + 1 + len(new_versions)))
        if sorted(new_versions) != expected:
            detail = "duplicate migration version detected" if dupes else (
                f"versions must be consecutive starting at {base_max + 1:04d}; got "
                + ",".join(f"{v:04d}" for v in sorted(new_versions))
            )
            violations.append(
                {
                    "rule": "sequence",
                    "file": new_files[0],
                    "line": 0,
                    "detail": detail,
                    "snippet": "",
                }
            )

    # 规则 4/5：破坏性 SQL（仅新文件，历史文件已由规则 1 保证不变）
    for rel in new_files:
        if not MIGRATION_NAME_RE.match(rel):
            continue
        raw = head[rel]
        try:
            text = raw.decode("utf-8")
        except UnicodeDecodeError as exc:
            violations.append(
                {
                    "rule": "non_utf8",
                    "file": rel,
                    "line": exc.start + 1,
                    "detail": "migration file must be valid UTF-8",
                    "snippet": "",
                }
            )
            continue
        stmts, problems = lex_sql(text)
        for p in problems:
            violations.append(
                {
                    "rule": "sql_lex",
                    "file": rel,
                    "line": 1,
                    "detail": p,
                    "snippet": "",
                }
            )
        for st in stmts:
            s = st.text
            hits: List[Tuple[str, str]] = []
            table = ALTER_TABLE_HEAD_RE.match(s)
            if DROP_ACTION_RE.match(s) or (
                table and any(DROP_ACTION_RE.match(action) for action in _top_level_segments(s[table.end():]))
            ):
                hits.append(("sql_destructive:drop", "DROP statement or ALTER TABLE DROP action"))
            if TRUNCATE_RE.search(s):
                hits.append(("sql_destructive:truncate", "TRUNCATE"))
            if RENAME_RE.search(s):
                hits.append(("sql_destructive:rename", "ALTER TABLE ... RENAME"))
            if ALTER_COLUMN_TYPE_RE.search(s):
                hits.append(("sql_destructive:alter_column_type", "ALTER COLUMN ... TYPE"))
            for seg in _top_level_segments(s):
                if ADD_COLUMN_RE.search(seg) and NOT_NULL_RE.search(seg) and not DEFAULT_RE.search(seg):
                    hits.append(
                        ("sql_destructive:add_column_not_null", "ADD COLUMN ... NOT NULL without DEFAULT")
                    )
                    break
            for rule, detail in hits:
                violations.append(
                    {
                        "rule": rule,
                        "file": rel,
                        "line": st.start_line,
                        "detail": detail,
                        "snippet": s[:160],
                    }
                )
    return _dedup(violations)


def _dedup(violations: List[Dict]) -> List[Dict]:
    seen: Set[Tuple[str, str, int]] = set()
    out: List[Dict] = []
    for v in violations:
        key = (v["rule"], v["file"], v["line"])
        if key in seen:
            continue
        seen.add(key)
        out.append(v)
    return sorted(out, key=lambda v: (v["file"], v["line"], v["rule"]))


# ---------------------------------------------------------------------------
# --self-test：正负例夹具全量回归（供 make self-check 调用）
# ---------------------------------------------------------------------------

OK_UP_SQL = """-- 0001 初始结构
CREATE TABLE tasks (
    id          BIGSERIAL PRIMARY KEY,
    title       TEXT NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE smoke_probes (
    probe_id TEXT PRIMARY KEY
);

CREATE TABLE schema_migrations (version BIGINT PRIMARY KEY, name TEXT NOT NULL);
"""


def _run_case(name: str, base: Dict[str, str], head: Dict[str, str], expect_rules: Set[str]) -> bool:
    with tempfile.TemporaryDirectory(prefix="migration-lint-") as tmp:
        base_dir = Path(tmp) / "base"
        head_dir = Path(tmp) / "head"
        for d, files in ((base_dir, base), (head_dir, head)):
            d.mkdir(parents=True, exist_ok=True)
            for rel, content in files.items():
                target = d / rel
                target.parent.mkdir(parents=True, exist_ok=True)
                if isinstance(content, bytes):
                    target.write_bytes(content)
                else:
                    target.write_text(content)
        try:
            got = lint(base_dir, head_dir)
        except Exception as exc:  # 防御性兜底：任何夹具崩溃都算用例失败
            print(f"  FAIL {name}: raised {exc}", file=sys.stderr)
            return False
        got_rules = {v["rule"] for v in got}
        ok = got_rules == expect_rules
        status = "PASS" if ok else "FAIL"
        print(f"  {status} {name}: rules={sorted(got_rules)}")
        if not ok:
            print(f"       expected={sorted(expect_rules)}", file=sys.stderr)
            for v in got:
                print(f"       -> {v}", file=sys.stderr)
        return ok


def _self_test() -> int:
    cases = 0
    failed = 0

    def case(name: str, base: Dict[str, str], head: Dict[str, str], expect: Set[str]) -> None:
        nonlocal cases, failed
        cases += 1
        if not _run_case(name, base, head, expect):
            failed += 1

    print("migration-lint self-test battery:")

    # -- 正例 ------------------------------------------------------------------
    case("empty vs empty", {}, {}, set())
    case(
        "baseline unchanged re-check",
        {"0001_init.up.sql": OK_UP_SQL},
        {"0001_init.up.sql": OK_UP_SQL},
        set(),
    )
    case(
        "expand-only additions pass",
        {"0001_init.up.sql": OK_UP_SQL},
        {
            "0001_init.up.sql": OK_UP_SQL,
            "0002_add_notes.up.sql": (
                "ALTER TABLE tasks ADD COLUMN note TEXT;\n"
                "ALTER TABLE tasks ADD COLUMN weight INT NOT NULL DEFAULT 0;\n"
                "-- 手工回滚参考（注释中的 DROP 不拦截）：\n"
                "-- DROP TABLE tasks;\n"
                "/* DROP TABLE obsolete; TRUNCATE tasks; */\n"
                "CREATE FUNCTION poke() RETURNS void AS $$\n"
                "BEGIN\n"
                "  -- 函数体文本中的 drop 是字面量内容，非迁移副作用\n"
                "  NULL;\n"
                "END $$ LANGUAGE plpgsql;\n"
            ),
        },
        set(),
    )
    case(
        "comment-masked destructive verbs only in strings",
        {"0001_init.up.sql": OK_UP_SQL},
        {
            "0001_init.up.sql": OK_UP_SQL,
            "0002_str.up.sql": (
                "INSERT INTO tasks (title) VALUES ('DROP TABLE title');\n"
                "UPDATE tasks SET title = 'please do not TRUNCATE this' WHERE id = 1;\n"
                "ALTER TABLE tasks ADD COLUMN memo TEXT DEFAULT 'x,y;DROP COLUMN memo';\n"
            ),
        },
        set(),
    )
    case(
        "add column with references and no NOT NULL",
        {"0001_init.up.sql": OK_UP_SQL},
        {
            "0001_init.up.sql": OK_UP_SQL,
            "0002_fk.up.sql": (
                "CREATE TABLE tags (id BIGSERIAL PRIMARY KEY, name TEXT);\n"
                "ALTER TABLE tasks ADD COLUMN tag_id BIGINT REFERENCES tags (id);\n"
            ),
        },
        set(),
    )

    # -- 规则 1：历史不可变 ------------------------------------------------------
    case(
        "history modified",
        {"0001_init.up.sql": OK_UP_SQL},
        {"0001_init.up.sql": OK_UP_SQL + "\n-- tampered\n"},
        {"history_immutable"},
    )
    case(
        "history deleted",
        {"0001_init.up.sql": OK_UP_SQL, "0002_a.up.sql": "SELECT 1;\n"},
        {"0002_a.up.sql": "SELECT 1;\n"},
        {"history_immutable"},
    )
    case(
        "history renamed",
        {"0001_init.up.sql": OK_UP_SQL},
        {"0001_renamed.up.sql": OK_UP_SQL},
        {"history_immutable", "sequence"},
    )

    # -- 规则 2：命名 ------------------------------------------------------------
    case(
        "unexpected new file name",
        {"0001_init.up.sql": OK_UP_SQL},
        {"0001_init.up.sql": OK_UP_SQL, "0002_todo.txt": "notes"},
        {"naming"},
    )
    case(
        "down migration rejected",
        {"0001_init.up.sql": OK_UP_SQL},
        {"0001_init.up.sql": OK_UP_SQL, "0002_rollback.down.sql": "DELETE FROM tasks;\n"},
        {"naming"},
    )
    case(
        "uppercase in name rejected",
        {"0001_init.up.sql": OK_UP_SQL},
        {"0001_init.up.sql": OK_UP_SQL, "0002_AddTasks.up.sql": "SELECT 1;\n"},
        {"naming"},
    )

    # -- 规则 3：序号 ------------------------------------------------------------
    case(
        "version gap",
        {"0001_init.up.sql": OK_UP_SQL},
        {"0001_init.up.sql": OK_UP_SQL, "0005_gap.up.sql": "SELECT 1;\n"},
        {"sequence"},
    )
    case(
        "duplicate version",
        {"0001_init.up.sql": OK_UP_SQL, "0002_a.up.sql": "SELECT 1;\n"},
        {"0001_init.up.sql": OK_UP_SQL, "0002_a.up.sql": "SELECT 1;\n", "0003_b.up.sql": "SELECT 1;\n", "0003_c.up.sql": "SELECT 1;\n"},
        {"sequence"},
    )
    case(
        "first migration must be 0001",
        {},
        {"0002_second.up.sql": "SELECT 1;\n"},
        {"sequence"},
    )

    # -- 规则 4：破坏性语句 --------------------------------------------------------
    def neg(rule: str, sql: str) -> Tuple[str, Dict[str, str], Dict[str, str], Set[str]]:
        base = {"0001_init.up.sql": OK_UP_SQL}
        head = {"0001_init.up.sql": OK_UP_SQL, "0002_bad.up.sql": sql}
        return (f"destructive {rule}", base, head, {"sql_destructive:" + rule})

    case(*neg("drop", "DROP TABLE tasks;\n"))
    case(*neg("drop", "alter  table tasks\n drop  column note;\n"))
    case(*neg("drop", "DROP INDEX IF EXISTS tasks_title_idx;\n"))
    case(*neg("drop", "DROP SCHEMA public CASCADE;\n"))
    case(*neg("drop", "ALTER TABLE tasks DROP CONSTRAINT tasks_pkey;\n"))
    case(*neg("truncate", "TRUNCATE TABLE tasks;\n"))
    case(*neg("truncate", "truncate\t\t tasks;\n"))
    case(*neg("rename", "ALTER TABLE tasks RENAME TO assignments;\n"))
    case(*neg("rename", "ALTER TABLE public.tasks RENAME COLUMN note TO memo;\n"))
    case(*neg("alter_column_type", "ALTER TABLE tasks ALTER COLUMN weight TYPE BIGINT USING weight::bigint;\n"))
    case(*neg("alter_column_type", "SET search_path = public; ALTER TABLE tasks ALTER COLUMN weight SET DATA TYPE BIGINT;\n"))
    case(
        "no semicolon trailing statement still caught",
        {"0001_init.up.sql": OK_UP_SQL},
        {"0001_init.up.sql": OK_UP_SQL, "0002_bad.up.sql": "CREATE TABLE z (id INT);\nDROP TABLE z"},
        {"sql_destructive:drop"},
    )

    # -- 规则 5：ADD COLUMN NOT NULL 无 DEFAULT -----------------------------------
    case(
        "add column not null without default",
        {"0001_init.up.sql": OK_UP_SQL},
        {"0001_init.up.sql": OK_UP_SQL, "0002_nn.up.sql": "ALTER TABLE tasks ADD COLUMN prio INT NOT NULL;\n"},
        {"sql_destructive:add_column_not_null"},
    )
    case(
        "if not exists not null without default",
        {"0001_init.up.sql": OK_UP_SQL},
        {"0001_init.up.sql": OK_UP_SQL, "0002_nn.up.sql": "ALTER TABLE tasks ADD COLUMN IF NOT EXISTS prio INT NOT NULL;\n"},
        {"sql_destructive:add_column_not_null"},
    )
    case(
        "same statement two column defs, one bad flagged only",
        {"0001_init.up.sql": OK_UP_SQL},
        {
            "0001_init.up.sql": OK_UP_SQL,
            "0002_mix.up.sql": (
                "ALTER TABLE tasks ADD COLUMN prio INT NOT NULL DEFAULT 0, "
                " ADD COLUMN memo TEXT NOT NULL;\n"
            ),
        },
        {"sql_destructive:add_column_not_null"},
    )
    case(
        "comma inside parens does not split column definitions",
        {"0001_init.up.sql": OK_UP_SQL},
        {
            "0001_init.up.sql": OK_UP_SQL,
            "0002_ok.up.sql": (
                "CREATE TABLE badges (id INT PRIMARY KEY, kind INT CHECK (kind IN (1, 2)));\n"
                "ALTER TABLE badges ADD COLUMN note TEXT;\n"
            ),
        },
        set(),
    )

    # -- 编码与词法 ---------------------------------------------------------------
    case(
        "non utf8 file",
        {"0001_init.up.sql": OK_UP_SQL},
        {"0001_init.up.sql": OK_UP_SQL, "0002_bin.up.sql": b"SELECT 'x\xff' FROM y;\n"},
        {"non_utf8"},
    )
    case(
        "unterminated string",
        {"0001_init.up.sql": OK_UP_SQL},
        {"0001_init.up.sql": OK_UP_SQL, "0002_u.up.sql": "SELECT 'oops FROM tasks;\n"},
        {"sql_lex"},
    )

    print(f"migration-lint self-test: {cases - failed}/{cases} passed")
    return 0 if failed == 0 else 1


# ---------------------------------------------------------------------------
# CLI
# ---------------------------------------------------------------------------


def main(argv: Optional[List[str]] = None) -> int:
    import argparse

    parser = argparse.ArgumentParser(
        prog="migration-lint.py",
        description="student-app 迁移目录追加性与 Expand-Only 静态门禁",
    )
    parser.add_argument("base_dir", type=Path, nargs="?", metavar="BASE_DIR")
    parser.add_argument("candidate_dir", type=Path, nargs="?", metavar="CANDIDATE_DIR")
    parser.add_argument("--base", type=Path, help="基准分支 migrations 目录")
    parser.add_argument("--head", type=Path, help="候选分支 migrations 目录")
    parser.add_argument(
        "--self-test",
        action="store_true",
        help="运行内置正负例夹具全量回归（不需要外部文件）",
    )
    args = parser.parse_args(argv)

    positional = args.base_dir is not None or args.candidate_dir is not None
    options = args.base is not None or args.head is not None
    if args.self_test:
        if positional or options:
            parser.error("--self-test 不接受迁移目录")
        return _self_test()
    if positional and options:
        parser.error("位置参数与 --base/--head 不可混用")
    if positional:
        args.base, args.head = args.base_dir, args.candidate_dir
    if args.base is None or args.head is None:
        parser.error("需要 BASE_DIR CANDIDATE_DIR，或 --base BASE --head HEAD")

    try:
        violations = lint(args.base, args.head)
    except FileNotFoundError as exc:
        print(f"migration-lint.py: {exc}", file=sys.stderr)
        return 2

    payload = {
        "ok": not violations,
        "base": str(args.base),
        "head": str(args.head),
        "total": len(violations),
        "violations": violations,
    }
    print(json.dumps(payload, ensure_ascii=False, indent=2))
    if not violations:
        return 0

    for v in violations:
        loc = f"{v['file']}:{v['line']}"
        print(f"migration-lint VIOLATION [{v['rule']}] {loc} {v['detail']}", file=sys.stderr)
        if v["snippet"]:
            print(f"    {v['snippet']}", file=sys.stderr)
    return 1


if __name__ == "__main__":
    sys.exit(main())
