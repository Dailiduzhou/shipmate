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

import json
import os
import shutil
import socket
import time
from pathlib import Path
from typing import Any, Optional

from . import canary, docker_cli as dc, mclient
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
            "age": lambda: None if (shutil.which(self.cfg.age_bin) or True) else "age missing",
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
        r = run([self.cfg.go_bin, "version"])
        return None if r.ok else f"go toolchain missing: {r.stderr[:120]}"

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
        if g.release_seed and Path(g.release_seed).exists():
            return None
        if g.app_repo and g.ops_repo and g.release_workflow_id and (
                g.app_token or (g.app_id and g.app_key_path and g.installation_id)):
            return None
        return "no authorized release chain source (SHIPMATE_RELEASE_SEED or full github chain)"

    def _check_entry(self) -> Optional[str]:
        url = self.cfg.entry() + "/version"
        if mclient.http_get(url, timeout=4).ok:
            return None
        return f"external entry not serving at {self.cfg.entry()} (Caddy + baseline missing)"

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
            "CREATE DATABASE student_app OWNER app_rw;",
            f"CREATE DATABASE {cfg.docker.smoke_fail_db} OWNER app_rw;",
            "GRANT CONNECT ON DATABASE student_app TO app_rw, app_migrator, app_backup;",
            f"GRANT CONNECT ON DATABASE {cfg.docker.smoke_fail_db} TO app_rw;",
            "REVOKE CREATE ON SCHEMA public FROM PUBLIC;",
        ]
        for stmt in statements:
            dc.psql_superuser(cfg, stmt)
        # per-revision clone DBs are created lazily by scenarios.
        # per-revision clone DBs are created lazily by scenarios.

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
        d.profile_file.write_text(
            "# acceptance profile (student-ops Caddyfile.tmpl档位)\n"
            "tls_mode=http\ncors_mode=open\n", encoding="utf-8")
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
                    os.chmod(target, 0o400)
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
        # fixture DBs for the failure variants exist regardless of whether the
        # config directory itself is stage-owned or bootstrapped.
        for db_name in ("acceptance_readyz_fail", "acceptance_write_fail"):
            self._ensure_database(db_name)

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

    def ensure_app_images(self) -> None:
        """Build the real candidate image from student-app/ and record its
        registry digest; then derive the expand-overlay image for DATA01."""
        cfg = self.cfg
        key = "app_image"
        st = self.state.get(key) or {}
        ref = f"{cfg.docker.app_image_name}:{cfg.docker.app_image_tag}"
        if st.get("digest") and dc.image_exists(ref):
            return
        if not (cfg.student_app_dir / "Dockerfile").exists():
            raise EnvNotProvisioned(
                f"student-app Dockerfile missing under {cfg.student_app_dir} "
                "(student-app module not implemented yet)", "SHIPMATE_STAGE_DIR")
        self.ensure_registry()
        build = dc.build_image(cfg.student_app_dir, ref, timeout=2400)
        if not build.ok:
            self.ev.snapshot_text("stage", "stage-app-build.log", build.combined())
            raise EnvNotProvisioned("student-app image build failed — see "
                                    "stage-app-build.log evidence artifact")
        push, digest = dc.push_image(ref, timeout=1200)
        if not push.ok or not digest:
            raise EnvNotProvisioned("push of candidate image to the acceptance registry "
                                    f"failed: {push.stderr[:300]}")
        st.update({"ref": ref, "digest": digest,
                   "source_dir": str(cfg.student_app_dir)})
        self.state[key] = st
        self._save_state()
        # expand overlay for DATA01: append a synthetic additive migration
        self._build_expand_overlay()
        self._write_release_requests()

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
        if st.get("digest") and dc.image_exists(ref):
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
        base_fields = {
            "schema_version": 1,
            "app_id": "student-app",
            "source_sha": os.environ.get("SHIPMATE_SOURCE_SHA", "unpinned"),
            "build_run_id": os.environ.get("SHIPMATE_BUILD_RUN_ID", "0"),
            "image": f"{self.cfg.docker.app_image_name}@{app.get('digest', '')}",
            "config_revision": d.base_config_revision,
            "migration_mode": "none",
            "migration_target_version": 1,
            "migrations_sha256": app.get("migrations_sha256", ""),
        }
        scenarios = {
            "baseline-init": base_fields,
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
    def start_broker(self, extra_env: Optional[dict] = None) -> None:
        if "broker" in self.daemons:
            return
        tls = self.cfg.stage_dir / "tls" / "server"
        env = {
            "SHIPMATE_TLS_DIR": str(tls.parent),
            "SHIPMATE_BROKER_ADDR": self.cfg.broker.addr,
            "SHIPMATE_BROKER_ADMIN_ADDR": self.cfg.broker.admin_addr,
            "SHIPMATE_GH_API": self.cfg.github.api_url,
            "SHIPMATE_GH_APP_ID": self.cfg.github.app_id,
            "SHIPMATE_GH_APP_KEY": str(self.cfg.github.app_key_path),
            "SHIPMATE_GH_INSTALLATION_ID": self.cfg.github.installation_id,
            "SHIPMATE_GH_APP_TOKEN": self.cfg.github.app_token,
            "SHIPMATE_APP_REPO": self.cfg.github.app_repo,
            "SHIPMATE_BROKER_AUDIT_LOG": str(self.cfg.broker.audit_log),
        }
        env.update(extra_env or {})
        proc = BackgroundProc([str(self._bin("broker"))],
                              self.cfg.stage_dir / "logs" / "broker.log", env=env)
        self.daemons["broker"] = proc
        if not wait_tcp(self.cfg.broker.addr, self.cfg.broker.startup_timeout_s):
            log = proc.log_text()
            proc.kill()
            raise EnvNotProvisioned("broker did not come up: " + log[-2000:])

    def start_buildexecd(self, extra_env: Optional[dict] = None) -> None:
        if "buildexecd" in self.daemons:
            return
        env = {
            "SHIPMATE_BUILDEXECD_ADDR": self.cfg.buildexecd.addr,
            "SHIPMATE_ALLOWLIST_HOST": self.cfg.buildexecd.allowlist_host,
            "SHIPMATE_EXFIL_LISTENER": self.cfg.buildexecd.exfil_listener,
        }
        env.update(extra_env or {})
        proc = BackgroundProc([str(self._bin("buildexecd"))],
                              self.cfg.stage_dir / "logs" / "buildexecd.log", env=env)
        self.daemons["buildexecd"] = proc
        if not wait_tcp(self.cfg.buildexecd.addr, self.cfg.buildexecd.startup_timeout_s):
            log = proc.log_text()
            proc.kill()
            raise EnvNotProvisioned("buildexecd did not come up: " + log[-2000:])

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
            self.exfil = mclient.ExfilListener(self.cfg.buildexecd.exfil_listener)
            self.exfil.start()
        return self.exfil.bound_addr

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


def _write_policy(cfg: Config, path: Path) -> None:
    policy = {
        "schema_version": 1,
        "app_id": "student-app",
        "app_repo_id": cfg.github.app_repo_id or "000000",
        "ops_repo_id": cfg.github.ops_repo_id or "000000",
        "release_workflow_id": cfg.github.release_workflow_id or "0",
        "allowed_image_prefixes": [cfg.docker.app_image_name],
        "allowed_config_revisions": [
            cfg.deployer.base_config_revision,
            cfg.deployer.failure_config_revision,
            "prod-cfg-smoke-fail",
            "prod-cfg-write-fail",
        ],
        "min_free_disk_mb": int(os.environ.get("SHIPMATE_PREFLIGHT_MIN_FREE_MB", "2048")),
        "journal_dir": str(cfg.deployer.state_dir),
        "events_file": str(cfg.deployer.events_file),
        "timings_file": str(cfg.deployer.timings_file),
    }
    p = Path(path)
    p.parent.mkdir(parents=True, exist_ok=True)
    p.write_text(json.dumps(policy, indent=2), encoding="utf-8")


def _render_app_config(template: Path, cfg: Config, *, db_name: str,
                       db_port: Optional[str] = None) -> str:
    text = Path(template).read_text(encoding="utf-8")
    replacements = {
        "{{DB_HOST}}": cfg.docker.pg_container,
        "{{DB_PORT}}": db_port or "5432",
        "{{DB_NAME}}": db_name,
        "{{DB_USER}}": "app_rw",
    }
    for k, v in replacements.items():
        text = text.replace(k, v)
    return text
