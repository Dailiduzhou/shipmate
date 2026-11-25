"""语言栈、框架、构建/启动命令与监听端口识别（纯规则，可离线回归）。

优先级、缺省值与解析顺序全部为固定表；同一仓库输入永远得到同一输出。
``start_command`` 中的端口是已解析的实值（无字面量端口时取框架/缺省表）。
"""

from __future__ import annotations

import json
import re

from .repoview import SourceFile, SourceIndex

CANONICAL_LANG_ORDER = ("go", "nodejs", "python", "java", "rust", "dotnet")

GO_EXT = (".go",)
TS_JS_EXT = (".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs")
PY_EXT = (".py",)
JAVA_EXT = (".java",)
RS_EXT = (".rs",)
CS_EXT = (".cs",)

# 缺省监听端口：显式代码/配置解析优先，未命中走本表（再兜底 DEFAULT_PORT=8080）
DEFAULT_PORT = 8080
_FRAMEWORK_DEFAULT_PORT = {
    "next": 3000, "nuxt": 3000, "nest": 3000, "express": 3000, "koa": 3000, "vite": 3000,
    "fastapi": 8000, "flask": 5000, "django": 8000,
    "spring-boot": 8080, "axum": 3000, "actix-web": 8080, "rocket": 8000,
    "aspnet-core": 8080,
    "gin": 8080, "chi": 8080, "echo": 8080, "fiber": 8080, "net/http": 8080,
    "go": 8080, "nodejs": 3000, "python": 8000, "java": 8080, "rust": 8080, "dotnet": 8080,
}

_GO_FRAMEWORK_IMPORTS = (
    ("github.com/gin-gonic/gin", "gin"),
    ("github.com/labstack/echo/v4", "echo"),
    ("github.com/go-chi/chi/v5", "chi"),
    ("github.com/go-chi/chi", "chi"),
    ("github.com/gofiber/fiber/v2", "fiber"),
)
_GO_NETHTTP_RE = re.compile(r'^\s*import\s+"net/http"|^\s*"net/http"\s*$', re.M)
_NODE_FRAMEWORK_DEPS = (
    ("next", "next"), ("nuxt", "nuxt"), ("@nestjs/core", "nest"),
    ("express", "express"), ("koa", "koa"), ("vite", "vite"),
)
_JAVA_BUILD_BASENAMES = ("pom.xml", "build.gradle", "build.gradle.kts")
_RUST_FRAMEWORK_DEPS = (("axum", "axum"), ("actix-web", "actix-web"), ("rocket", "rocket"), ("warp", "warp"))


def _basename(path: str) -> str:
    return path.rsplit("/", 1)[-1]


# ---------------------------------------------------------------------------
# 语言栈识别
# ---------------------------------------------------------------------------

def detect_languages(index: SourceIndex) -> list[str]:
    paths = index.all_paths
    found: list[str] = []
    if any(_basename(p) == "go.mod" for p in paths):
        found.append("go")
    if any(_basename(p) == "package.json" for p in paths):
        found.append("nodejs")
    python_markers = ("requirements.txt", "pyproject.toml", "Pipfile", "setup.py")
    if any(_basename(p) in python_markers for p in paths) or any(p.endswith(PY_EXT) for p in paths):
        found.append("python")
    if any(_basename(p) in _JAVA_BUILD_BASENAMES
           or _basename(p) in ("settings.gradle", "settings.gradle.kts")
           or p.endswith(".java") for p in paths):
        found.append("java")
    if any(_basename(p) == "Cargo.toml" for p in paths):
        found.append("rust")
    if any(p.endswith((".csproj", ".fsproj", ".sln")) for p in paths):
        found.append("dotnet")
    return [lang for lang in CANONICAL_LANG_ORDER if lang in found]


# ---------------------------------------------------------------------------
# 框架识别
# ---------------------------------------------------------------------------

def detect_framework(index: SourceIndex, languages: list[str]) -> str:
    for lang in languages:
        fw = _framework_for_language(index, lang)
        if fw:
            return fw
    return ""


def _framework_for_language(index: SourceIndex, lang: str) -> str:
    paths = index.all_paths
    if lang == "go":
        for path in sorted(index.by_extension(*GO_EXT)):
            sf = index.get(path)
            if sf is None:
                continue
            for needle, name in _GO_FRAMEWORK_IMPORTS:
                if needle in sf.stripped:
                    return name
        for path in sorted(index.by_extension(*GO_EXT)):
            sf = index.get(path)
            if sf is not None and _GO_NETHTTP_RE.search(sf.stripped):
                return "net/http"
        return ""
    if lang == "nodejs":
        deps = _node_dependencies(index)
        for key, name in _NODE_FRAMEWORK_DEPS:
            if key in deps:
                return name
        return ""
    if lang == "python":
        for needle, name in (("fastapi", "fastapi"), ("flask", "flask")):
            if index.search(re.compile(rf"^\s*import\s+{needle}\b|^\s*from\s+{needle}\b", re.M), PY_EXT):
                return name
        if any(_basename(p) == "manage.py" for p in paths):
            return "django"
        if index.search(re.compile(r"\bdjango\b"), PY_EXT):
            return "django"
        if "django" in _py_dependency_names(index):
            return "django"
        return ""
    if lang == "java":
        build_files = [p for p in paths if _basename(p) in _JAVA_BUILD_BASENAMES]
        blob = "\n".join((index.view.read_text(p) or "") for p in sorted(build_files))
        if "org.springframework.boot" in blob:
            return "spring-boot"
        return ""
    if lang == "rust":
        for path in sorted(p for p in paths if _basename(p) == "Cargo.toml"):
            raw = index.view.read_text(path) or ""
            for key, name in _RUST_FRAMEWORK_DEPS:
                if re.search(rf"^\s*{re.escape(key)}\s*=", raw, re.M):
                    return name
        return ""
    if lang == "dotnet":
        for path in sorted(p for p in paths if p.endswith((".csproj", ".fsproj"))):
            raw = index.view.read_text(path) or ""
            if "Microsoft.NET.Sdk.Web" in raw:
                return "aspnet-core"
        if index.search(re.compile(r"Microsoft\.AspNetCore"), CS_EXT):
            return "aspnet-core"
        return ""
    return ""


def _node_dependencies(index: SourceIndex) -> set[str]:
    names: set[str] = set()
    for path in sorted(p for p in index.all_paths if _basename(p) == "package.json"):
        data = _load_json(index, path)
        if not isinstance(data, dict):
            continue
        for section in ("dependencies", "devDependencies"):
            group = data.get(section)
            if isinstance(group, dict):
                names.update(str(k) for k in group)
    return names


def _load_json(index: SourceIndex, path: str):
    raw = index.view.read_text(path)
    if raw is None:
        return None
    try:
        return json.loads(raw)
    except json.JSONDecodeError:
        return None


def _py_dependency_names(index: SourceIndex) -> set[str]:
    names: set[str] = set()
    for path in sorted(p for p in index.all_paths if _basename(p) == "requirements.txt"):
        raw = index.view.read_text(path)
        if raw is None:
            continue
        for line in raw.splitlines():
            token = re.split(r"[=<>~!]", line.strip(), maxsplit=1)[0].strip()
            if token and not token.startswith(("#", "-", "[")):
                names.add(token.lower())
    return names


# ---------------------------------------------------------------------------
# 监听端口（构建/启动命令前解析，命令可引用实值）
# ---------------------------------------------------------------------------

def detect_port(index: SourceIndex, languages: list[str], framework: str) -> int:
    for lang in languages:
        port = _port_for_language(index, lang)
        if port is not None:
            return port
    if framework:
        return _FRAMEWORK_DEFAULT_PORT.get(framework, DEFAULT_PORT)
    for lang in languages:
        if lang in _FRAMEWORK_DEFAULT_PORT:
            return _FRAMEWORK_DEFAULT_PORT[lang]
    return DEFAULT_PORT


def _int(value: str | None) -> int | None:
    if value is None:
        return None
    digits = re.sub(r"^:+", "", value.strip())
    if re.fullmatch(r"\d{2,5}", digits):
        return int(digits)
    return None


def _port_for_language(index: SourceIndex, lang: str) -> int | None:
    if lang == "go":
        for sf in _sources(index, index.by_extension(*GO_EXT)):
            for pattern in (r'ListenAndServe\(\s*"([^"]*)"',
                            r'\bRun\(\s*"([^"]*)"', r'\bStart\(\s*"([^"]*)"',
                            r'Addr\s*:\s*"([^"]*)"'):
                match = re.search(pattern, sf.stripped)
                if match:
                    port = _int(match.group(1))
                    if port is not None:
                        return port
    if lang == "nodejs":
        for sf in _sources(index, index.by_extension(*TS_JS_EXT)):
            for pattern in (r"\.listen\(\s*(\d{2,5})",
                            r"\.listen\(\s*[^,()]+?,\s*(\d{2,5})",
                            r"\bport\s*=\s*[^;\n]*?\|\|\s*(\d{2,5})"):
                match = re.search(pattern, sf.stripped)
                if match:
                    return int(match.group(1))
    if lang == "python":
        for sf in _sources(index, index.by_extension(*PY_EXT)):
            for pattern in (r"uvicorn\.run\(\s*[^)]*?port\s*=\s*(\d{2,5})",
                            r"\.run\(\s*[^)]*?port\s*=\s*(\d{2,5})"):
                match = re.search(pattern, sf.stripped)
                if match:
                    return int(match.group(1))
    if lang == "java":
        for path in sorted(p for p in index.all_paths
                           if _basename(p) in ("application.properties", "application.yml", "application.yaml")):
            sf = index.get(path)
            if sf is None:
                continue
            if path.endswith(".properties"):
                match = re.search(r"server\.port\s*[:=]\s*(\d{2,5})", sf.stripped)
                if match:
                    return int(match.group(1))
            else:
                port = _yaml_scoped_port(sf.stripped)
                if port is not None:
                    return port
    if lang == "rust":
        for sf in _sources(index, index.by_extension(*RS_EXT)):
            for pattern in (r'\bbind\(\s*"[^"]*?:(\d{2,5})"',
                            r"\bbind\(\s*\([^()]*?,\s*(\d{2,5})\s*\)"):
                match = re.search(pattern, sf.stripped)
                if match:
                    return int(match.group(1))
    if lang == "dotnet":
        for sf in _sources(index, index.by_extension(*CS_EXT)):
            for pattern in (r'UseUrls\(\s*"[^"]*?:(\d{2,5})"',
                            r"\.listen\(\s*[^()]*?,\s*(\d{2,5})\)"):
                match = re.search(pattern, sf.stripped)
                if match:
                    return int(match.group(1))
    return None


def _yaml_scoped_port(text: str) -> int | None:
    """YAML ``server:`` 块下的 ``port:`` 值（避免误吃 datasource 端口）。"""
    lines = text.splitlines()
    for i, line in enumerate(lines):
        if re.match(r"^server:\s*$", line):
            for j in range(i + 1, len(lines)):
                child = lines[j]
                if not child.strip():
                    continue
                indent = len(child) - len(child.lstrip(" "))
                if indent == 0:
                    break
                match = re.match(r"^\s*port\s*:\s*(\d{2,5})\s*$", child)
                if match:
                    return int(match.group(1))
    return None


# ---------------------------------------------------------------------------
# 构建/启动命令
# ---------------------------------------------------------------------------

def build_and_start_commands(index: SourceIndex, languages: list[str], framework: str,
                             port: int) -> tuple[str, str]:
    for lang in languages:
        if lang == "go":
            return _go_commands(index)
        if lang == "nodejs":
            return _node_commands(index)
        if lang == "python":
            return _python_commands(index, framework, port)
        if lang == "java":
            return _java_commands(index)
        if lang == "rust":
            return _rust_commands(index)
        if lang == "dotnet":
            return _dotnet_commands(index)
    return "", ""


def _go_commands(index: SourceIndex) -> tuple[str, str]:
    main_files = sorted(index.by_extension(*GO_EXT))
    cmd_dirs = [p for p in main_files if re.match(r"^cmd/[^/]+/main\.go$", p)]
    chosen: str | None = None
    if "cmd/app/main.go" in cmd_dirs:
        chosen = "cmd/app/main.go"
    elif cmd_dirs:
        chosen = cmd_dirs[0]
    elif "main.go" in main_files:
        chosen = "main.go"
    if chosen is None:
        return "go build ./...", "go run ."
    pkg = "./" + chosen.rsplit("/main.go", 1)[0] if "/" in chosen else "."
    build = f"CGO_ENABLED=0 go build -o /app/app {pkg}"
    sf = index.get(chosen)
    uses_subcommands = sf is not None and "os.Args" in sf.stripped and '"serve"' in sf.stripped
    start = "/app/app serve" if uses_subcommands else "/app/app"
    return build, start


def _node_commands(index: SourceIndex) -> tuple[str, str]:
    metadata = _primary_package_json(index)
    scripts = metadata.get("scripts") if isinstance(metadata, dict) and isinstance(metadata.get("scripts"), dict) else {}
    build = "npm run build" if "build" in scripts else "npm install --no-audit --no-fund"
    start = str(scripts.get("start") or "npm run start")
    return build, start


def _primary_package_json(index: SourceIndex) -> dict:
    candidates = sorted(p for p in index.all_paths if _basename(p) == "package.json")
    if not candidates:
        return {}
    root_first = sorted(candidates, key=lambda p: (p.count("/"), p))
    data = _load_json(index, root_first[0])
    return data if isinstance(data, dict) else {}


def _python_commands(index: SourceIndex, framework: str, port: int) -> tuple[str, str]:
    paths = index.all_paths
    if any(_basename(p) == "requirements.txt" for p in paths):
        build = "pip install -r requirements.txt"
    elif any(_basename(p) == "pyproject.toml" for p in paths):
        build = "pip install ."
    else:
        build = ""
    if framework == "fastapi":
        for path in sorted(index.by_extension(*PY_EXT)):
            sf = index.get(path)
            if sf is not None and "uvicorn.run(" in sf.stripped:
                module = path[:-len(".py")].replace("/", ".")
                return build, f"uvicorn {module}:app --host 0.0.0.0 --port {port}"
    if framework == "flask":
        for path in sorted(index.by_extension(*PY_EXT)):
            sf = index.get(path)
            if sf is not None and re.search(r"Flask\s*\(\s*__name__", sf.stripped):
                module = path[:-len(".py")].replace("/", ".")
                return build, f"gunicorn {module}:app --bind 0.0.0.0:{port}"
    if framework == "django":
        if any(_basename(p) == "manage.py" for p in paths):
            return build, f"python manage.py runserver 0.0.0.0:{port}"
    if "main.py" in paths:
        return build, "python main.py"
    return build, ""


def _java_commands(index: SourceIndex) -> tuple[str, str]:
    if any(_basename(p) == "pom.xml" for p in index.all_paths):
        return "mvn -B -DskipTests clean package", "java -jar target/*.jar"
    return "./gradlew build -x test", "java -jar build/libs/*.jar"


def _rust_commands(index: SourceIndex) -> tuple[str, str]:
    raw = next((index.view.read_text(p) or "" for p in sorted(index.all_paths)
                if _basename(p) == "Cargo.toml"), "")
    bin_match = re.search(r'\[\[bin\]\][^\[]*?name\s*=\s*"([^"\]]+)"', raw, re.S)
    if bin_match:
        name = bin_match.group(1)
    else:
        package_match = re.search(r'^\s*name\s*=\s*"([^"]+)"', raw, re.M)
        name = package_match.group(1) if package_match else "app"
    return "cargo build --release", f"./target/release/{name}"


def _dotnet_commands(index: SourceIndex) -> tuple[str, str]:
    projects = sorted(p for p in index.all_paths if p.endswith(".csproj"))
    if not projects:
        return "dotnet publish -c Release -o out", ""
    project = projects[0]
    raw = index.view.read_text(project) or ""
    match = re.search(r"<AssemblyName>\s*([^<]+?)\s*</AssemblyName>", raw)
    assembly = match.group(1) if match else _basename(project).rsplit(".csproj", 1)[0]
    return "dotnet publish -c Release -o out", f"dotnet out/{assembly}.dll"


def _sources(index: SourceIndex, paths: list[str]) -> list[SourceFile]:
    collected = []
    for path in sorted(paths):
        sf = index.get(path)
        if sf is not None:
            collected.append(sf)
    return collected
