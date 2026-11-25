"""必需环境变量 **键名** 提取（FR-01 红线：只出键名，绝不出值）。

键名来源（合并去重、排序输出）：
    1. ``*.example`` / ``*.sample`` / ``*.template`` 形态的 ENV 模板（如 ``.env.example``）；
       仅解析 ``KEY=`` 前缀，等号右侧内容一律丢弃。
    2. 配置加载代码：Go / Node / Python / Java / Rust / .NET 的环境读取调用与 ``env:"..."`` 标签。
    3. 启动入口：``Dockerfile`` 的 ``ENV`` 指令键；Compose ``environment:`` 段键名与
       ``${VAR}`` 插值引用。Compose ``env_file`` 引用的裸 ``.env`` 本体一律不读取。


零值保证：本模块不读取进程环境变量，不解析任何 ``KEY=value`` 的右侧值；真实 ``.env``
文件被显式排除（模板形态白名单之外的 env 文件不打开）。上述约束由
``tests/test_env_keys_only.py`` 以 Canary 值样本正负例固化。
"""

from __future__ import annotations

import re

from .repoview import SourceIndex

# 由 OS / Go 工具链注入而非维护者提供的标准键：确定性排除
OS_PROVIDED_KEYS = {
    "PATH", "HOME", "USER", "SHELL", "PWD", "TMPDIR", "LANG", "LC_ALL",
    "HOSTNAME", "TERM", "GOPATH", "GOROOT", "GOCACHE", "GOMODCACHE",
}

_ENV_TEMPLATE_RE = re.compile(r"\.env(\.[\w.-]+)*\.(example|sample|template)$")
_TEMPLATE_KEY_RE = re.compile(r"(?m)^\s*(?:export\s+)?([A-Za-z_][A-Za-z0-9_]*)\s*=")

# 各语言配置读取调用（在剥离注释后的源码上匹配）
_CODE_PATTERNS: dict[str, tuple[re.Pattern, ...]] = {
    "go": (
        re.compile(r"env(?:config)?:\s*\"([A-Za-z_][A-Za-z0-9_]*)[\",]"),
        re.compile(r"os\.Getenv\(\s*\"([A-Za-z_][A-Za-z0-9_]*)\""),
        re.compile(r"os\.LookupEnv\(\s*\"([A-Za-z_][A-Za-z0-9_]*)\""),
    ),
    "nodejs": (
        re.compile(r"process\.env\.([A-Z0-9_]+)"),
        re.compile(r"process\.env\[\s*[\"']([A-Z0-9_]+)[\"']\s*\]"),
    ),
    "python": (
        re.compile(r"os\.environ\[[\"']([A-Za-z_][A-Za-z0-9_]*)[\"']\]"),
        re.compile(r"os\.environ\.get\(\s*[\"']([A-Za-z_][A-Za-z0-9_]*)[\"']"),
        re.compile(r"os\.getenv\(\s*[\"']([A-Za-z_][A-Za-z0-9_]*)[\"']"),
    ),
    "java": (
        re.compile(r"System\.getenv\(\s*\"([A-Z0-9_]+)\""),
        re.compile(r"System\.getenv\(\s*\)\s*\.\s*get(?:OrDefault)?\(\s*\"([A-Z0-9_]+)\""),
    ),
    "rust": (
        re.compile(r"(?:std::)?env::var\(\s*\"([A-Z0-9_]+)\""),
    ),
    "dotnet": (
        re.compile(r"Environment\.GetEnvironmentVariable\(\s*\"([A-Z0-9_]+)\""),
    ),
}

_LANG_SOURCE_EXT = {
    "go": (".go",),
    "nodejs": (".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs"),
    "python": (".py",),
    "java": (".java",),
    "rust": (".rs",),
    "dotnet": (".cs",),
}

_DOCKERFILE_ENV_RE = re.compile(r"(?m)^\s*ENV\s+(?:--\S+\s+)?([A-Z0-9_]+)")
_COMPOSE_NAME_RE = re.compile(r"(compose[\w.-]*|docker-compose[\w.-]*)\.ya?ml$")
_COMPOSE_ENV_HEADER_RE = re.compile(r"^(\s*)environment:\s*$")
_COMPOSE_ENV_ENTRY_RE = re.compile(r"^\s+-?\s*([A-Z0-9_]+)\s*(?::|=|$)")
_INTERPOLATE_RE = re.compile(r"\$\{([A-Za-z_][A-Za-z0-9_]*)(?::[-+?][^}]*)?\}")


def _is_dockerfile(path: str) -> bool:
    name = path.rsplit("/", 1)[-1]
    return name == "Dockerfile" or name.startswith("Dockerfile.") or name.endswith(".Dockerfile")


def _compose_environment_keys(raw: str) -> set[str]:
    """解析 ``environment:`` 段（缩进感知的行状态机），只收集键名。值一律丢弃。"""
    keys: set[str] = set()
    in_section = False
    base_indent = 0
    for line in raw.splitlines():
        header = _COMPOSE_ENV_HEADER_RE.match(line)
        if header:
            in_section = True
            base_indent = len(header.group(1))
            continue
        if not in_section:
            continue
        if not line.strip():
            continue
        indent = len(line) - len(line.lstrip(" "))
        if indent <= base_indent:
            in_section = False
            continue
        entry = _COMPOSE_ENV_ENTRY_RE.match(line)
        if entry:
            keys.add(entry.group(1))
    return keys


def extract_required_env_keys(index: SourceIndex, languages: list[str]) -> list[str]:
    keys: set[str] = set()

    # 1) ENV 模板：仅模板形态白名单（真实 .env 不会匹配）
    for path in index.all_paths:
        name = path.rsplit("/", 1)[-1]
        if not _ENV_TEMPLATE_RE.search(name):
            continue
        raw = index.view.read_text(path) or ""
        for match in _TEMPLATE_KEY_RE.finditer(raw):
            keys.add(match.group(1))

    # 2) 配置加载代码
    for lang, patterns in _CODE_PATTERNS.items():
        if languages and lang not in languages:
            continue
        for path in index.by_extension(*_LANG_SOURCE_EXT[lang]):
            sf = index.get(path)
            if sf is None:
                continue
            for pattern in patterns:
                for match in pattern.finditer(sf.stripped):
                    keys.add(match.group(1))

    # 3a) Dockerfile ENV 指令键
    for path in index.all_paths:
        if _is_dockerfile(path):
            raw = index.view.read_text(path) or ""
            for match in _DOCKERFILE_ENV_RE.finditer(raw):
                keys.add(match.group(1))

    # 3b) Compose environment 段键 + ${VAR} 插值引用（env_file 本体不读取）
    for path in index.all_paths:
        name = path.rsplit("/", 1)[-1]
        if not _COMPOSE_NAME_RE.match(name):
            continue
        raw = index.view.read_text(path) or ""
        keys |= _compose_environment_keys(raw)
        for match in _INTERPOLATE_RE.finditer(raw):
            keys.add(match.group(1))

    return sorted(k for k in keys if k not in OS_PROVIDED_KEYS)
