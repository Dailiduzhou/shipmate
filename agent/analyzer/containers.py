"""已有容器资产识别与 Dockerfile 合规加固审查。

规则（agent/AGENTS.md 一节之 1）：已有 ``Dockerfile`` 一律 **保留**（``keep=true``）并做
合规加固审查（输出 hardening findings，供 ``containerize-go-http`` Skill 以“加固”而非
“重写”方式处置）；Compose 仅识别与登记。**绝不因存在语言包管理文件而覆盖重写。**
"""

from __future__ import annotations

import re

from .repoview import SourceIndex

# 合规加固审查发现项（确定性顺序输出）
HARDENING_UNPINNED_BASE_IMAGE = "unpinned_base_image"
HARDENING_SINGLE_STAGE_BUILD = "single_stage_build"
HARDENING_RUNS_AS_ROOT = "runs_as_root"
HARDENING_MISSING_HEALTHCHECK = "missing_healthcheck_instruction"

_INSTRUCTION_RE = re.compile(r"(?m)^\s*(FROM|USER|HEALTHCHECK)\b")
_FROM_LINE_RE = re.compile(r"(?m)^\s*FROM\s+\S+")
_PINNED_IMAGE_RE = re.compile(r"@sha256:[0-9a-f]{64}\s*$")
_USER_ROOT_RE = re.compile(r"^\s*(?:USER\s+)?(?:root|0)(?::\d+)?$")


def _logical_lines(raw: str) -> list[str]:
    """折叠行尾反斜杠续行后的逻辑指令行。"""
    lines: list[str] = []
    pending = ""
    for line in raw.splitlines():
        if pending:
            line = pending + " " + line.lstrip()
            pending = ""
        if line.rstrip().endswith("\\"):
            pending = line.rstrip()[:-1]
            continue
        lines.append(line)
    if pending:
        lines.append(pending)
    return lines


def dockerfile_hardening_findings(raw: str) -> tuple[bool, list[str]]:
    """返回 (runs_as_root, ordered_findings)。runs_as_root 同步映射为 contract gap。"""
    lines = _logical_lines(raw)
    froms: list[str] = []
    users: list[str] = []
    has_healthcheck = False
    for line in lines:
        stripped = line.strip()
        if not stripped or stripped.startswith("#"):
            continue
        head = stripped.split(None, 1)[0].upper()
        if head == "FROM":
            args = stripped[len("FROM"):].strip()
            # 剥离 --platform/AS 别名：仅取第一段镜像引用
            for token in ("--platform=",):
                if args.startswith(token.split("=")[0]):
                    parts = args.split(None, 1)
                    if len(parts) == 2:
                        args = parts[1]
            image = args.split()[0] if args.split() else ""
            image = image.rsplit(" AS ", 1)[0].strip()
            froms.append(image)
        elif head == "USER":
            users.append(stripped[len("USER"):].strip())
        elif head == "HEALTHCHECK":
            has_healthcheck = True

    findings: list[str] = []
    if any(not _PINNED_IMAGE_RE.search(f) for f in froms) or not froms:
        findings.append(HARDENING_UNPINNED_BASE_IMAGE)
    if len(froms) < 2:
        findings.append(HARDENING_SINGLE_STAGE_BUILD)
    runs_as_root = (not users) or _USER_ROOT_RE.match(users[-1]) is not None
    if runs_as_root:
        findings.append(HARDENING_RUNS_AS_ROOT)
    if not has_healthcheck:
        findings.append(HARDENING_MISSING_HEALTHCHECK)
    return runs_as_root, findings


def detect_containers(index: SourceIndex) -> dict:
    """组装 ``existing_containers``：dockerfile（保留标记 + 加固审查）与 compose 清单。"""
    paths = index.all_paths
    dockerfiles = sorted(
        p for p in paths
        if p.rsplit("/", 1)[-1] == "Dockerfile"
        or p.rsplit("/", 1)[-1].startswith("Dockerfile.")
        or p.endswith(".Dockerfile")
    )
    compose_files = sorted(
        p for p in paths
        if re.match(r"(compose[\w.-]*|docker-compose[\w.-]*)\.ya?ml$", p.rsplit("/", 1)[-1])
    )

    if dockerfiles:
        primary = dockerfiles[0]
        raw = index.view.read_text(primary) or ""
        runs_as_root, findings = dockerfile_hardening_findings(raw)
        return {
            "dockerfile": {
                "present": True,
                "path": primary,
                "keep": True,
                "runs_as_root": runs_as_root,
                "hardening_findings": findings,
            },
            "compose_files": compose_files,
        }
    return {
        "dockerfile": {
            "present": False,
            "path": None,
            "keep": False,
            "runs_as_root": False,
            "hardening_findings": [],
        },
        "compose_files": compose_files,
    }
