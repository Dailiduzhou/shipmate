"""Docker / compose black-box driver helpers.

The suites talk to containers purely through the Docker CLI (exactly how
cmd/deployer does) and psql *inside* the PostgreSQL container — the host
needs no postgres client installed.
"""

from __future__ import annotations

import json
import re
import time
import urllib.request
from pathlib import Path
from typing import Any, Optional

from . import canary
from .config import Config
from .process import ProcResult, run


def docker_run(cfg: Config, *args: str, timeout: int = 120,
               check: bool = False, env: Optional[dict] = None) -> ProcResult:
    return run(["docker", *args], timeout=timeout, check=check, env=env)


def compose_run(cfg: Config, compose_file: Path, *args: str, timeout: int = 300,
                env: Optional[dict] = None, cwd: Optional[Path] = None) -> ProcResult:
    """`docker compose -f <file> ...` with env substitution vars."""
    merged = {k: str(v) for k, v in (env or {}).items()}
    cmd = ["docker", "compose", "-f", str(compose_file), *args]
    cli_env = dict(merged)
    return run(cmd, timeout=timeout, env=cli_env, cwd=str(cwd) if cwd else None)


def inspect_json(name_or_id: str) -> Optional[dict]:
    result = run(["docker", "inspect", str(name_or_id)], timeout=30)
    if not result.ok or not result.stdout.strip():
        return None
    try:
        data = json.loads(result.stdout)
        return data[0] if isinstance(data, list) else data
    except json.JSONDecodeError:
        return None


def running_containers(prefix: str = "") -> list[dict]:
    args = ["docker", "ps", "--format", "{{json .}}"]
    if prefix:
        args += ["--filter", f"name={prefix}"]
    result = run(args, timeout=30)
    out = []
    for line in (result.stdout or "").splitlines():
        line = line.strip()
        if not line:
            continue
        try:
            out.append(json.loads(line))
        except json.JSONDecodeError:
            continue
    return out


def container_running(name: str) -> bool:
    r = run(["docker", "inspect", "-f", "{{.State.Running}}", name], timeout=20)
    return r.ok and r.stdout.strip().lower() == "true"


def container_started_at(name: str) -> str:
    r = run(["docker", "inspect", "-f", "{{.State.StartedAt}}", name], timeout=20)
    return r.stdout.strip() if r.ok else ""


def container_for_port(port: int) -> Optional[str]:
    """Locate the container publishing 127.0.0.1:<port> (fixed slot ports)."""
    for c in running_containers():
        data = inspect_json(c.get("ID") or c.get("Names", ""))
        if not data:
            continue
        ports = (data.get("HostConfig") or {}).get("PortBindings") or {}
        for bindings in ports.values() or []:
            if not bindings:
                continue
            for b in bindings:
                if b.get("HostPort") == str(port):
                    return data.get("Name", "").lstrip("/") or c.get("Names")
    return None


def oom_killed(name_or_id: str) -> bool:
    r = run(["docker", "inspect", "-f", "{{.State.OOMKilled}}", name_or_id], timeout=20)
    return r.ok and r.stdout.strip().lower() == "true"


def image_exists(ref: str) -> bool:
    return run(["docker", "image", "inspect", ref], timeout=30).ok


def build_image(context_dir: Path, tag: str, dockerfile: str = "Dockerfile",
                args: Optional[dict[str, str]] = None,
                buildargs: Optional[dict[str, str]] = None,
                timeout: int = 1800) -> ProcResult:
    cmd = ["docker", "build", "-f", str(Path(context_dir) / dockerfile), "-t", tag]
    for k, v in (args or {}).items():
        cmd += ["--build-arg", f"{k}={v}"]
    if buildargs:
        for k, v in buildargs.items():
            cmd += ["--build-arg", f"{k}={v}"]
    cmd.append(str(context_dir))
    return run(cmd, timeout=timeout)


def push_image(ref: str, timeout: int = 600) -> tuple[ProcResult, str]:
    """Push and extract the resulting `sha256:` digest."""
    result = run(["docker", "push", ref], timeout=timeout)
    if not result.ok:
        return result, ""
    digest = ""
    m = re.search(r"digest:\s*(sha256:[0-9a-f]{64})", result.stdout)
    if m:
        digest = m.group(1)
    else:
        inspect = run(["docker", "inspect", "-f", "{{json .RepoDigests}}", ref], timeout=30)
        m2 = re.search(r"sha256:([0-9a-f]{64})", inspect.stdout)
        if m2:
            digest = "sha256:" + m2.group(1)
    return result, digest


def pull_image(ref: str, timeout: int = 900) -> ProcResult:
    return run(["docker", "pull", ref], timeout=timeout)


def run_detached(cfg: Config, name: str, image: str,
                 cmd_extra: Optional[list] = None,
                 env: Optional[dict] = None,
                 network: Optional[str] = None,
                 ports: Optional[dict[str, int]] = None,
                 mem_limit: Optional[str] = None,
                 volumes: Optional[list[str]] = None,
                 entrypoint: Optional[str] = None,
                 restart: str = "no") -> ProcResult:
    args = ["run", "-d", "--rm=false", "--name", name,
            "--restart", restart]
    if network:
        args += ["--network", network]
    if entrypoint:
        args += ["--entrypoint", entrypoint]
    for k, v in (env or {}).items():
        args += ["-e", f"{k}={v}"]
    for host_port, container_port in (ports or {}).items():
        args += ["-p", f"{host_port}:{container_port}"]
    if mem_limit:
        args += ["--memory", mem_limit]
    for v in (volumes or []):
        args += ["-v", v]
    # docker CLI grammar: IMAGE comes before the container command.
    args.append(image)
    if cmd_extra:
        args += cmd_extra
    return docker_run(cfg, *args, timeout=120)


def remove_container(name: str, force: bool = True, timeout: int = 90,
                     *, anonymous_volumes: bool = False) -> ProcResult:
    args = ["rm"] + (["-f"] if force else [])
    if anonymous_volumes:
        args.append("-v")
    args.append(str(name))
    return run(["docker", *args], timeout=timeout)


def rm_containers(cfg: Config, names: list[str], timeout: int = 120) -> ProcResult:
    args = ["rm", "-f", *[n for n in names if n]]
    return docker_run(cfg, *args, timeout=timeout)


def docker_history(ref: str) -> str:
    r = run(["docker", "history", "--no-trunc", "--format",
             "{{.CreatedBy}} {{.CreatedBy}}", ref], timeout=60)
    # --format only exposes CreatedBy; grab raw table instead
    r2 = run(["docker", "history", "--no-trunc", ref], timeout=60)
    return r2.stdout if r2.ok else r.stdout


# ---------------------------------------------------------------------------
# PostgreSQL via the running PG container (three-account model mirrors the
# bootstrap.sh provisions: app_rw / app_migrator / app_backup).
# ---------------------------------------------------------------------------

def psql(cfg: Config, sql: str, *, db: Optional[str] = None,
         user: Optional[str] = None, password: Optional[str] = None,
         container: Optional[str] = None, timeout: int = 60) -> ProcResult:
    container = container or cfg.docker.pg_container
    args = ["exec", "-i"]
    if password is not None:
        args += ["-e", f"PGPASSWORD={password}"]
    # VERBOSITY=verbose 让 psql 在 stderr 里带上 SQLSTATE（42501 判定依赖它）。
    args += [container, "psql", "-v", "ON_ERROR_STOP=1", "-v", "VERBOSITY=verbose", "-X",
             # tuples-only + unaligned: every caller parses single scalar
             # answers (`endswith("1")`, rolname regex) off stdout.
             "-tA"]
    if user:
        args += ["-U", user]
    if db:
        args += ["-d", db]
    args += ["-c", sql]
    return docker_run(cfg, *args, timeout=timeout)


def psql_superuser(cfg: Config, sql: str, db: str = "postgres",
                   container: Optional[str] = None) -> ProcResult:
    return psql(cfg, sql, db=db, user=cfg.docker.pg_super_user,
                password=cfg.docker.pg_super_password, container=container)


def pg_sqlstate(result: ProcResult) -> str:
    """提取 SQLSTATE：兼容 psql `\\errverbose` 的 `SQLSTATE xxxxx` 与
    `-v VERBOSITY=verbose` 的 `ERROR:  42501: ...` 两种形态。"""
    stderr = result.stderr or ""
    m = re.search(r"SQLSTATE\s+(\w+)", stderr)
    if m:
        return m.group(1)
    m = re.search(r"ERROR:\s+([0-9A-Z]{5}):", stderr)
    return m.group(1) if m else ""


# ---------------------------------------------------------------------------
# Image-surface canary scan (SEC06)
# ---------------------------------------------------------------------------

def scan_image_layers(cfg: Config, image_ref: str, workdir: Path) -> dict:
    """Full-layer scan of an image: `docker save` (uncompressed tar stream
    whose bytes contain every layer file verbatim) + docker history +
    image inspect env/config. Canary hits must be 0 on each surface."""
    workdir.mkdir(parents=True, exist_ok=True)
    tar_path = workdir / "image.tar"
    save = run(["docker", "save", "-o", str(tar_path), image_ref], timeout=600)
    surfaces: list[dict] = []
    if save.ok and tar_path.exists():
        data = tar_path.read_bytes()
        surfaces.append({"surface": "image-layers+layer-tars", "text": data})
        # tag the evidence copy for the run
    else:
        surfaces.append({"surface": "image-layers+layer-tars",
                         "text": save.stdout + save.stderr, "_missing": not save.ok})
    hist = docker_history(image_ref)
    surfaces.append({"surface": "docker-history", "text": hist})
    insp = run(["docker", "image", "inspect", image_ref], timeout=60)
    surfaces.append({"surface": "image-inspect-config", "text": insp.stdout})
    return canary.summary_report(surfaces)


# ---------------------------------------------------------------------------
# Local registry (acceptance stage only)
# ---------------------------------------------------------------------------

def registry_reachable(cfg: Config, timeout: float = 5.0) -> bool:
    try:
        with urllib.request.urlopen(f"http://{cfg.docker.registry}/v2/", timeout=timeout) as r:
            return r.status in (200, 401)
    except Exception:  # noqa: BLE001
        return False


def registry_manifest_exists(cfg: Config, digest: str,
                             image_name: Optional[str] = None) -> bool:
    repository = (image_name or cfg.docker.app_image_name).split("/", 1)[1]
    request = urllib.request.Request(
        f"http://{cfg.docker.registry}/v2/{repository}/manifests/{digest}",
        headers={"Accept": ", ".join((
            "application/vnd.oci.image.index.v1+json",
            "application/vnd.oci.image.manifest.v1+json",
            "application/vnd.docker.distribution.manifest.list.v2+json",
            "application/vnd.docker.distribution.manifest.v2+json",
        ))})
    try:
        with urllib.request.urlopen(request, timeout=10) as response:
            return response.status == 200
    except Exception:  # noqa: BLE001
        return False


def start_local_registry(cfg: Config) -> ProcResult:
    name = "shipmate-acceptance-registry"
    if container_running(name):
        return run(["true"])
    return docker_run(cfg, "run", "-d", "--rm", "--name", name,
                      "-p", "127.0.0.1:5000:5000", "registry:2",
                      timeout=180)


def wait_healthy_container(name: str, timeout: float = 60.0) -> bool:
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        r = run(["docker", "inspect", "-f", "{{.State.Health.Status}}", name], timeout=20)
        if r.ok and r.stdout.strip() == "healthy":
            return True
        r2 = run(["docker", "inspect", "-f", "{{.State.Running}}", name], timeout=20)
        if r2.ok and r2.stdout.strip().lower() == "true" and "Health" not in (r.stdout or ""):
            time.sleep(1)
            continue
        time.sleep(1)
    return False
