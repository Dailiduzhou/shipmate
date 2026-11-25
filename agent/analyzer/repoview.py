"""仓库视图与文本预处理原语。

分析器只通过 ``RepoView`` 读取仓库字节（生产环境由 Broker ``repo.read`` 的内存映射
喂给 ``MemoryRepoView``；离线回归走 ``DirRepoView``），对上层检测逻辑完全一致。

评论剥离器（comment stripper）为确定性状态机：c-like（Go/TS/JS/Java/Rust/C#）、
hash（Python/YAML/Dockerfile/ENV 模板）、SQL、Java properties 四方言。剥离只用于
模式匹配，不回写任何文件；字符串字面量保持原样以避免截断 URL 等误伤。
"""

from __future__ import annotations

import os
import re
from abc import ABC, abstractmethod
from dataclasses import dataclass
from pathlib import Path, PurePosixPath

# ---- 确定性扫描界限 ----
MAX_FILES = 4000
MAX_FILE_BYTES = 512 * 1024
SKIP_DIR_NAMES = {
    ".git", "node_modules", "vendor", "target", "dist", "build", "out",
    "__pycache__", ".venv", "venv", ".tox", ".mypy_cache", ".pytest_cache",
    ".idea", ".vscode", ".terraform", "coverage", "htmlcov",
}


def normalize_relpath(raw: str) -> str:
    """把任意路径字符串规范化为相对 POSIX 路径；含 ``..``/绝对形态直接抛错。"""
    p = PurePosixPath(raw.replace(os.sep, "/"))
    if p.is_absolute():
        raise ValueError(f"absolute path is not a repo-relative path: {raw!r}")
    parts = [seg for seg in p.parts if seg not in (".",)]
    if any(seg == ".." for seg in parts):
        raise ValueError(f"path traversal is not allowed: {raw!r}")
    return "/".join(parts)


class RepoView(ABC):
    """只读仓库字节视图。"""

    @abstractmethod
    def list_files(self) -> list[str]:
        """返回排序后的相对路径列表（受 MAX_FILES 封顶，超出抛 ValueError）。"""

    @abstractmethod
    def read_bytes(self, rel_path: str) -> bytes | None:
        """读取单文件；不存在/超限/非 UTF-8 文本不可读时返回 None。"""

    def read_text(self, rel_path: str) -> str | None:
        data = self.read_bytes(rel_path)
        if data is None:
            return None
        try:
            return data.decode("utf-8")
        except UnicodeDecodeError:
            return None

    def exists(self, rel_path: str) -> bool:
        return self.read_bytes(rel_path) is not None


class DirRepoView(RepoView):
    """离线/回归模式：直接读本地目录（仅限确定性夹具，分析器自身永不执行任何代码）。"""

    def __init__(self, root: str | Path):
        self.root = Path(root).resolve()
        if not self.root.is_dir():
            raise ValueError(f"repo root is not a directory: {self.root}")

    def list_files(self) -> list[str]:
        found: list[str] = []
        for dirpath, dirnames, filenames in os.walk(self.root):
            dirnames[:] = sorted(d for d in dirnames if d not in SKIP_DIR_NAMES)
            rel_dir = os.path.relpath(dirpath, self.root)
            for name in sorted(filenames):
                if name == ".DS_Store":
                    continue
                rel = name if rel_dir == "." else f"{rel_dir}/{name}"
                found.append(rel.replace(os.sep, "/"))
                if len(found) > MAX_FILES:
                    raise ValueError(f"file count exceeds deterministic cap {MAX_FILES}")
        return sorted(found)

    def read_bytes(self, rel_path: str) -> bytes | None:
        target = (self.root / normalize_relpath(rel_path)).resolve()
        try:
            target.relative_to(self.root)
        except ValueError:
            return None
        try:
            st = target.stat()
        except OSError:
            return None
        if not os.path.isfile(target) or st.st_size > MAX_FILE_BYTES:
            return None
        return target.read_bytes()


class MemoryRepoView(RepoView):
    """生产模式：Broker ``repo.read`` 返回的内存映射（无本地文件系统访问）。"""

    def __init__(self, files: dict[str, bytes]):
        self._files = {normalize_relpath(k): v for k, v in files.items()}

    def list_files(self) -> list[str]:
        paths = sorted(self._files)
        if len(paths) > MAX_FILES:
            raise ValueError(f"file count exceeds deterministic cap {MAX_FILES}")
        return paths

    def read_bytes(self, rel_path: str) -> bytes | None:
        data = self._files.get(normalize_relpath(rel_path))
        if data is not None and len(data) > MAX_FILE_BYTES:
            return None
        return data


# ---- 评论剥离（纯文本状态机，逐字符替换为空格，保持行结构与偏移稳定） ----


def _strip_line_trigger(text: str, line_trigger: str, quotes: tuple[str, ...] | None,
                        escape_ok: bool = True) -> str:
    """剥离以 ``line_trigger`` 开始、止于行尾的单行注释（含退出字符串状态逐字符扫描）。"""
    if line_trigger not in text:
        return text
    out = list(text)
    i, n, quote = 0, len(text), ""
    trigger = list(line_trigger)
    while i < n:
        ch = out[i]
        if quote:
            if escape_ok and ch == "\\" and quote != "'":
                i += 2
                continue
            if ch == quote:
                quote = ""
                i += 1
                continue
            i += 1
            continue
        if quotes and ch in quotes:
            quote = ch
            i += 1
            continue
        if text[i:i + len(trigger)] == line_trigger:
            j = i
            while j < n and out[j] != "\n":
                out[j] = " "
                j += 1
            i = j
            continue
        i += 1
    return "".join(out)


def _strip_block(text: str, start: str, end: str, quotes: tuple[str, ...],
                 escape_ok: bool = True) -> str:
    """剥离块注释，字符串内部的触发串忽略。"""
    if start not in text:
        return text
    out = list(text)
    i, n, quote = 0, len(text), ""
    while i < n:
        ch = out[i]
        if quote:
            if escape_ok and ch == "\\" and quote != "'":
                i += 2
                continue
            if ch == quote:
                quote = ""
                i += 1
                continue
            i += 1
            continue
        if ch in quotes:
            quote = ch
            i += 1
            continue
        if text[i:i + len(start)] == start:
            j = i
            while j < n and text[j:j + len(end)] != end:
                j += 1
            j = min(j + len(end), n)
            for k in range(i, j):
                if out[k] != "\n":
                    out[k] = " "
            i = j
            continue
        i += 1
    return "".join(out)


def strip_c_like(text: str) -> str:
    """Go / TS / JS / Java / Rust / C#：``//`` 行注释 + ``/* */`` 块注释 + 三种引号。"""
    text = _strip_block(text, "/*", "*/", ('"', "'", "`"))
    return _strip_line_trigger(text, "//", ('"', "'", "`"))


def strip_hash(text: str) -> str:
    """Python / YAML / Dockerfile / ENV 模板 / Shell：``#`` 行注释（识别 " 与 '）。"""
    return _strip_line_trigger(text, "#", ('"', "'"))


def strip_sql(text: str) -> str:
    """SQL：``--`` 行注释 + ``/* */`` 块注释（单引号转义 ``''``）。"""
    text = _strip_block(text, "/*", "*/", ("'",), escape_ok=False)
    return _strip_line_trigger(text, "--", ("'",), escape_ok=False)


def strip_properties(text: str) -> str:
    """Java properties：``#`` 与 ``!`` 行注释。"""
    text = _strip_line_trigger(text, "#", ())
    return _strip_line_trigger(text, "!", ())


def strip_for_language(path: str, text: str) -> str:
    """按文件路径选择方言；未知扩展名原样返回（调用方仅做宽松匹配）。"""
    lower = path.lower()
    if lower.endswith((".go", ".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs",
                       ".java", ".kt", ".rs", ".cs", ".css", ".c", ".cpp", ".h")):
        return strip_c_like(text)
    if lower.endswith((".py", ".yaml", ".yml", ".sh", ".bash", ".dockerfile",
                       ".tf", ".toml", ".cfg", ".env", ".template", ".example")) \
            or lower == "dockerfile" or lower.startswith("dockerfile.") \
            or lower.endswith(".dockerfile") or lower.startswith(".env"):
        return strip_hash(text)
    if lower.endswith(".sql"):
        return strip_sql(text)
    if lower.endswith(".properties"):
        return strip_properties(text)
    return text


@dataclass(frozen=True)
class SourceFile:
    path: str
    text: str          # 原文
    stripped: str      # 剥离注释后的文本


class SourceIndex:
    """一次扫描装载的语言源文件索引（原文 + 剥离文本），供各检测器复用。"""

    def __init__(self, view: RepoView, paths: list[str] | None = None):
        self.view = view
        self._cache: dict[str, SourceFile] = {}
        all_paths = view.list_files()
        self._paths = paths if paths is not None else all_paths
        self._all = all_paths

    @property
    def all_paths(self) -> list[str]:
        return self._all

    def get(self, path: str) -> SourceFile | None:
        if path in self._cache:
            return self._cache[path]
        text = self.view.read_text(path)
        if text is None:
            return None
        sf = SourceFile(path=path, text=text, stripped=strip_for_language(path, text))
        self._cache[path] = sf
        return sf

    def by_extension(self, *exts: str) -> list[str]:
        return [p for p in self._paths if p.lower().endswith(exts)]

    def search(self, pattern: re.Pattern, exts: tuple[str, ...]) -> list[tuple[str, str]]:
        """在指定扩展名的剥离文本中搜索正则，返回 (path, matched_text)。"""
        hits: list[tuple[str, str]] = []
        for path in self.by_extension(*exts):
            sf = self.get(path)
            if sf is None:
                continue
            m = pattern.search(sf.stripped)
            if m:
                hits.append((path, m.group(0)))
        return hits

    def scan_batch(self, pattern: re.Pattern, paths: list[str]) -> list[tuple[str, str]]:
        hits: list[tuple[str, str]] = []
        for path in paths:
            sf = self.get(path)
            if sf is None:
                continue
            m = pattern.search(sf.stripped)
            if m:
                hits.append((path, m.group(0)))
        return hits
