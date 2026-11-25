"""生产契约差距（``contract_gaps``）识别。

Gap 代码集与 ``agent/AGENTS.md`` / ``PRD.md`` FR-01 逐字对齐（顺序固定）：

    missing_livez                 GET /livez 探针缺失
    missing_readyz                GET /readyz 探针缺失
    missing_version_endpoint      GET /version 版本端点缺失
    missing_sigterm_handler       SIGTERM 优雅退出处理缺失
    dockerfile_runs_as_root       已有 Dockerfile 以 root 运行（或无 USER）
    missing_dockerignore          缺少 .dockerignore
    auto_ddl_in_serve             serve 启动路径内自动执行 DDL

不做模糊推断：每个 gap 都由固定模式集在剥离注释后的源码/配置上判定。
"""

from __future__ import annotations

import re

from .containers import HARDENING_RUNS_AS_ROOT, detect_containers
from .repoview import SourceIndex

GAP_MISSING_LIVEZ = "missing_livez"
GAP_MISSING_READYZ = "missing_readyz"
GAP_MISSING_VERSION = "missing_version_endpoint"
GAP_MISSING_SIGTERM = "missing_sigterm_handler"
GAP_DOCKERFILE_ROOT = "dockerfile_runs_as_root"
GAP_MISSING_DOCKERIGNORE = "missing_dockerignore"
GAP_AUTO_DDL = "auto_ddl_in_serve"

_LANG_SOURCE_EXT: dict[str, tuple[str, ...]] = {
    "go": (".go",),
    "nodejs": (".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs"),
    "python": (".py",),
    "java": (".java",),
    "rust": (".rs",),
    "dotnet": (".cs",),
}
_ALL_LANGS = tuple(_LANG_SOURCE_EXT)

# 各语言“收到 SIGTERM 可优雅排空”的固定模式（于剥离注释文本上匹配）
_SIGTERM_PATTERNS: dict[str, re.Pattern] = {
    "go": re.compile(r"\bSIGTERM\b"),
    "nodejs": re.compile(r"\bSIGTERM\b"),
    "python": re.compile(r"\bSIGTERM\b"),
    "java": re.compile(r"addShutdownHook|@PreDestroy|\bShutdownHook\b"),
    "rust": re.compile(r"\bSIGTERM\b|signal::unix"),
    "dotnet": re.compile(
        r"PosixSignalRegistration|AppDomain\.CurrentDomain\.ProcessExit|"
        r"Console\.CancelKeyPress|\bSIGTERM\b"
    ),
}

# serve 启动即自动执行 DDL 的固定信号（migrations/alembic 目录内文件排除）
_AUTO_DDL_EXCLUDED_PATH = re.compile(r"(^|/)(migrations|alembic|db/migrate)/")
_AUTO_DDL_CODE_SIGNALS: tuple[re.Pattern, ...] = (
    re.compile(r"\bAutoMigrate\s*\("),                       # GORM AutoMigrate
    re.compile(r"\bcreate_all\s*\("),                       # SQLAlchemy / Flask-SQLAlchemy
    re.compile(r"\bcommand\.upgrade\s*\("),                   # Alembic 显式拉起
    re.compile(r"synchronize\s*:\s*true"),                    # TypeORM 同步建表
    re.compile(r"\bmigrate\.latest\s*\("),                    # Knex
    re.compile(r"\bDatabase\.Migrate\s*\(|\bEnsureCreated\s*\("),  # EF Core
)
_AUTO_DDL_BUILD_FILE_SIGNAL = re.compile(r"org\.flywaydb|org\.liquibase")
_JAVA_BUILD_BASENAMES = ("pom.xml", "build.gradle", "build.gradle.kts")
_AUTO_DDL_NPM_START_RE = re.compile(r"\bmigrate\b")


def _endpoint_registered(index: SourceIndex, languages: list[str], endpoint: str) -> bool:
    """探针/版本端点是否已注册：带斜杠引号路由字面量（各语言通吃）+ Django path() 无斜杠形态
    + Next/Nuxt 文件路由约定。"""
    quoted = re.compile(rf"[\"'`]/{endpoint}[\"'`]")
    django_style = re.compile(rf"\b(?:path|re_path|url)\(\s*r?[\"']{endpoint}[\"']\s*,")
    file_routed = re.compile(
        rf"(^|/){endpoint}/(route|index)\.(t|j)sx?$"
        rf"|(^|/)pages/{endpoint}\.t?sx?$"
        rf"|(^|/)server/routes/{endpoint}\.(t|j)sx?$"
    )
    for lang in (languages or list(_ALL_LANGS)):
        for path in index.by_extension(*_LANG_SOURCE_EXT[lang]):
            sf = index.get(path)
            if sf is None:
                continue
            if quoted.search(sf.stripped):
                return True
            if lang == "python" and django_style.search(sf.stripped):
                return True
            if lang == "nodejs" and file_routed.search(path):
                return True
    return False


def _sigterm_handled(index: SourceIndex, languages: list[str]) -> bool:
    for lang in (languages or list(_ALL_LANGS)):
        pattern = _SIGTERM_PATTERNS[lang]
        for path in index.by_extension(*_LANG_SOURCE_EXT[lang]):
            sf = index.get(path)
            if sf is not None and pattern.search(sf.stripped):
                return True
    return False


def _package_json_scripts(raw: str) -> dict:
    import json

    try:
        data = json.loads(raw)
    except json.JSONDecodeError:
        return {}
    scripts = data.get("scripts") if isinstance(data, dict) else None
    return scripts if isinstance(scripts, dict) else {}


def _auto_ddl_in_serve(index: SourceIndex) -> bool:
    for path in index.all_paths:
        if _AUTO_DDL_EXCLUDED_PATH.search(path):
            continue
        name = path.rsplit("/", 1)[-1]
        if name in _JAVA_BUILD_BASENAMES:
            raw = index.view.read_text(path) or ""
            # Flyway / Liquibase 在 Spring Boot serve 启动期默认执行迁移
            if _AUTO_DDL_BUILD_FILE_SIGNAL.search(raw):
                return True
            continue
        if name == "package.json":
            scripts = _package_json_scripts(index.view.read_text(path) or "")
            start_value = str(scripts.get("start", ""))
            if start_value and _AUTO_DDL_NPM_START_RE.search(start_value):
                return True
            continue
        sf = index.get(path)
        if sf is None:
            continue
        for signal in _AUTO_DDL_CODE_SIGNALS:
            if signal.search(sf.stripped):
                return True
    return False


def detect_gaps(index: SourceIndex, languages: list[str]) -> list[str]:
    containers = detect_containers(index)
    gaps: list[str] = []
    if not _endpoint_registered(index, languages, "livez"):
        gaps.append(GAP_MISSING_LIVEZ)
    if not _endpoint_registered(index, languages, "readyz"):
        gaps.append(GAP_MISSING_READYZ)
    if not _endpoint_registered(index, languages, "version"):
        gaps.append(GAP_MISSING_VERSION)
    if not _sigterm_handled(index, languages):
        gaps.append(GAP_MISSING_SIGTERM)
    dockerfile = containers["dockerfile"]
    if dockerfile["present"] and HARDENING_RUNS_AS_ROOT in dockerfile["hardening_findings"]:
        gaps.append(GAP_DOCKERFILE_ROOT)
    if ".dockerignore" not in index.all_paths:
        gaps.append(GAP_MISSING_DOCKERIGNORE)
    if _auto_ddl_in_serve(index):
        gaps.append(GAP_AUTO_DDL)
    return gaps
