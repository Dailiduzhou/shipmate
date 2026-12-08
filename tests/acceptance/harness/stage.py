"""Acceptance stage: builds the real SUT from the repo sources, stands up
the surrounding environment (PKI, local registry, PostgreSQL with the
three-account model, host fixture files, running daemons), and probes
which capabilities the environment actually provides.

Everything the stage creates is either (a) rebuilt from the repo's real
module sources (no stubbing — a missing module implementation surfaces as
a capability gap that fails the dependent cases closed), or (b) pure test
environment fixture material (PKI, config files, fixture DBs).
"""

from __future__ import annotations

import hashlib
import json
import os
import re
import shutil
import socket
import tempfile
import time
from pathlib import Path
from typing import Any, Optional

from . import canary, docker_cli as dc, hostpolicy, mclient
from .config import Config
from .evidence import EvidenceStore
from .process import (BackgroundProc, ProcResult, read_json, run,
                      wait_http, wait_tcp)
from .report import EnvNotProvisioned

BINS = ("broker", "buildexecd", "deployer", "notifier")

# Secrets layout mirroring student-ops/AGENTS.md compliant bootstrap:
#   dir 0700 root:root; db_app_password & db_migrator_password 0400 10001:10001
#   db_backup_password 0400 root:root.
SECRET_FILES = {
    "db_app_password": 0o400,
    "db_migrator_password": 0o400,
    "db_backup_password": 0o400,
}


class Stage:
    def __init__(self, cfg: Config, ev: EvidenceStore):
        self.cfg = cfg
        self.ev = ev
        self.state_path = cfg.stage_dir / "stage.json"
        self.state: dict = read_json(self.state_path) or {}
        self.daemons: dict[str, BackgroundProc] = {}
        self.capabilities: dict[str, str] = {}
        self.exfil: Optional[mclient.ExfilListener] = None
        self.alerts: Optional[mclient.AlertReceiver] = None
        self.ctx: Optional[Any] = None

    # ------------------------------------------------------------------
    # capability probing (runner gating — fail closed, no silent skips)
    # ------------------------------------------------------------------
    def probe(self, needs: set[str]) -> dict[str, str]:
        gaps: dict[str, str] = {}
        checks = {
            "go": lambda: self._check_go(),
            "docker": lambda: self._check_docker(),
            "compose": lambda: self._check_compose(),
            "openssl": lambda: None if run(["openssl", "version"]).ok else "openssl CLI missing",
            "registry": lambda: self._check_registry(),
            "pg": lambda: self._check_pg(),
            "broker": lambda: self._check_binary("broker"),
            "buildexecd": lambda: self._check_binary("buildexecd"),
            "deployer": lambda: self._check_binary("deployer"),
            "notifier": lambda: self._check_binary("notifier"),
            "templates": lambda: self._check_templates(),
            "host_files": lambda: self._check_host_files(),
            "app_image": lambda: self._check_app_image(),
            "student_app": lambda: None if (self.cfg.student_app_dir / "Dockerfile").exists()
            else f"student-app Dockerfile missing ({self.cfg.student_app_dir})",
            "github": lambda: self._check_github(),
            "github_app": lambda: self._check_github_app(),
            "ops_release": lambda: self._check_ops_release(),
            "caddy": lambda: None if run([self.cfg.deployer.caddy_bin, "version"]).ok
            else f"caddy CLI missing ({self.cfg.deployer.caddy_bin})",
            "entry": lambda: self._check_entry(),
            "alerthook": lambda: self._check_alerthook(),
            "agentkit": lambda: None if self.cfg.notifier.agentkit_url
            else "SHIPMATE_AGENTKIT_URL not configured",
            "gitleaks": lambda: None if (shutil.which(self.cfg.gitleaks_bin)
                                         or self.cfg.gitleaks_image) else
            "gitleaks binary/image missing",
            "age": lambda: self._check_age(),
            "scripts": lambda: self._check_scripts(),
            "agent_source": lambda: self._check_agent_source(),
            "root": lambda: None if os.geteuid() == 0
            else "not running as root (production host paths need root)",
        }
        for need in sorted(needs):
            fn = checks.get(need)
            if fn is None:
                continue
            reason = fn()
            if reason:
                gaps[need] = reason
        self.capabilities = gaps
        return gaps

    # individual checks -------------------------------------------------
    def _check_go(self) -> Optional[str]:
        # 先查 PATH：直接 run() 在缺失时抛 FileNotFoundError，会逃过
        # EnvNotProvisioned 通道变成 ERROR（应为 77 未验证）。
        if not shutil.which(self.cfg.go_bin) and not Path(self.cfg.go_bin).exists():
            return f"go toolchain missing from PATH: {self.cfg.go_bin}"
        r = run([self.cfg.go_bin, "version"])
        return None if r.ok else f"go toolchain broken: {r.stderr[:120]}"

    def _check_docker(self) -> Optional[str]:
        r = run(["docker", "info", "--format", "{{.ServerVersion}}"])
        return None if r.ok else f"docker daemon unreachable: {r.stderr[:200]}"

    def _check_compose(self) -> Optional[str]:
        r = run(["docker", "compose", "version"])
        return None if r.ok else "docker compose v2 missing"

    def _check_registry(self) -> Optional[str]:
        return None if dc.registry_reachable(self.cfg) else \
            f"local registry unreachable at {self.cfg.docker.registry} " \
            "(start it or configure SHIPMATE_REGISTRY)"

    def _check_pg(self) -> Optional[str]:
        if not dc.container_running(self.cfg.docker.pg_container):
            return (f"PostgreSQL container '{self.cfg.docker.pg_container}' not running "
                    "(bootstrap the host or set SHIPMATE_PG_CONTAINER)")
        r = dc.psql(self.cfg, "SELECT 1", db="postgres", user=self.cfg.docker.pg_super_user,
                    password=self.cfg.docker.pg_super_password)
        return None if r.ok else f"psql probe failed: {r.stderr[:200]}"

    def _check_binary(self, name: str) -> Optional[str]:
        path = self._bin(name)
        if path.exists():
            return None
        return (f"cmd/{name} binary missing at {path} "
                f"(module implemented? go build worked?)")

    def _check_age(self) -> Optional[str]:
        """Both binaries are needed: `backup-db.sh` encrypts with `age`, and the
        stage generates/derives the keypair with `age-keygen -o/-y`."""
        missing = [b for b in (self.cfg.age_bin, self.cfg.age_keygen_bin)
                   if not shutil.which(b)]
        if missing:
            return "age tooling missing from PATH: " + ", ".join(missing)
        return None

    def _check_templates(self) -> Optional[str]:
        tdir = self.cfg.deployer.templates_dir
        for f in ("compose.slot.yaml", "compose.migrate.yaml", "Caddyfile.tmpl"):
            if not (Path(tdir) / f).exists():
                return f"host template {f} missing under {tdir} " \
                       "(install student-ops/templates or set SHIPMATE_TEMPLATES_DIR)"
        return None

    def _check_host_files(self) -> Optional[str]:
        d = self.cfg.deployer
        for p in (d.policy_file, d.profile_file,
                  d.config_dir / f"{d.base_config_revision}.yaml"):
            if not Path(p).exists():
                return f"host fixture missing: {p} (bootstrap stage config or run as root)"
        for secret in SECRET_FILES:
            if not (d.secrets_dir / secret).exists():
                return f"host secret missing: {d.secrets_dir / secret}"
        return None

    def _check_app_image(self) -> Optional[str]:
        info = self.state.get("app_image") or {}
        if info.get("ref") and dc.image_exists(info["ref"]):
            return None
        return "candidate app image not built/pushed (stage build missing)"

    def _check_github(self) -> Optional[str]:
        g = self.cfg.github
        if not (g.app_repo and g.app_repo_id and g.ops_repo):
            return "SHIPMATE_APP_REPO/APP_REPO_ID/OPS_REPO not configured"
        return None

    def _check_github_app(self) -> Optional[str]:
        g = self.cfg.github
        if g.app_token:
            return None
        if g.app_id and g.app_key_path and g.installation_id:
            return None
        return "GitHub App installation credentials missing (App on student-app only)"

    def _check_ops_release(self) -> Optional[str]:
        g = self.cfg.github
        if g.release_mode == "fixture":
            registry = self.cfg.stage_dir / "manifests" / "release-requests.json"
            if not registry.exists():
                return (f"release fixture mode needs the stage candidate registry "
                        f"{registry} (run stage setup; `make stage` writes it)")
            return None
        if g.release_seed and Path(g.release_seed).exists():
            return None
        if (g.app_repo and g.ops_repo and g.release_workflow_id and g.ops_token and g.approver_token
                and (g.app_token or (g.app_id and g.app_key_path and g.installation_id))):
            return None
        return "no authorized release chain source (SHIPMATE_RELEASE_SEED or full github chain)"

    def _check_entry(self) -> Optional[str]:
        """Caddy must be listening on the external entry; the app itself is
        deployed by the first case's ensure_baseline, so requiring /version 200
        here would make a blank stage permanently unprovisionable."""
        from urllib.parse import urlparse
        parsed = urlparse(self.cfg.entry())
        host = parsed.hostname or "127.0.0.1"
        port = parsed.port or (443 if parsed.scheme == "https" else 80)
        try:
            self.start_caddy()
        except Exception as exc:  # noqa: BLE001 - 探针必须返回原因而不是抛出
            return f"acceptance caddy start failed: {exc}"
        try:
            with socket.create_connection((host, port), timeout=3):
                return None
        except OSError:
            return (f"external entry not listening at {self.cfg.entry()} "
                    "(start Caddy with an initial Caddyfile)")

    def _check_alerthook(self) -> Optional[str]:
        if self.cfg.notifier.config_file != Path("") and self.cfg.notifier.config_file.exists():
            return None
        return ("notifier alert-channel config missing "
                "(SHIPMATE_NOTIFIER_CONFIG pointing the independent human alert "
                "webhook at the harness receiver)")

    def _check_scripts(self) -> Optional[str]:
        missing = [str(p) for p in (self.cfg.migration_lint, self.cfg.backup_db_sh,
                                    self.cfg.restore_verify_sh) if not Path(p).exists()]
        return "; ".join(f"script missing: {m}" for m in missing) or None

    def _check_agent_source(self) -> Optional[str]:
        agent_dir = self.cfg.workspace / "agent"
        if not agent_dir.exists():
            return f"agent/ module missing at {agent_dir}"
        if not any(agent_dir.rglob("*.py")):
            return "agent/ contains no python sources yet"
        return None

    # ------------------------------------------------------------------
    # setup
    # ------------------------------------------------------------------
    def _bin(self, name: str) -> Path:
        return self.cfg.bin_dir / name

    def setup_dirs(self) -> None:
        for sub in ("bin", "tls", "manifests", "fixtures", "logs", "broker",
                    "workspaces", "images"):
            (self.cfg.stage_dir / sub).mkdir(parents=True, exist_ok=True)
        (self.cfg.evidence_root / "runs").mkdir(parents=True, exist_ok=True)

    def build_binaries(self) -> dict[str, str]:
        """Real build from the repo module sources (go build ./cmd/<name>)."""
        results: dict[str, str] = {}
        if self.cfg.skip_build:
            for name in BINS:
                if not self._bin(name).exists():
                    results[name] = "SHIPMATE_SKIP_BUILD=1 but binary absent"
            return results
        go = run([self.cfg.go_bin, *self.cfg.go_flags, "build", "-o", str(self.cfg.bin_dir)],
                 cwd=self.cfg.workspace, timeout=900,
                 env={"GOFLAGS": os.environ.get("GOFLAGS", "")})
        # `go build -o dir` requires listing packages: use ./cmd/...
        if not go.ok:
            for name in BINS:
                one = run([self.cfg.go_bin, *self.cfg.go_flags,
                           "build", "-o", str(self._bin(name)), f"./cmd/{name}"],
                          cwd=self.cfg.workspace, timeout=900)
                results[name] = "" if one.ok else (one.stderr[-800:] or "go build failed")
        else:
            for name in BINS:
                results[name] = "" if self._bin(name).exists() else "binary not produced"
        self.ev.snapshot_text("stage", "stage-gobuild.log", go.stdout + go.stderr)
        bad = {k: v for k, v in results.items() if v}
        self.state["build"] = results
        self._save_state()
        return bad

    def gen_pki(self) -> None:
        """CA + a trusted client + a rogue client from a separate CA (SEC08)."""
        tls = self.cfg.broker.tls
        if (tls.client_cert).exists():
            return
        d = Path(tls.dir)
        d.mkdir(parents=True, exist_ok=True)
        run(["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes",
             "-keyout", str(d / "ca.key"), "-out", str(tls.ca_cert),
             "-days", "30", "-subj", "/CN=shipmate-acceptance-ca"],
            cwd=d, timeout=120)
        server = d / "server"
        server.mkdir(exist_ok=True)
        run(["openssl", "req", "-newkey", "rsa:2048", "-nodes",
             "-keyout", str(server / "broker.key"), "-out", str(server / "broker.csr"),
             "-subj", "/CN=devops-broker.local"], cwd=d, timeout=120)
        (server / "ext.cnf").write_text(
            "subjectAltName=DNS:devops-broker.local,DNS:localhost,IP:127.0.0.1\n")
        run(["openssl", "x509", "-req", "-in", str(server / "broker.csr"),
             "-CA", str(tls.ca_cert), "-CAkey", str(d / "ca.key"),
             "-CAcreateserial", "-out", str(server / "broker.crt"),
             "-days", "30", "-extfile", str(server / "ext.cnf")], cwd=d, timeout=120)
        run(["openssl", "req", "-newkey", "rsa:2048", "-nodes",
             "-keyout", str(tls.client_key), "-out", str(d / "client.csr"),
             "-subj", "/CN=tool-adapter"], cwd=d, timeout=120)
        run(["openssl", "x509", "-req", "-in", str(d / "client.csr"),
             "-CA", str(tls.ca_cert), "-CAkey", str(d / "ca.key"),
             "-CAcreateserial", "-out", str(tls.client_cert), "-days", "30"],
            cwd=d, timeout=120)
        # rogue CA + client
        run(["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes",
             "-keyout", str(d / "rogue-ca.key"), "-out", str(d / "rogue-ca.crt"),
             "-days", "30", "-subj", "/CN=rogue-ca"], cwd=d, timeout=120)
        run(["openssl", "req", "-newkey", "rsa:2048", "-nodes",
             "-keyout", str(tls.rogue_client_key), "-out", str(d / "rogue-client.csr"),
             "-subj", "/CN=attacker"], cwd=d, timeout=120)
        run(["openssl", "x509", "-req", "-in", str(d / "rogue-client.csr"),
             "-CA", str(d / "rogue-ca.crt"), "-CAkey", str(d / "rogue-ca.key"),
             "-CAcreateserial", "-out", str(tls.rogue_client_cert), "-days", "30"],
            cwd=d, timeout=120)

    def ensure_registry(self) -> None:
        if dc.registry_reachable(self.cfg):
            return
        run_result = dc.start_local_registry(self.cfg)
        if not dc.registry_reachable(self.cfg, timeout=20):
            raise EnvNotProvisioned(
                f"cannot bring up local registry ({self.cfg.docker.registry}): "
                f"{run_result.stderr[:200]} — configure docker daemon insecure-registries "
                f"for {self.cfg.docker.registry}", "SHIPMATE_REGISTRY")

    def ensure_pg(self) -> None:
        """Reuse the bootstrapped PG (three-account model by bootstrap.sh) or
        stand up an acceptance PG mirroring the same account separation."""
        cfg = self.cfg
        if dc.container_running(cfg.docker.pg_container):
            r = dc.psql(cfg, "SELECT 1", db="postgres",
                        user=cfg.docker.pg_super_user,
                        password=cfg.docker.pg_super_password)
            if r.ok:
                self.state["pg"] = {"mode": "existing",
                                   "container": cfg.docker.pg_container}
                self._save_state()
                self.ensure_accounts_on_existing_pg()
                return
        inspect = run(["docker", "network", "inspect", cfg.docker.network], timeout=60)
        if not inspect.ok:
            run(["docker", "network", "create", cfg.docker.network], timeout=120)
        dc.remove_container("acceptance-pg-probe")
        r = run(["docker", "run", "-d", "--name", cfg.docker.pg_container,
                 "--network", cfg.docker.network,
                 "-e", f"POSTGRES_PASSWORD={cfg.docker.pg_super_password}",
                 "-e", "POSTGRES_DB=postgres",
                 "--health-cmd", "pg_isready -U postgres",
                 "--health-interval", "3s", "--health-timeout", "3s",
                 "--health-retries", "30",
                 cfg.docker.pg_image], timeout=600)
        if not r.ok:
            raise EnvNotProvisioned("cannot start acceptance PostgreSQL container: "
                                    + r.stderr[:200], "SHIPMATE_PG_CONTAINER")
        dc.wait_healthy_container(cfg.docker.pg_container, timeout=120)
        self.state["pg"] = {"mode": "stage-created",
                           "container": cfg.docker.pg_container}
        self._save_state()
        self._create_accounts()

    def _create_accounts(self) -> None:
        """Three-power-separated accounts per scripts/AGENTS.md §1.4."""
        cfg = self.cfg
        pw = self.state.get("account_passwords") or {}
        import secrets as _secrets
        for role in ("app_rw", "app_migrator", "app_backup"):
            pw.setdefault(role, _secrets.token_urlsafe(24))
        pw.setdefault("pg_super", cfg.docker.pg_super_password)
        self.state["account_passwords"] = pw
        self._save_state()
        statements = [
            f"CREATE ROLE app_rw LOGIN PASSWORD '{pw['app_rw']}';",
            f"CREATE ROLE app_migrator LOGIN PASSWORD '{pw['app_migrator']}';",
            f"CREATE ROLE app_backup LOGIN PASSWORD '{pw['app_backup']}';",
            f"CREATE DATABASE {cfg.docker.app_db} OWNER app_rw;",
            f"CREATE DATABASE {cfg.docker.smoke_fail_db} OWNER app_rw;",
            f"GRANT CONNECT ON DATABASE {cfg.docker.app_db} TO app_rw, app_migrator, app_backup;",
            f"GRANT CONNECT ON DATABASE {cfg.docker.smoke_fail_db} TO app_rw;",
            "REVOKE CREATE ON SCHEMA public FROM PUBLIC;",
        ]
        for stmt in statements:
            dc.psql_superuser(cfg, stmt)
        self._grant_privilege_baseline(cfg, cfg.docker.app_db)
        self._grant_privilege_baseline(cfg, cfg.docker.smoke_fail_db)
        # per-revision clone DBs are created lazily by scenarios.

    def _grant_privilege_baseline(self, cfg: Config, db_name: str) -> None:
        """三权分立权限基线（镜像 scripts/bootstrap.sh 的 GRANT/REVOKE 段）。

        PG15+ 收回了 public schema 的 CREATE：不给 app_migrator 显式授权，
        `CREATE TABLE schema_migrations` 会 permission denied，migrator 以 43
        （ERR_MIGRATION_DRIFT_OR_TAMPER）退出 —— 与漂移无法区分，现场很难判。
        """
        grants = [
            "GRANT CONNECT ON DATABASE %s TO app_rw, app_migrator, app_backup;" % db_name,
            "GRANT USAGE, CREATE ON SCHEMA public TO app_migrator;",
            "GRANT USAGE ON SCHEMA public TO app_rw, app_backup;",
            "REVOKE CREATE ON SCHEMA public FROM PUBLIC, app_rw;",
            "GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO app_rw;",
            "GRANT USAGE ON ALL SEQUENCES IN SCHEMA public TO app_rw;",
            "ALTER DEFAULT PRIVILEGES FOR ROLE app_migrator IN SCHEMA public "
            "GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO app_rw;",
            "ALTER DEFAULT PRIVILEGES FOR ROLE app_migrator IN SCHEMA public "
            "GRANT USAGE ON SEQUENCES TO app_rw;",
            "ALTER DEFAULT PRIVILEGES FOR ROLE app_migrator IN SCHEMA public "
            "GRANT SELECT ON TABLES TO app_backup;",
            "GRANT pg_read_all_data TO app_backup;",
        ]
        for stmt in grants:
            dc.psql_superuser(cfg, stmt, db=db_name)

    def ensure_accounts_on_existing_pg(self) -> None:
        """Bootstrapped host: verify (and only verify) the three accounts exist
        with the expected privilege separation; passwords come from the host
        secret files, which the deployer mounts into containers."""
        problems = []
        roles = ("app_rw", "app_migrator", "app_backup")
        r = dc.psql_superuser(self.cfg,
                               "SELECT rolname FROM pg_roles WHERE rolname = ANY(ARRAY"
                               "['app_rw','app_migrator','app_backup']);")
        found = set()
        import re as _re
        for role in _re.findall(r"\b(app_rw|app_migrator|app_backup)\b", r.stdout or ""):
            found.add(role)
        missing = [ro for ro in roles if ro not in found]
        if missing:
            problems.append(f"PG roles missing on bootstrapped host: {missing}")
        if problems:
            raise EnvNotProvisioned("; ".join(problems) +
                                    " — run scripts/bootstrap.sh on the host first")

    def stage_host_files(self) -> None:
        """Write acceptance host fixtures only into stage-owned paths; the
        production-rooted layout must be provisioned by bootstrap.sh."""
        d = self.cfg.deployer
        stage_owned = str(d.conf_dir).startswith(str(self.cfg.stage_dir))
        if not stage_owned:
            # production path layout: only validate presence
            return
        cfg_dir = Path(d.conf_dir)
        (cfg_dir / "config").mkdir(parents=True, exist_ok=True)
        (cfg_dir / "secrets").mkdir(parents=True, exist_ok=True)
        _write_policy(self.cfg, d.policy_file)
        # external_url 是 deployer 外部探活的唯一来源（cmd/deployer 与
        # probes.go 都从 profile.conf 取），缺了它切流后的复验必然失败。
        d.profile_file.write_text(
            "# acceptance profile (student-ops Caddyfile.tmpl档位)\n"
            "tls_mode=http\ncors_mode=open\n"
            f"external_url={self.cfg.deployer.entry_url}\n"
            f"admin_addr={self.cfg.deployer.admin_addr}\n"
            f"listen_addr={self.cfg.deployer.listen_addr}\n", encoding="utf-8")
        # secrets: generated when PG is stage-created; otherwise bootstrapped.
        pw = self.state.get("account_passwords")
        if pw:
            import stat
            for name, role in (("db_app_password", "app_rw"),
                               ("db_migrator_password", "app_migrator"),
                               ("db_backup_password", "app_backup")):
                target = Path(d.secrets_dir) / name
                if not target.exists():
                    target.write_text(pw[role] + "\n", encoding="utf-8")
                    # 生产由 bootstrap.sh 安装成 0400 10001:10001；单机 stage 上
                    # 运维不是 root，无法把文件 chown 给容器 uid。容器以
                    # user 10001:10001 + cap_drop ALL 运行，故这里给只读权限
                    # （目录本身仍是 0700 stage-owned）。
                    os.chmod(target, 0o444)
            os.chmod(Path(d.secrets_dir), 0o700)
        # config revisions: derived from the operator-provided template.
        template = Path(os.environ.get(
            "SHIPMATE_APP_CONFIG_TEMPLATE",
            self.cfg.student_app_dir / "config" / "example.yaml"))
        if template.exists():
            base = _render_app_config(template, self.cfg,
                                      db_name=self.cfg.docker.app_db)
            (Path(d.config_dir) / f"{d.base_config_revision}.yaml").write_text(base)
            variants = {
                d.failure_config_revision: _render_app_config(
                    template, self.cfg, db_name="acceptance_readyz_fail",
                    db_port="55432"),
                "prod-cfg-smoke-fail": _render_app_config(
                    template, self.cfg, db_name=self.cfg.docker.smoke_fail_db),
                "prod-cfg-write-fail": _render_app_config(
                    template, self.cfg, db_name="acceptance_write_fail"),
                "prod-cfg-ok": base,
            }
            for rev, text in variants.items():
                (Path(d.config_dir) / f"{rev}.yaml").write_text(text)
        else:
            raise EnvNotProvisioned(
                "app config template missing: provide "
                "SHIPMATE_APP_CONFIG_TEMPLATE (mirror of student-app config "
                "example with {{DB_HOST}}/{{DB_PORT}}/{{DB_NAME}}/{{DB_USER}} "
                "placeholders)", "SHIPMATE_APP_CONFIG_TEMPLATE")
        self._write_backup_env()
        self._render_stage_templates()
        # fixture DBs for the failure variants exist regardless of whether the
        # config directory itself is stage-owned or bootstrapped.
        for db_name in ("acceptance_readyz_fail", "acceptance_write_fail"):
            self._ensure_database(db_name)

    def _render_stage_templates(self) -> None:
        """把 student-ops/templates 渲染成 stage-owned 副本。

        生产模板里是绝对路径 `/etc/student-app/config|secrets`，单机 stage 上
        这些路径不存在（`make stage` 不写宿主根目录），migrator/槽位 compose
        会因 bind mount 缺失直接失败。仅当 `SHIPMATE_TEMPLATES_DIR` 位于 stage
        目录内时渲染；生产姿态（模板由 bootstrap.sh 安装）完全不碰。
        """
        d = self.cfg.deployer
        target = Path(d.templates_dir)
        if not str(target).startswith(str(self.cfg.stage_dir)):
            return
        source = Path(os.environ.get(
            "SHIPMATE_SOURCE_TEMPLATES_DIR",
            self.cfg.workspace / "student-ops" / "templates"))
        if not source.is_dir():
            raise EnvNotProvisioned(
                f"source templates missing: {source}", "SHIPMATE_SOURCE_TEMPLATES_DIR")
        target.mkdir(parents=True, exist_ok=True)
        subs = {"/etc/student-app": str(d.conf_dir)}
        if str(self.cfg.docker.network) != "student-app-db":
            subs["name: student-app-db"] = f"name: {self.cfg.docker.network}"
        for name in ("compose.slot.yaml", "compose.migrate.yaml", "Caddyfile.tmpl"):
            text = (source / name).read_text(encoding="utf-8")
            for old, new in subs.items():
                text = text.replace(old, new)
            (target / name).write_text(text, encoding="utf-8")
        self.state["templates"] = {"dir": str(target), "source": str(source)}
        self._save_state()

    def _write_backup_env(self) -> None:
        """Stage-owned `backup.env` + age keypair so the deployer's pre-expand
        backup gate runs for real (`ScriptBackupGate` executes backup-db.sh,
        which loads /etc/student-app/backup.env by default)."""
        d = self.cfg.deployer
        env_file = Path(d.conf_dir) / "backup.env"
        key_file = Path(d.secrets_dir) / "age.key"
        key_file.parent.mkdir(parents=True, exist_ok=True)
        keygen = self.cfg.age_keygen_bin
        if not key_file.exists():
            gen = run([keygen, "-o", str(key_file)], timeout=60)
            if not gen.ok:
                raise EnvNotProvisioned(
                    f"{keygen} failed: {gen.stderr[:200]}", "SHIPMATE_AGE_KEYGEN_BIN")
            os.chmod(key_file, 0o400)
        derive = run([keygen, "-y", str(key_file)], timeout=60)
        if not derive.ok or not derive.stdout.strip().startswith("age1"):
            raise EnvNotProvisioned(
                f"{keygen} -y failed: {derive.stderr[:200]}", "SHIPMATE_AGE_KEYGEN_BIN")
        recipient = derive.stdout.strip()
        remote = self.cfg.stage_dir / "backups" / "remote"
        staging = self.cfg.stage_dir / "backups" / "staging"
        remote.mkdir(parents=True, exist_ok=True)
        staging.mkdir(parents=True, exist_ok=True)
        password_file = Path(d.secrets_dir) / "db_backup_password"
        last_dir = Path(d.state_dir) / "backup-last"
        last_json = Path(d.state_dir) / "last-backup.json"
        lines = [
            f"BACKUP_REMOTE={remote}",
            f"BACKUP_AGE_RECIPIENT={recipient}",
            "RETENTION_DAYS=7",
            f"PG_IMAGE={self.cfg.docker.pg_image}",
            f"DB_NETWORK={self.cfg.docker.network}",
            f"DB_HOST={self.cfg.docker.pg_container}",
            f"DB_NAME={self.cfg.docker.app_db}",
            "DB_USER=app_backup",
            f"DB_PASSWORD_FILE={password_file}",
            f"STAGING_ROOT={staging}",
            f"BACKUP_LAST_DIR={last_dir}",
            f"LAST_BACKUP_JSON={last_json}",
            # scripts/lib/common.sh 在 notifier 缺位时把告警落到 $STATE_DIR/alerts-undelivered；
            # 指到 stage-owned 状态目录，别去碰宿主的 /var/lib/student-deployer。
            f"STATE_DIR={Path(d.state_dir)}",
        ]
        env_file.write_text("\n".join(lines) + "\n", encoding="utf-8")
        os.chmod(env_file, 0o600)
        self.state["backup"] = {"env_file": str(env_file),
                                "age_key": str(key_file),
                                "recipient": recipient,
                                "remote": str(remote)}
        self._save_state()

    def _ensure_database(self, db_name: str) -> None:
        check = dc.psql_superuser(
            self.cfg, f"SELECT count(*) FROM pg_database WHERE datname='{db_name}';")
        if check.ok and check.stdout.strip().endswith("1"):
            return
        created = dc.psql_superuser(
            self.cfg, f"CREATE DATABASE {db_name} OWNER app_rw;")
        if not created.ok:
            raise EnvNotProvisioned(
                f"fixture database {db_name} creation failed: {created.stderr[:200]}")
        self._grant_privilege_baseline(self.cfg, db_name)

    @staticmethod
    def migrations_tree_sha(mig_dir: Path) -> str:
        """Tree hash identical to student-app/internal/migration.TreeSHA256
        (and scripts/migrations-meta.sh): per file, name-sorted,
        ``sha256(content) + "  " + basename + "\\n"``, then sha256 of the join."""
        lines = []
        for path in sorted(Path(mig_dir).glob("*.up.sql"), key=lambda p: p.name):
            digest = hashlib.sha256(path.read_bytes()).hexdigest()
            lines.append(f"{digest}  {path.name}\n")
        return hashlib.sha256("".join(lines).encode("utf-8")).hexdigest()

    @staticmethod
    def highest_migration_version(mig_dir: Path) -> int:
        highest = 0
        for path in Path(mig_dir).glob("*.up.sql"):
            prefix = path.name[:4]
            if len(prefix) == 4 and prefix.isdigit():
                highest = max(highest, int(prefix))
        return highest

    def ensure_app_images(self) -> None:
        """Build the real candidate image from student-app/ and record its
        registry digest; then derive the expand-overlay image for DATA01."""
        cfg = self.cfg
        st = self.state.get("app_image") or {}
        ref = f"{cfg.docker.app_image_name}:{cfg.docker.app_image_tag}"
        if not (st.get("digest") and dc.image_exists(ref)
                and dc.registry_manifest_exists(cfg, st["digest"])
                and self.state.get("build_identity")):
            # 候选镜像必须与 prod.json 的 source_sha/build_run_id 同源：应用会在
            # /version 回读 SOURCE_SHA，deployer 逐字段比对，缺一即 ERR_CANDIDATE_REJECTED。
            self._build_app_image(ref)
        # Derived artifacts are keyed off the image that just resolved: a resumed
        # stage (`make stage` twice, or an interrupted first run) must still
        # materialise the DATA01 expand overlay and the release-request field
        # sets, otherwise DATA01/DEP silently run without them.
        self._build_expand_overlay()
        self._write_release_requests()

    def _build_identity(self) -> dict:
        """候选镜像与 prod.json 共用的构建身份（`-ldflags -X ...sourceSHA`）。

        `SHIPMATE_SOURCE_SHA` 必须是真实的 40 位 hex（缺省时按 stage 生成，
        不使用 `0*40` 占位：应用会把该值回显到 /version，deployer 逐字段比对）。
        """
        ident = self.state.get("build_identity") or {}
        if ident:
            return ident
        sha = os.environ.get("SHIPMATE_SOURCE_SHA", "").strip()
        if not re.fullmatch(r"[0-9a-f]{40}", sha):
            sha = hashlib.sha256(
                f"{self.cfg.stage_dir}:{time.time()}".encode()).hexdigest()[:40]
        run_id = os.environ.get("SHIPMATE_BUILD_RUN_ID", "").strip()
        if not run_id.isdigit():
            run_id = str(int(time.time()))
        ident = {"source_sha": sha, "build_run_id": run_id}
        self.state["build_identity"] = ident
        self._save_state()
        return ident

    def _build_app_image(self, ref: str) -> None:
        """Build + push the real candidate image from student-app/."""
        cfg = self.cfg
        key = "app_image"
        st = self.state.get(key) or {}
        if not (cfg.student_app_dir / "Dockerfile").exists():
            raise EnvNotProvisioned(
                f"student-app Dockerfile missing under {cfg.student_app_dir} "
                "(student-app module not implemented yet)", "SHIPMATE_STAGE_DIR")
        self.ensure_registry()
        # CI 内网/受限网络：Dockerfile 默认 GOPROXY 是 proxy.golang.org，
        # 宿主只能到达镜像源时用 SHIPMATE_APP_BUILD_GOPROXY 指定可达代理。
        ident = self._build_identity()
        buildargs = {"APP_ID": "student-app",
                     "SOURCE_SHA": ident["source_sha"],
                     "BUILD_ID": ident["build_run_id"]}
        goproxy = os.environ.get("SHIPMATE_APP_BUILD_GOPROXY", "")
        if goproxy:
            buildargs["GOPROXY_URL"] = goproxy
        build = dc.build_image(cfg.student_app_dir, ref, args=buildargs, timeout=2400)
        if not build.ok:
            self.ev.snapshot_text("stage", "stage-app-build.log", build.combined())
            raise EnvNotProvisioned("student-app image build failed — see "
                                    "stage-app-build.log evidence artifact")
        push, digest = dc.push_image(ref, timeout=1200)
        if not push.ok or not digest:
            raise EnvNotProvisioned("push of candidate image to the acceptance registry "
                                    f"failed: {push.stderr[:300]}")
        mig_dir = cfg.student_app_dir / "migrations"
        st.update({"ref": ref, "digest": digest,
                   "source_dir": str(cfg.student_app_dir),
                   "migrations_sha256": self.migrations_tree_sha(mig_dir),
                   "target_version": self.highest_migration_version(mig_dir)})
        self.state[key] = st
        self._save_state()

    def extract_image_dir(self, image_ref: str, container_dir: str,
                          dest: Path) -> list[str]:
        """Extract a directory out of any image (works on distroless runtimes
        too) via `docker create` + `docker cp`. Returns extracted file names."""
        dest = Path(dest)
        dest.mkdir(parents=True, exist_ok=True)
        cid = "shipmate-extract-tmp"
        dc.remove_container(cid)
        created = run(["docker", "create", "--name", cid, image_ref], timeout=120)
        if not created.ok:
            raise EnvNotProvisioned(
                f"docker create {image_ref} failed: {created.stderr[:200]}")
        try:
            cp = run(["docker", "cp", f"{cid}:{container_dir}", str(dest.parent) + "/"],
                     timeout=300)
            base_dir = dest.parent / Path(container_dir).name
            if cp.ok and base_dir != dest and base_dir.exists():
                if dest.exists():
                    shutil.rmtree(dest)
                base_dir.rename(dest)
            if not cp.ok:
                raise EnvNotProvisioned(
                    f"docker cp {container_dir} failed: {cp.stderr[:200]} "
                    f"(student-app image layout contract)")
            return sorted(f.name for f in dest.iterdir() if f.is_file())
        finally:
            dc.remove_container(cid)

    def _build_expand_overlay(self) -> None:
        cfg = self.cfg
        key = "expand_image"
        st = self.state.get(key) or {}
        ref = f"{cfg.docker.app_image_name}:{cfg.docker.app_image_tag}-expand"
        if (st.get("digest") and dc.image_exists(ref)
                and dc.registry_manifest_exists(cfg, st["digest"])):
            return
        base = (self.state.get("app_image") or {}).get("ref")
        if not base:
            raise EnvNotProvisioned("expand overlay needs the base app image first")
        overlay_ctx = cfg.stage_dir / "fixtures" / "expand-overlay"
        mig_dir = overlay_ctx / "migrations"
        if mig_dir.exists():
            shutil.rmtree(mig_dir)
        mig_dir.mkdir(parents=True, exist_ok=True)
        bundle = cfg.stage_dir / "fixtures" / "migbundle"
        names = self.extract_image_dir(base, "/app/migrations", bundle)
        if not names:
            raise EnvNotProvisioned(
                "candidate image has no /app/migrations bundle — cannot derive "
                "expand overlay (student-app contract)")
        first = (bundle / names[0]).read_text(encoding="utf-8", errors="replace")
        m = re.search(r"CREATE\s+TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?[\"']?(\w+)",
                      first, re.IGNORECASE)
        table = m.group(1) if m else "business_tasks"
        versions = [int(re.match(r"^(\d{4})", n).group(1)) for n in names
                    if re.match(r"^(\d{4})", n)]
        next_version = max(versions) + 1
        overlay_sql = f"ALTER TABLE {table} ADD COLUMN acceptance_expand_probe INTEGER;\n"
        for name in names:
            shutil.copy2(bundle / name, mig_dir / name)
        new_name = f"{next_version:04d}_acceptance_expand_probe.up.sql"
        (mig_dir / new_name).write_text(overlay_sql, encoding="utf-8")
        (overlay_ctx / "Dockerfile").write_text(
            f"FROM {base}\nCOPY migrations/ /app/migrations/\n")
        build = dc.build_image(overlay_ctx, ref, timeout=1200)
        if not build.ok:
            raise EnvNotProvisioned("expand overlay build failed: " + build.stderr[:300])
        push, digest = dc.push_image(ref, timeout=900)
        if not digest:
            raise EnvNotProvisioned("expand overlay push failed: " + push.stderr[:200])
        self.state[key] = {"ref": ref, "digest": digest,
                           "target_version": next_version,
                           "migrations_sha256": self.migrations_tree_sha(mig_dir),
                           "added_file": new_name}
        self._save_state()

    def seed_migrator_probe(self) -> str:
        """Resolve which tree-hash algorithm the student-app migrate binary
        enforces for `migrations_sha256` (its mismatch branch exits 41 before
        any DB connect, so the probe is pure and offline)."""
        algo = self.state.get("migrator_tree_algo")
        if algo:
            return algo
        base = (self.state.get("app_image") or {}).get("ref")
        if not base:
            raise EnvNotProvisioned("migrator tree probe needs the app image")
        bundle = self.cfg.stage_dir / "fixtures" / "migbundle"
        names = self.extract_image_dir(base, "/app/migrations", bundle)
        if not names:
            raise EnvNotProvisioned("candidate image has no /app/migrations bundle")
        import hashlib
        candidates: dict[str, str] = {
            self.migrations_tree_sha(bundle): "name-colon-sha",
        }
        simple = hashlib.sha256()
        for name in sorted(names):
            simple.update((bundle / name).read_bytes())
        candidates[simple.hexdigest()] = "concat-contents"
        for tree_sha, algo_name in candidates.items():
            r = run(["docker", "run", "--rm", "--entrypoint", "/app/app", base,
                     "migrate", "--migrations-dir=/app/migrations",
                     "--target-version=1",
                     f"--expected-tree-sha256={tree_sha}",
                     "--release-id=probe"], timeout=300)
            if r.exit_code != 41:
                self.state["migrator_tree_algo"] = algo_name
                self.state["migrator_tree_probe"] = {"algo": algo_name,
                                                    "exit_code": r.exit_code,
                                                    "tree_sha256": tree_sha}
                self._save_state()
                return algo_name
            self.ev.snapshot_text(
                "stage", "migrator-probe.log",
                f"algo={algo_name} -> exit 41: " + r.combined()[:2000])
        raise EnvNotProvisioned(
            "student-app migrate binary rejects every known migrations-tree-hash "
            "variant — student-app contract mismatch (see README §5)",
            "SHIPMATE_STAGE_DIR")

    def _write_release_requests(self) -> None:
        """Record the per-scenario `requests/prod.json` field sets for the
        github-mode release factory (binding fields must match a real commit)."""
        d = self.cfg.deployer
        app = self.state.get("app_image") or {}
        exp = self.state.get("expand_image") or {}
        base_target = int(app.get("target_version", 0) or 0)
        ident = self._build_identity()
        base_fields = {
            "schema_version": 1,
            "app_id": "student-app",
            "source_sha": ident["source_sha"],
            "build_run_id": ident["build_run_id"],
            "image": f"{self.cfg.docker.app_image_name}@{app.get('digest', '')}",
            "config_revision": d.base_config_revision,
            "migration_mode": "none",
            "migration_target_version": base_target,
            "migrations_sha256": app.get("migrations_sha256", ""),
        }
        scenarios = {
            # First deploy on a blank cluster is expand-mode: it is the only
            # way state.applied_schema_version gets seeded, and the subsequent
            # none-mode releases must carry the same target version.
            "baseline-init": {**base_fields, "migration_mode": "expand",
                              "migration_target_version": base_target},
            "good-none": base_fields,
            "fault-readyz": {**base_fields,
                             "config_revision": d.failure_config_revision},
            "fault-smoke": {**base_fields, "config_revision": "prod-cfg-smoke-fail"},
            "fault-write": {**base_fields, "config_revision": "prod-cfg-write-fail"},
            "expand-volume": {
                **base_fields,
                "image": f"{self.cfg.docker.app_image_name}@{exp.get('digest', '')}",
                "migration_mode": "expand",
                "migration_target_version": exp.get("target_version", 2),
                "migrations_sha256": exp.get("migrations_sha256", ""),
            },
        }
        registry = {
            "schema_version": 1,
            "note": "prod.json field sets per acceptance scenario (github-mode mint)",
            "scenarios": scenarios,
        }
        path = self.cfg.stage_dir / "manifests" / "release-requests.json"
        path.write_text(json.dumps(registry, indent=2), encoding="utf-8")

    # ------------------------------------------------------------------
    # daemons
    # ------------------------------------------------------------------
    def _resolve_broker_github_token(self) -> str:
        """The broker requires a real (limited) GitHub token at startup.
        Prefer the supplied installation token; otherwise mint one from the
        App credential chain, exactly as the harness GitHub client would."""
        if self.cfg.github.app_token:
            return self.cfg.github.app_token
        g = self.cfg.github
        if g.app_id and g.app_key_path and g.installation_id:
            from .gh import GithubClient
            return GithubClient(self.cfg, self.ev).app_installation_token()
        raise EnvNotProvisioned(
            "broker cannot start without a GitHub installation token: set "
            "SHIPMATE_GH_APP_TOKEN or the App credential triple "
            "(SHIPMATE_GH_APP_ID/KEY/INSTALLATION_ID)", "SHIPMATE_GH_APP_TOKEN")

    def _ensure_buildexecd_sessions_file(self) -> None:
        """Both broker and buildexecd read the same {session_id: token} file;
        it must exist (with at least one entry) before broker startup, because
        the broker validates the file while wiring sandbox.build."""
        bx = self.cfg.buildexecd
        bx.sessions_file.parent.mkdir(parents=True, exist_ok=True)
        entries: dict[str, str] = {}
        if bx.sessions_file.exists():
            try:
                entries = json.loads(bx.sessions_file.read_text(encoding="utf-8"))
            except (json.JSONDecodeError, OSError) as exc:
                raise EnvNotProvisioned(f"invalid buildexecd sessions file: {bx.sessions_file}") from exc
            if not isinstance(entries, dict) or any(not isinstance(v, str) or len(v) < 16 for v in entries.values()):
                raise EnvNotProvisioned(f"invalid buildexecd session entries: {bx.sessions_file}")
        expected = (bx.session_id, self.cfg.broker.session_id)
        if all(sid in entries for sid in expected):
            return
        entries.setdefault(bx.session_id, bx.session_token or _new_session_token())
        entries.setdefault(self.cfg.broker.session_id, _new_session_token())
        with tempfile.NamedTemporaryFile(mode="w", dir=bx.sessions_file.parent, encoding="utf-8", delete=False) as f:
            tmp = Path(f.name)
            try:
                json.dump(entries, f)
                f.write("\n")
                f.flush()
                os.fsync(f.fileno())
                os.replace(tmp, bx.sessions_file)
            finally:
                tmp.unlink(missing_ok=True)

    def start_broker(self, extra_env: Optional[dict] = None) -> None:
        if "broker" in self.daemons:
            return
        # Production entry (cmd/broker/AGENTS.md §4) reads BROKER_* only.
        self.gen_pki()
        tls = self.cfg.broker.tls
        repo = (self.cfg.github.app_repo or "owner/app").split("/", 1)
        owner = repo[0]
        broker_dir = self.cfg.broker.audit_log.parent
        broker_dir.mkdir(parents=True, exist_ok=True)
        env = {
            "BROKER_LISTEN_ADDR": self.cfg.broker.addr,
            "BROKER_SERVER_CERT": str(tls.dir / "server" / "broker.crt"),
            "BROKER_SERVER_KEY": str(tls.dir / "server" / "broker.key"),
            "BROKER_CLIENT_CA": str(tls.ca_cert),
            "BROKER_AUDIT_DIR": str(broker_dir),
            "BROKER_REPO_OWNER": owner,
            "BROKER_GITHUB_TOKEN": self._resolve_broker_github_token(),
            "BROKER_SESSION_ID": self.cfg.broker.session_id,
            "BROKER_SESSION_CLIENT_IDENTITY": self.cfg.broker.client_identity,
            "BROKER_BASE_SHA": self.cfg.broker.base_sha,
            "BROKER_TOKEN_OUT": str(self.cfg.stage_dir / "broker" / "session-token.json"),
        }
        if self.cfg.broker.admin_addr:
            env["BROKER_ADMIN_ADDR"] = self.cfg.broker.admin_addr
            env["BROKER_ADMIN_PATH"] = self.cfg.broker.admin_path
            env["BROKER_ADMIN_TOKEN"] = self.cfg.broker.admin_token
            if self.cfg.github.app_repo:
                env["BROKER_REPO_FULL_NAME"] = self.cfg.github.app_repo
        # buildexecd wiring: ADDR/SESSIONS must be configured together (or not at all).
        if self.cfg.buildexecd.socket_path != Path("") and self.cfg.buildexecd.sessions_file != Path(""):
            self._ensure_buildexecd_sessions_file()
            env["BROKER_BUILDEXECD_ADDR"] = str(self.cfg.buildexecd.socket_path)
            env["BROKER_BUILDEXECD_SESSIONS"] = str(self.cfg.buildexecd.sessions_file)
        env["BROKER_CI_WORKFLOWS"] = self.cfg.github.pr_checks_workflow or "ci.yaml"
        env.update(extra_env or {})
        proc = BackgroundProc([str(self._bin("broker"))],
                              self.cfg.stage_dir / "logs" / "broker.log", env=env)
        self.daemons["broker"] = proc
        if not wait_tcp(self.cfg.broker.addr, self.cfg.broker.startup_timeout_s):
            log = proc.log_text()
            proc.kill()
            raise EnvNotProvisioned("broker did not come up: " + log[-2000:])

    def start_buildexecd(self, extra_env: Optional[dict] = None,
                         extra_args: Optional[list] = None) -> None:
        if "buildexecd" in self.daemons:
            return
        # Production entry (cmd/buildexecd/AGENTS.md §5) takes trust-face config
        # from CLI flags. -sandbox-root is mandatory for every backend; the
        # backend-specific knobs (local: template source dir; kci: base URL,
        # 0400 token file, pinned platform templates) are pre-checked here so an
        # unprovisioned environment yields EnvNotProvisioned (exit 77), never a
        # daemon that dies on a missing flag.
        bx = self.cfg.buildexecd
        backend = (bx.backend or "local").strip().lower()
        if backend not in ("local", "kci"):
            raise EnvNotProvisioned(
                f"buildexecd unsupported sandbox backend {backend!r} (want local|kci)",
                "SHIPMATE_BUILDEXECD_BACKEND")
        if backend == "local":
            if not Path(bx.template_src).is_dir():
                raise EnvNotProvisioned("buildexecd sandbox template directory missing",
                                        "SHIPMATE_BUILDEXECD_TEMPLATE_SRC")
        else:
            if not bx.kci_base_url.strip():
                raise EnvNotProvisioned(
                    "buildexecd kci backend requires the control-plane base URL",
                    "SHIPMATE_KCI_BASE_URL")
            token_path = Path(bx.kci_token_file)
            if str(token_path) in ("", "."):
                raise EnvNotProvisioned(
                    "buildexecd kci backend requires a token file",
                    "SHIPMATE_KCI_TOKEN_FILE")
            if not token_path.is_file():
                raise EnvNotProvisioned(
                    f"buildexecd kci token file {token_path} missing",
                    "SHIPMATE_KCI_TOKEN_FILE")
            # Mirrors loadKCITokenFile on the daemon side: mode exactly 0400 and
            # owned by the running user, otherwise startup is refused anyway.
            st = token_path.stat()
            if (st.st_mode & 0o777) != 0o400 or st.st_uid != os.getuid():
                raise EnvNotProvisioned(
                    f"buildexecd kci token file {token_path} must be 0400 owned by the current user",
                    "SHIPMATE_KCI_TOKEN_FILE")
            if not bx.kci_templates:
                raise EnvNotProvisioned(
                    "buildexecd kci templates not pinned (no -kci-template entries)",
                    "SHIPMATE_KCI_TEMPLATE")
        for d in (bx.state_dir, bx.audit_dir, bx.sandbox_root):
            d.mkdir(parents=True, exist_ok=True)
        self._ensure_buildexecd_sessions_file()
        args = [
            str(self._bin("buildexecd")),
            "-socket", str(bx.socket_path),
            "-sessions", str(bx.sessions_file),
            "-state", str(bx.state_dir),
            "-audit", str(bx.audit_dir),
            "-preset", bx.preset,
            "-sandbox-backend", backend,
            "-sandbox-root", str(bx.sandbox_root),
        ]
        if backend == "local":
            args += ["-sandbox-template", f"{bx.template_name}={bx.template_src}"]
        else:
            args += [
                "-kci-base-url", bx.kci_base_url,
                "-kci-token-file", str(token_path),
            ]
            for entry in bx.kci_templates:
                args += ["-kci-template", entry]
            if bx.kci_prewarm > 0:
                args += ["-kci-prewarm", str(bx.kci_prewarm)]
            args += [
                "-kci-sandbox-home", bx.kci_sandbox_home,
                "-kci-sandbox-uid", str(bx.kci_sandbox_uid),
                "-kci-egress-policy", bx.kci_egress_policy,
            ]
        if bx.postgres_ref:
            args += ["-postgres-ref", bx.postgres_ref]
        if bx.migrations_sha256:
            args += ["-migrations-sha256", bx.migrations_sha256]
        if bx.migrations_target:
            args += ["-migrations-target", str(bx.migrations_target)]
        args += list(extra_args or [])
        env = dict(extra_env or {})
        proc = BackgroundProc(args, self.cfg.stage_dir / "logs" / "buildexecd.log",
                              env=env)
        self.daemons["buildexecd"] = proc
        deadline = time.monotonic() + bx.startup_timeout_s
        while time.monotonic() < deadline:
            if bx.socket_path.exists() and self._unix_listening(bx.socket_path):
                return
            if not proc.is_running():
                break
            time.sleep(0.25)
        log = proc.log_text()
        proc.kill()
        raise EnvNotProvisioned("buildexecd did not come up: " + log[-2000:])

    def start_caddy(self) -> None:
        """独立验收 Caddy 进程：admin 2099 / 站点 19080，绝不触碰宿主 :80/2019。"""
        if "caddy" in self.daemons:
            return
        if self._tcp_listening("127.0.0.1", 2099):
            # 已由前一次 stage/用例进程拉起的独立 Caddy 尚在运行。
            return
        caddyfile = Path(self.cfg.deployer.conf_dir) / "Caddyfile"
        caddyfile.parent.mkdir(parents=True, exist_ok=True)
        # 总是写独立空白配置：确保 admin 2099 / 站点 19080，绝不读取生产
        # 写入的旧配置（其中可能含 admin localhost:2019 / :80）。
        caddyfile.write_text(
            "{\n"
            f"\tadmin {self.cfg.deployer.admin_addr}\n"
            "}\n"
            f"{self.cfg.deployer.listen_addr} {{\n"
            "\trespond 503\n"
            "}\n",
            encoding="utf-8")
        log = Path(self.cfg.stage_dir) / "logs" / "caddy.log"
        log.parent.mkdir(parents=True, exist_ok=True)
        proc = BackgroundProc(
            [self.cfg.deployer.caddy_bin, "run",
             "--config", str(caddyfile), "--adapter", "caddyfile"], log)
        self.daemons["caddy"] = proc
        deadline = time.monotonic() + 15
        while time.monotonic() < deadline:
            if self._tcp_listening("127.0.0.1", 2099):
                return
            if not proc.is_running():
                break
            time.sleep(0.25)
        log_text = proc.log_text()
        proc.kill()
        raise EnvNotProvisioned("acceptance caddy did not come up on 2099: " + log_text[-1500:])

    @staticmethod
    def _tcp_listening(host: str, port: int) -> bool:
        try:
            sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
            sock.settimeout(1)
            sock.connect((host, port))
            sock.close()
            return True
        except OSError:
            return False

    @staticmethod
    def _unix_listening(path: Path) -> bool:
        try:
            import socket as _socket
            sock = _socket.socket(_socket.AF_UNIX, _socket.SOCK_STREAM)
            sock.settimeout(1)
            sock.connect(str(path))
            sock.close()
            return True
        except OSError:
            return False

    # ------------------------------------------------------------------
    # helpers exposing stage artifacts to cases
    # ------------------------------------------------------------------
    def image_digest_ref(self, which: str = "app_image") -> str:
        st = self.state.get(which) or {}
        digest = st.get("digest", "")
        name = self.cfg.docker.app_image_name
        if which == "expand_image":
            return f"{name}@{digest}"
        return f"{name}@{digest}"

    def start_exfil_listener(self) -> str:
        if self.exfil is None:
            log = Path(self.cfg.stage_dir) / "logs" / "exfil-listener.log"
            log.parent.mkdir(parents=True, exist_ok=True)
            self.exfil = mclient.ExfilListener(
                self.cfg.buildexecd.exfil_listener, log_path=str(log))
            self.exfil.start()
        return self.exfil.bound_addr

    def exfil_log_path(self) -> Path:
        return Path(self.cfg.stage_dir) / "logs" / "exfil-listener.log"

    def start_alert_receiver(self) -> str:
        if self.alerts is None:
            self.alerts = mclient.AlertReceiver(self.cfg.notifier.receiver_bind)
            self.alerts.start()
        return self.alerts.bound_addr

    def drain_alerts(self) -> list[dict]:
        if self.alerts is None:
            return []
        return self.alerts.drain()

    def stop_daemons(self) -> None:
        for name, proc in self.daemons.items():
            proc.stop()
        self.daemons.clear()

    def _save_state(self) -> None:
        tmp = self.state_path.with_suffix(".tmp")
        tmp.write_text(json.dumps(self.state, indent=2, sort_keys=True, default=str),
                       encoding="utf-8")
        os.replace(tmp, self.state_path)


def _new_session_token() -> str:
    import secrets as _secrets
    return _secrets.token_hex(32)


def _write_policy(cfg: Config, path: Path) -> None:
    """宿主策略必须与 internal/schema 的 host-policy 定义逐键一致（严格解码
    拒绝未知/缺失键），生成逻辑见 harness/hostpolicy.py。"""
    hostpolicy.write(cfg, path)


def _render_app_config(template: Path, cfg: Config, *, db_name: str,
                       db_port: Optional[str] = None) -> str:
    """渲染应用配置。

    两种模板都支持：带 `{{DB_HOST}}/{{DB_PORT}}/{{DB_NAME}}/{{DB_USER}}`
    占位符的模板，以及 `student-app/config/example.yaml` 这类直接写死
    `host: db` 的示例配置。后者若不改写就会让 migrator/serve 连到不存在的
    主机（示例值面向 compose.dev，不是验收网络）。
    """
    text = Path(template).read_text(encoding="utf-8")
    port = db_port or "5432"
    replacements = {
        "{{DB_HOST}}": cfg.docker.pg_container,
        "{{DB_PORT}}": port,
        "{{DB_NAME}}": db_name,
        "{{DB_USER}}": "app_rw",
    }
    for k, v in replacements.items():
        text = text.replace(k, v)
    if "{{DB_HOST}}" in Path(template).read_text(encoding="utf-8"):
        return text
    # 无占位符：按 db 块逐键改写（严格 YAML 解析器不在验收依赖里）。
    out = []
    in_db = False
    for line in text.splitlines():
        if line.startswith("db:"):
            in_db = True
            out.append(line)
            continue
        if in_db and line and not line[0].isspace():
            in_db = False
        if in_db:
            for key, value in (("host", cfg.docker.pg_container), ("port", port),
                               ("name", db_name)):
                if line.strip().startswith(f"{key}:"):
                    indent = line[: len(line) - len(line.lstrip())]
                    line = f"{indent}{key}: {value}"
                    break
        out.append(line)
    return "\n".join(out) + ("\n" if text.endswith("\n") else "")
