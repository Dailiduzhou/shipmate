"""确定性与双视图等价测试：

    * 同一输入重复分析 → 字节级一致（含所有键序与列表顺序）；
    * ``DirRepoView``（离线夹具）与 ``MemoryRepoView``（生产 repo.read 映射）必须
      产出完全相同的 analysis，证明运行路径只依赖字节内容而非本地文件系统副作用。
"""

from __future__ import annotations

import os
import unittest

from agent.analyzer import analyze, render
from agent.analyzer.repoview import DirRepoView, MemoryRepoView, normalize_relpath

FIXTURES = os.path.join(os.path.dirname(__file__), "..", "fixtures")


def _fixture_files(path: str) -> dict[str, bytes]:
    from pathlib import Path

    files: dict[str, bytes] = {}
    for child in sorted(Path(path).rglob("*")):
        if child.is_file():
            rel = child.relative_to(path).as_posix()
            files[rel] = child.read_bytes()
    return files


class DeterminismTest(unittest.TestCase):
    def test_repeat_run_is_byte_identical(self):
        for name in sorted(os.listdir(FIXTURES)):
            base = os.path.join(FIXTURES, name)
            if not (os.path.isdir(base) and os.path.isdir(os.path.join(base, "repo"))):
                continue
            first = render(analyze(DirRepoView(os.path.join(base, "repo"))))
            second = render(analyze(DirRepoView(os.path.join(base, "repo"))))
            self.assertEqual(first, second, f"{name}: non-deterministic analysis")

    def test_memory_view_matches_directory_view(self):
        for name in sorted(os.listdir(FIXTURES)):
            base = os.path.join(FIXTURES, name)
            repo = os.path.join(base, "repo")
            if not (os.path.isdir(base) and os.path.isdir(repo)):
                continue
            files = _fixture_files(repo)
            via_dir = render(analyze(DirRepoView(repo)))
            via_memory = render(analyze(MemoryRepoView(files)))
            self.assertEqual(via_dir, via_memory,
                             f"{name}: memory view must be identical to directory view")

    def test_path_traversal_is_rejected(self):
        with self.assertRaises(ValueError):
            normalize_relpath("../escape.txt")
        with self.assertRaises(ValueError):
            normalize_relpath("/etc/passwd")
        with self.assertRaises(ValueError):
            MemoryRepoView({"ok.txt": b"x", "a/../../escape": b"y"})


class CommentStrippingTest(unittest.TestCase):
    """剥离器必须保住 URL / 路由字符串；删干净行注释与块注释。"""

    def test_c_like_strings_are_preserved_and_comments_removed(self):
        from agent.analyzer.repoview import strip_c_like

        source = (
            'const url = "https://example.edu/api?x=1"; // trailing comment\n'
            '/* block comment with "/livez" inside */\n'
            'app.get("/livez", handler); // note the "/readyz" in comment: never counts\n'
        )
        stripped = strip_c_like(source)
        self.assertIn("https://example.edu/api?x=1", stripped)
        self.assertIn("/livez", stripped)
        self.assertNotIn("/readyz", stripped)
        self.assertNotIn("block comment", stripped)

    def test_hash_comments_respect_quotes(self):
        from agent.analyzer.repoview import strip_hash

        source = 'expect = "value # not a comment"\n# real comment\n'
        stripped = strip_hash(source)
        self.assertIn("value # not a comment", stripped)
        self.assertNotIn("real comment", stripped)

    def test_sql_comments_removed(self):
        from agent.analyzer.repoview import strip_sql

        source = "SELECT 1; -- DROP TABLE students\n/* TRUNCATE users */ SELECT 2;\n"
        stripped = strip_sql(source)
        self.assertNotIn("DROP TABLE", stripped)
        self.assertNotIn("TRUNCATE", stripped)
        self.assertIn("SELECT 1", stripped)
        self.assertIn("SELECT 2", stripped)

    def test_dockerfile_instructions_survive_stripping(self):
        from agent.analyzer.repoview import strip_for_language

        dockerfile = (
            "# syntax=docker/dockerfile:1\n"
            "FROM golang:1.23@sha256:" + "a" * 64 + "\n"
            "USER 10001:10001  # inline comment\n"
        )
        stripped = strip_for_language("Dockerfile", dockerfile)
        self.assertIn("FROM golang:1.23@sha256:" + "a" * 64, stripped)
        self.assertIn("USER 10001:10001", stripped)


if __name__ == "__main__":
    unittest.main()
