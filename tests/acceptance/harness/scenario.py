"""Deployment scenario helpers shared by DEP/DATA/OPS cases.

Everything here consumes the deployer exactly as production does:
`deployer apply|rollback|reconcile|status` as a host process, blue/green
slots on the configured slot ports (acceptance :28080/:28081), the Caddy
external entry, the WAL journal/state files and `deploy-events.jsonl` — no
side doors into the deployer.
"""

from __future__ import annotations

import os
import shutil
import threading
import time
from pathlib import Path
from typing import Any, Callable, Optional

from . import docker_cli as dc, mclient
from .config import Config
from .evidence import EvidenceStore
from .process import (BackgroundProc, ProcResult, read_json, read_jsonl,
                      run, wait_until)
from .release import Release, ReleaseFactory
from .report import EnvNotProvisioned


class DeployScenario:
    def __init__(self, cfg: Config, ev: EvidenceStore, factory: ReleaseFactory,
                 stage):
        self.cfg = cfg
        self.ev = ev
        self.factory = factory
        self.stage = stage
        self._baseline: Optional[dict] = None
        # 独立验收 Caddy（admin 2099 / 站点 19080），与宿主 :80/2019 完全隔离。
        # 无 root 的离线单测环境可能无法写宿主配置；失败交给 entry 探针报告，
        # 不在构造期抛异常（否则整批用例会以 ERROR 而非可诊断的 SKIP 结束）。
        try:
            stage.start_caddy()
        except Exception:  # noqa: BLE001
            pass

    # ------------------------------------------------------------------
    # deployer process driving
    # ------------------------------------------------------------------
    def deployer_cmd(self, verb: str, manifest: Optional[Path] = None) -> list[str]:
        """The production CLI (cmd/deployer) does not take a manifest path:
        `apply` polls the latest authorized Release asset from the ops repo
        (STUDENT_DEPLOYER_GITHUB_API). The argument is accepted only so the
        harness record keeps the expected release_id/scenario association.
        """
        return [str(self.cfg.bin_dir / "deployer"), verb]

    def deployer_env(self) -> dict[str, str]:
        """Map the staged host fixture to the production STUDENT_DEPLOYER_*
        overrides (cmd/deployer/AGENTS.md §3)."""
        d = self.cfg.deployer
        env: dict[str, str] = {
            "STUDENT_DEPLOYER_STATE_DIR": str(d.state_dir),
            "STUDENT_DEPLOYER_LOCK_FILE": str(d.lock_path),
            "STUDENT_DEPLOYER_HOST_POLICY": str(d.policy_file),
            "STUDENT_DEPLOYER_PROFILE_CONF": str(d.profile_file),
            "STUDENT_DEPLOYER_CONFIG_DIR": str(d.config_dir),
            "STUDENT_DEPLOYER_SECRETS_DIR": str(d.secrets_dir),
            "STUDENT_DEPLOYER_DB_NETWORK": self.cfg.docker.network,
            "STUDENT_DEPLOYER_CADDYFILE": str(Path(d.conf_dir) / "Caddyfile"),
            "STUDENT_DEPLOYER_TEMPLATE_DIR": str(d.templates_dir),
            "STUDENT_DEPLOYER_CADDY_BIN": d.caddy_bin,
            "STUDENT_DEPLOYER_DOCKER_BIN": "docker",
            "STUDENT_DEPLOYER_BACKUP_SCRIPT": str(self.cfg.backup_db_sh),
            # 验收与生产运行时隔离：独立 compose 工程名前缀与槽位回环端口。
            "STUDENT_DEPLOYER_COMPOSE_PREFIX": self.cfg.compose_prefix,
            "STUDENT_DEPLOYER_SLOT_PORT_BLUE": str(self.cfg.slot_ports["blue"]),
            "STUDENT_DEPLOYER_SLOT_PORT_GREEN": str(self.cfg.slot_ports["green"]),
        }
        backup_env = Path(d.conf_dir) / "backup.env"
        if backup_env.exists():
            # The pre-expand backup gate execs backup-db.sh, which loads
            # /etc/student-app/backup.env unless BACKUP_ENV_FILE overrides it.
            env["BACKUP_ENV_FILE"] = str(backup_env)
        if self.cfg.github.release_seed:
            env["STUDENT_DEPLOYER_GITHUB_TOKEN"] = self.cfg.github.app_token
        # fixture mode: the SUT pulls the manifest through its real GitHub path,
        # only the API origin is stage-owned (explicitly opted into by
        # SHIPMATE_RELEASE_MODE=fixture).
        if getattr(self.factory, "fixture_base_url", ""):
            env["STUDENT_DEPLOYER_GITHUB_API"] = self.factory.fixture_base_url
            env["STUDENT_DEPLOYER_GITHUB_TOKEN"] = "fixture-readonly-token"
        if os.environ.get("SHIPMATE_DEPLOYER_GITHUB_API"):
            env["STUDENT_DEPLOYER_GITHUB_API"] = os.environ["SHIPMATE_DEPLOYER_GITHUB_API"]
        observe = os.environ.get("SHIPMATE_DEPLOY_OBSERVE_WINDOW", "60")
        try:
            secs = int(observe)
        except ValueError:
            secs = 60
        if 5 <= secs <= 600:
            env["STUDENT_DEPLOYER_OBSERVE_WINDOW_SECONDS"] = str(secs)
        return env

    def apply(self, manifest: Release, case_id: str,
              timeout: Optional[int] = None) -> ProcResult:
        result = run(self.deployer_cmd("apply", manifest.path),
                     env=self.deployer_env(),
                     timeout=timeout or self.cfg.deployer.apply_timeout_s)
        self.ev.capture(case_id, f"apply-{manifest.release_id}.proc.json",
                        {**result.as_dict(),
                         "release_id": manifest.release_id,
                         "scenario": manifest.scenario})
        return result

    def apply_bg(self, manifest: Release, case_id: str) -> BackgroundProc:
        log = self.cfg.stage_dir / "logs" / f"apply-{manifest.release_id}.log"
        return BackgroundProc(self.deployer_cmd("apply", manifest.path), log,
                              env=self.deployer_env())

    def rollback(self, case_id: str, timeout: Optional[int] = None) -> ProcResult:
        result = run(self.deployer_cmd("rollback"), env=self.deployer_env(),
                     timeout=timeout or self.cfg.deployer.apply_timeout_s)
        self.ev.capture(case_id, "rollback.proc.json", result.as_dict())
        return result

    def reconcile(self, case_id: str,
                  timeout: Optional[int] = None) -> ProcResult:
        result = run(self.deployer_cmd("reconcile"), env=self.deployer_env(),
                     timeout=timeout or self.cfg.deployer.reconcile_timeout_s)
        self.ev.capture(case_id, "reconcile.proc.json", result.as_dict())
        return result

    def status(self, case_id: str = "") -> ProcResult:
        result = run(self.deployer_cmd("status"), env=self.deployer_env(),
                     timeout=60)
        if case_id:
            self.ev.capture(case_id, "status.proc.json", result.as_dict())
        return result

    # ------------------------------------------------------------------
    # real state observation
    # ------------------------------------------------------------------
    def state(self) -> dict:
        return read_json(Path(self.cfg.deployer.state_dir) / "state.json") or {}

    def journal(self) -> dict:
        return read_json(Path(self.cfg.deployer.state_dir) / "journal.json") or {}

    def events(self, case_id: Optional[str] = None,
               release_id: Optional[str] = None) -> list[dict]:
        events = read_jsonl(self.cfg.deployer.events_file)
        if release_id:
            events = [e for e in events if e.get("release_id") == release_id]
        return events

    def snapshot_deployer_files(self, case_id: str) -> None:
        d = self.cfg.deployer
        for name in ("journal.json", "state.json", "deploy-events.jsonl",
                     "timings.json"):
            src = Path(d.state_dir) / name
            if src.exists():
                self.ev.copy_artifact(case_id, name, src)

    def failed_release_ids(self) -> list[str]:
        return list(self.state().get("failed_release_ids") or [])

    def active_slot(self) -> Optional[str]:
        # state.json 的键是 active_slot/active_release_id（internal/schema
        # deployer-state）；旧实现读 "active"/"release_id" 恒为空，导致
        # ensure_baseline 每次都以为部署面是空白、重新发布一次 baseline。
        return self.state().get("active_slot") or None

    def active_generation(self) -> int:
        return int(self.state().get("last_successful_generation") or 0)

    def active_release_id(self) -> str:
        return str(self.state().get("active_release_id") or "")

    # ------------------------------------------------------------------
    # external-entry probes (through the real Caddy route)
    # ------------------------------------------------------------------
    def external_get(self, path: str, timeout: float = 10.0) -> mclient.Wire:
        return mclient.http_get(self.cfg.entry() + path, timeout=timeout)

    def external_version(self) -> Optional[dict]:
        wire = self.external_get("/version")
        if wire.ok and isinstance(wire.json, dict):
            return wire.json
        return None

    def external_source_sha(self) -> str:
        v = self.external_version() or {}
        return str(v.get("source_sha") or "")

    def external_readyz_code(self) -> Optional[int]:
        return self.external_get("/readyz").status

    def external_internal_smoke_code(self) -> Optional[int]:
        """Caddy must hard-block /internal/* for the external entry (403)."""
        wire = mclient.http_post(
            self.cfg.entry() + "/internal/smoke", {}, timeout=10)
        return wire.status

    def slot_get(self, slot: str, path: str) -> mclient.Wire:
        return mclient.http_get(self.cfg.slot_url(slot) + path, timeout=5)

    def slot_source_sha(self, slot: str) -> str:
        wire = self.slot_get(slot, "/version")
        if wire.ok and isinstance(wire.json, dict):
            return str(wire.json.get("source_sha") or "")
        return ""

    # ------------------------------------------------------------------
    # baseline management
    # ------------------------------------------------------------------
    def ensure_baseline(self, case_id: str = "baseline") -> dict:
        """Guarantee a healthy active release; deploy the baseline release
        when the cluster is blank (recorded as fresh-boot behavior)."""
        if self._baseline and self.external_readyz_code() == 200:
            self._baseline["reused"] = True
            return self._baseline
        st = self.state()
        if st and st.get("active_slot") and self.external_readyz_code() == 200:
            self._baseline = {"release_id": st.get("active_release_id"),
                              "generation": st.get("last_successful_generation"),
                              "slot": st.get("active_slot"), "reused": True}
            return self._baseline
        release = self.factory.mint("baseline-init", case_id=f"{case_id}-factory")
        result = self.apply(release, case_id)
        if result.exit_code != 0:
            raise EnvNotProvisioned(
                f"baseline deployment failed (exit {result.exit_code}): "
                + result.combined()[:500])
        info = {"release_id": release.release_id, "generation": release.generation,
                "slot": self.state().get("active_slot"), "reused": False,
                "scenario": "baseline-init"}
        ready = False
        deadline = time.monotonic() + 90
        while time.monotonic() < deadline:
            if self.external_readyz_code() == 200:
                ready = True
                break
            time.sleep(1)
        if not ready:
            raise EnvNotProvisioned("baseline deployed but external entry not healthy")
        self._baseline = info
        return info

    def reset_cluster(self, case_id: str, keep_db: bool = False) -> None:
        """Blank-slate the deployment plane: stop slot containers, archive
        state/journal/events and the Caddy route away, so the next apply is a
        first deploy. `keep_db=True` keeps the migrated schema (the host has
        already boot-migrated; only the deployment plane is blank)."""
        for port in self.cfg.slot_ports.values():
            name = dc.container_for_port(port)
            if name:
                dc.remove_container(name)
        d = Path(self.cfg.deployer.state_dir)
        archive = self.cfg.stage_dir / "logs" / f"state-archive-{time.strftime('%H%M%S')}"
        archive.mkdir(parents=True, exist_ok=True)
        for name in ("journal.json", "state.json"):
            src = d / name
            if src.exists():
                shutil.move(str(src), str(archive / name))
        for f in d.glob("*.jsonl"):
            shutil.move(str(f), str(archive / f.name))
        # 先让内容失效、最后让游标失效，避免中断留下新内容配旧游标。
        for name in ("alerts.jsonl.offset", "alerts.jsonl.lock"):
            src = d / name
            if src.exists():
                shutil.move(str(src), str(archive / name))
        conf = Path(self.cfg.deployer.conf_dir)
        for name in ("Caddyfile", "Caddyfile.prev", "Caddyfile.next"):
            src = conf / name
            if src.exists():
                shutil.move(str(src), str(archive / name))
        blank_caddy = conf / "Caddyfile"
        # 空白路由也必须带独立 admin 块：裸 :80 会被任何 caddy reload 加载后
        # 抢占宿主 :80（历史 503 根因）。
        blank_caddy.write_text(
            "{\n"
            f"\tadmin {self.cfg.deployer.admin_addr}\n"
            "}\n"
            f"{self.cfg.deployer.listen_addr} {{\n"
            "\trespond 503\n"
            "}\n", encoding="utf-8")
        reloaded = run([self.cfg.deployer.caddy_bin, "reload", "--config",
                        str(blank_caddy), "--adapter", "caddyfile"], timeout=30)
        if not reloaded.ok:
            raise EnvNotProvisioned(
                "cannot reload blank Caddy route: " + reloaded.combined()[:300],
                "SHIPMATE_CADDY_BIN")
        if keep_db:
            return
        # fresh database for a true first deploy
        dc.psql_superuser(self.cfg, f"DROP DATABASE IF EXISTS {self.cfg.docker.app_db} WITH (FORCE);")
        self.stage._ensure_database(self.cfg.docker.app_db)

    # ------------------------------------------------------------------
    # fault injection
    # ------------------------------------------------------------------
    def stop_container_for_slot(self, slot: str) -> Optional[str]:
        name = dc.container_for_port(self.cfg.slot_ports[slot])
        if name:
            dc.remove_container(name)
        return name

    def clone_main_db_to(self, target_db: str) -> None:
        """Clone the running app schema (post-migration) into a fixture DB so
        a candidate can be healthy at start and poisoned later."""
        check = dc.psql_superuser(
            self.cfg, f"SELECT count(*) FROM pg_database WHERE datname='{target_db}';")
        if check.ok and check.stdout.strip().endswith("1"):
            dc.psql_superuser(self.cfg,
                              f"DROP DATABASE IF EXISTS {target_db} WITH (FORCE);")
        # CREATE DATABASE ... TEMPLATE 要求模板库无活动连接：在役槽位正连着
        # student_app，必须先断开（随后由重启的候选/旧槽重新建连）。
        dc.psql_superuser(
            self.cfg,
            "SELECT pg_terminate_backend(pid) FROM pg_stat_activity "
            f"WHERE datname = '{self.cfg.docker.app_db}' AND pid <> pg_backend_pid();")
        r = dc.psql_superuser(
            self.cfg,
            f"CREATE DATABASE {target_db} TEMPLATE {self.cfg.docker.app_db} OWNER app_rw;")
        if not r.ok:
            raise EnvNotProvisioned(
                f"clone fixture DB {target_db} failed: {r.stderr[:200]}")

    def revoke_slot_dml(self, db_name: str) -> ProcResult:
        """Poison one blast-radius DB: app_rw keeps connect/ping (readyz stays
        200 on /livez-level checks that only ping) but every DML fails — the
        injected sustained 5xx version fault for DEP02/DATA01."""
        return dc.psql_superuser(
            self.cfg,
            ["REVOKE INSERT, UPDATE, DELETE, SELECT ON ALL TABLES IN SCHEMA public "
             "FROM app_rw;"][0], db=db_name)

    def stop_pg(self) -> ProcResult:
        return run(["docker", "stop", self.cfg.docker.pg_container], timeout=60)

    def start_pg(self) -> ProcResult:
        return run(["docker", "start", self.cfg.docker.pg_container], timeout=120)

    # ------------------------------------------------------------------
    # journal-phase waiting (crash-window targeting for DEP05)
    # ------------------------------------------------------------------
    def wait_journal_phase(self, phases: tuple[str, ...], timeout: float,
                           until: Optional[Callable[[dict], bool]] = None,
                           poll: float = 0.05) -> Optional[dict]:
        """Poll journal.json tightly; returns the matching snapshot dict."""
        def match() -> Optional[dict]:
            j = self.journal()
            if j and j.get("phase") in phases:
                if until is None or until(j):
                    return dict(j)
            return None
        return wait_until(match, timeout=timeout, interval=poll)

    # ------------------------------------------------------------------
    # load generator (availability evidence)
    # ------------------------------------------------------------------
    def loadgen(self, stop_event: Optional[threading.Event] = None,
                duration_s: float = 30.0,
                label: str = "loadgen") -> threading.Thread:
        results: list[dict] = []

        def _worker(event: threading.Event, span: float):
            deadline = time.monotonic() + span
            while not event.is_set() and time.monotonic() < deadline:
                wire = mclient.http_get(self.cfg.entry() + "/api/v1/tasks",
                                        timeout=5)
                results.append({
                    "t": round(time.monotonic(), 3),
                    "status": wire.status, "err": wire.error,
                })
                time.sleep(self.cfg.loadgen_interval_ms / 1000)

        event = stop_event or threading.Event()
        thread = threading.Thread(target=_worker, args=(event, duration_s), daemon=True)
        thread._acceptance_results = results  # type: ignore[attr-defined]
        thread._acceptance_event = event      # type: ignore[attr-defined]
        thread.start()
        return thread

    @staticmethod
    def loadgen_errors(thread: threading.Thread) -> list[dict]:
        results = getattr(thread, "_acceptance_results", [])
        return [r for r in results if r.get("status") != 200 or r.get("err")]

    @staticmethod
    def loadgen_stop(thread: threading.Thread) -> None:
        getattr(thread, "_acceptance_event").set()
        thread.join(timeout=5)
