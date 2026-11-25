"""``analysis.json`` 顶层装配与确定序列化。

顶级键固定八个（与 ``agent/AGENTS.md`` §三.1 逐字一致，不新增顶级键）：

    language_stack | framework | build_command | start_command
    detected_port  | existing_containers | required_env_keys | contract_gaps
"""

from __future__ import annotations

import json

from .containers import detect_containers
from .detect import build_and_start_commands, detect_framework, detect_languages, detect_port
from .envkeys import extract_required_env_keys
from .gaps import detect_gaps
from .repoview import DirRepoView, MemoryRepoView, RepoView, SourceIndex


class AnalysisError(RuntimeError):
    """输入超出确定性扫描界限（文件数/尺寸超限、路径非法）。"""


def analyze(view: RepoView) -> dict:
    """对仓库视图执行纯确定性静态分析，返回 analysis 字典。"""
    try:
        index = SourceIndex(view)
        languages = detect_languages(index)
        framework = detect_framework(index, languages)
        port = detect_port(index, languages, framework)
        build, start = build_and_start_commands(index, languages, framework, port)
        env_keys = extract_required_env_keys(index, languages)
        containers = detect_containers(index)
        gaps = detect_gaps(index, languages)
    except ValueError as exc:
        raise AnalysisError(str(exc)) from exc

    return {
        "language_stack": languages,
        "framework": framework,
        "build_command": build,
        "start_command": start,
        "detected_port": port,
        "existing_containers": containers,
        "required_env_keys": env_keys,
        "contract_gaps": gaps,
    }


def analyze_directory(path: str) -> dict:
    return analyze(DirRepoView(path))


def analyze_files(files: dict[str, bytes]) -> dict:
    """生产模式入口：Broker ``repo.read`` 返回的内存映射。"""
    return analyze(MemoryRepoView(files))


def render(analysis: dict) -> str:
    """确定性序列化（缩进 2、键序固定、非 ASCII 原样）。"""
    return json.dumps(analysis, indent=2, ensure_ascii=False) + "\n"
