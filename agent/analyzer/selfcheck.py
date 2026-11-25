"""``make self-check`` 的 agent 侧入口：静态分析器多语言夹具回归。

用法：

    python -m agent.analyzer.selfcheck                 # 全量夹具回归（快照比对，毫秒级）
    python -m agent.analyzer.selfcheck --dir <path>   # 对任意目录输出 analysis.json
    python -m agent.analyzer.selfcheck --list         # 列出夹具清单

退出码：``0`` 全绿；``1`` 任意夹具与 golden 不符。夹具 golden 一律人工审查登记，
仓库不接受任何自动改写回路（防夹具漂移）。
"""

from __future__ import annotations

import json
import sys
from pathlib import Path

from .analyzer import AnalysisError, analyze, render
from .repoview import DirRepoView

FIXTURE_ROOT = Path(__file__).resolve().parent / "fixtures"


def list_fixtures() -> list[str]:
    if not FIXTURE_ROOT.is_dir():
        return []
    return sorted(
        child.name for child in FIXTURE_ROOT.iterdir()
        if child.is_dir() and (child / "expected.json").is_file() and (child / "repo").is_dir()
    )


def run_fixture(name: str) -> tuple[bool, str]:
    base = FIXTURE_ROOT / name
    try:
        actual = analyze(DirRepoView(base / "repo"))
    except AnalysisError as exc:
        return False, f"{name}: analysis failed: {exc}"
    actual_text = render(actual)
    expected_text = (base / "expected.json").read_text(encoding="utf-8")
    if actual_text != expected_text:
        try:
            expected_obj = json.loads(expected_text)
        except json.JSONDecodeError:
            return False, f"{name}: expected.json is not valid JSON"
        import difflib

        diff = "\n".join(difflib.unified_diff(
            json.dumps(expected_obj, indent=2, ensure_ascii=False, sort_keys=True).splitlines(),
            json.dumps(actual, indent=2, ensure_ascii=False, sort_keys=True).splitlines(),
            fromfile="expected", tofile="actual", lineterm="",
        ))
        return False, f"{name}: mismatch\n{diff}"
    return True, f"{name}: ok"


def main(argv: list[str] | None = None) -> int:
    argv = list(sys.argv[1:] if argv is None else argv)
    if "--list" in argv:
        for name in list_fixtures():
            print(name)
        return 0
    if "--dir" in argv:
        try:
            target = argv[argv.index("--dir") + 1]
        except IndexError:
            print("usage: python -m agent.analyzer.selfcheck --dir <repo-path>", file=sys.stderr)
            return 2
        try:
            print(render(analyze(DirRepoView(target))), end="")
        except (AnalysisError, ValueError) as exc:
            print(f"analysis failed: {exc}", file=sys.stderr)
            return 2
        return 0

    fixtures = list_fixtures()
    failures = 0
    for name in fixtures:
        ok, message = run_fixture(name)
        print(message if ok else message, file=sys.stdout if ok else sys.stderr)
        if not ok:
            failures += 1
    print(f"fixtures={len(fixtures)} passed={len(fixtures) - failures} failed={failures}")
    return 1 if failures else 0


if __name__ == "__main__":
    raise SystemExit(main())
