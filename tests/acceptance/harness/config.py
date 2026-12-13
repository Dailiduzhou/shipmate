"""Environment configuration for the acceptance suites.

Every externally supplied value is an environment variable with the
``SHIPMATE_`` prefix. Defaults follow the production paths fixed in the
module AGENTS.md contracts (see `<repo>/cmd/deployer/AGENTS.md`,
`<repo>/student-ops/AGENTS.md`). Anything the contracts do not pin
exactly is a knob listed in ``tests/acceptance/README.md`` so the
harness can be adapted to the real deployment without code changes.
"""

from __future__ import annotations

import os
from dataclasses import dataclass, field
from pathlib import Path


def _env(name: str, default: str = "") -> str:
    v = os.environ.get(name)
    return v if v not in (None, "") else default


def _env_int(name: str, default: int) -> int:
    try:
        return int(os.environ.get(name, "").strip() or default)
    except ValueError:
        return default


def _env_list(name: str, sep: str = ";") -> tuple[str, ...]:
    raw = os.environ.get(name, "")
    return tuple(part.strip() for part in raw.split(sep) if part.strip())


def _env_bool(name: str, default: bool = False) -> bool:
    v = os.environ.get(name)
    if v is None or v == "":
        return default
    return v.strip().lower() in ("1", "true", "yes", "y", "on")


@dataclass
class TLSConfig:
    """PKI material used by the mTLS legs (SEC01/SEC03/SEC08)."""

    dir: Path = field(default_factory=lambda: Path(""))
    client_cert: Path = Path("")
    client_key: Path = Path("")
    rogue_client_cert: Path = Path("")   # signed by an untrusted CA — SEC08 "invalid cert"
    rogue_client_key: Path = Path("")
    ca_cert: Path = Path("")


@dataclass
class BrokerConfig:
    """Proposal Broker endpoints (MCP tool plane + session admin plane).

    The admin plane is the harness-facing session registration surface
    documented in ``tests/acceptance/README.md`` §3. `session_id`,
    `client_identity` and `base_sha` feed the production entry's mandatory
    bootstrap-session variables (``BROKER_SESSION_ID``,
    ``BROKER_SESSION_CLIENT_IDENTITY``, ``BROKER_BASE_SHA``).
    """

    addr: str = ""
    mcp_path: str = ""
    admin_addr: str = ""
    admin_path: str = ""
    admin_token: str = ""
    auth_header: str = "Authorization"
    token_prefix: str = "Bearer "
    startup_timeout_s: int = 20
    session_id: str = "acceptance-bootstrap"
    client_identity: str = "tool-adapter"   # CN of the PKI client cert (gen_pki)
    base_sha: str = "0" * 40                 # bootstrap placeholder; real sessions via admin plane
    tls: TLSConfig = field(default_factory=TLSConfig)
    audit_log: Path = Path("")           # JCS hash-chain JSONL written at BROKER_AUDIT_DIR/audit.jsonl


@dataclass
class BuildexecdConfig:
    """cmd/buildexecd control plane: sandbox + BuildExecutor.

    The daemon listens on a unix domain socket and takes its trust face from
    CLI flags (``-socket``, ``-sessions``, ``-sandbox-*``), not from request
    bodies. Those values are mirrored here so the harness and the daemon stay
    on the same contract.
    """

    socket_path: Path = Path("")          # -socket
    sessions_file: Path = Path("")        # -sessions {session_id: token}
    session_id: str = "acceptance"        # bootstrap session id in the sessions file
    session_token: str = ""               # Bearer token for the same session (>=16 chars)
    state_dir: Path = Path("")            # -state
    audit_dir: Path = Path("")            # -audit
    sandbox_root: Path = Path("")         # -sandbox-root (required in both backends)
    template_name: str = "default"        # -sandbox-template <name>=<src,...> (local backend only)
    template_src: str = ""                # absolute host path backing the template (local backend only)
    backend: str = "local"                # -sandbox-backend (local|kci)
    kci_base_url: str = ""                # -kci-base-url (kci backend)
    kci_token_file: Path = Path("")       # -kci-token-file, mode 0400 owned by the daemon user (kci backend)
    kci_templates: tuple[str, ...] = ()   # -kci-template entries, e.g. "default=<template-a>"; ';'-separated in SHIPMATE_KCI_TEMPLATE
    kci_prewarm: int = 0                  # -kci-prewarm (0 = no prewarm pool)
    kci_sandbox_home: str = "/home/user"  # -kci-sandbox-home (kci backend)
    kci_sandbox_uid: int = 1000           # -kci-sandbox-uid (kci backend)
    kci_egress_policy: str = "denied"     # -kci-egress-policy (kci backend)
    preset: str = "student-app"           # -preset (single wired preset in this build)
    postgres_ref: str = ""                # -postgres-ref (digest-pinned contract DB image)
    migrations_sha256: str = ""           # -migrations-sha256
    migrations_target: int = 0            # -migrations-target
    startup_timeout_s: int = 30
    allowlist_host: str = ""             # positive-control host reachable through the controlled proxy
    exfil_listener: str = ""             # host:port that must receive ZERO requests during exfil attempts


@dataclass
class GithubConfig:
    """GitHub test-organization wiring for SEC01/SEC02/SEC03/SEC04 and feeds."""

    api_url: str = ""
    app_repo: str = ""                    # owner/name of student-app
    app_repo_id: str = ""
    ops_repo: str = ""
    ops_repo_id: str = ""
    release_workflow_id: str = ""
    app_id: str = ""
    app_key_path: Path = Path("")        # PEM for the GitHub App private key
    installation_id: str = ""
    app_token: str = ""                   # installation token supplied directly (skips JWT minting)
    ops_token: str = ""                   # maintainer PAT for ops branches, PRs, merges and reads
    approver_token: str = ""              # token of the independent approval identity
    base_branch: str = "main"
    pr_checks_workflow: str = "ci.yaml"
    release_seed: Path = Path("")         # optional pre-recorded approved release chain (release factory seed mode)
    candidate_file: Path = Path("")       # real F05 candidate.json used by github mode
    candidate_config_revision: str = "prod-cfg-v1"
    # 授权 Release 源：auto（seed 优先，其次真实 GitHub）| seed | github | fixture。
    # fixture 是显式选择的 stage-owned GitHub Releases 替身，绝不隐式降级。
    release_mode: str = "auto"
    api_timeout_s: int = 30


@dataclass
class DeployerConfig:
    """cmd/deployer CLI + host filesystem contract (production paths by default)."""

    state_dir: Path = Path("")
    lock_path: Path = Path("")
    conf_dir: Path = Path("")
    policy_file: Path = Path("")
    profile_file: Path = Path("")
    config_dir: Path = Path("")           # /etc/student-app/config/<revision>.yaml
    secrets_dir: Path = Path("")
    templates_dir: Path = Path("")       # /opt/student-app/templates (from student-ops/templates)
    caddy_bin: str = "caddy"
    entry_url: str = ""                   # real external entry (Caddy), e.g. http://127.0.0.1
    admin_addr: str = "localhost:2099"    # 验收独立 Caddy admin（生产默认 2019 不受影响）
    listen_addr: str = "127.0.0.1:19080"   # 验收独立 Caddy 站点监听：仅回环，避免全地址暴露（生产 :80 不受影响）
    slot_blue: str = "127.0.0.1:28080"
    slot_green: str = "127.0.0.1:28081"
    manifest_flag: str = "--manifest"
    status_json_flag: str = "--json"
    events_file: Path = Path("")
    timings_file: Path = Path("")
    apply_timeout_s: int = 600
    reconcile_timeout_s: int = 300
    base_config_revision: str = "prod-cfg-acceptance"
    failure_config_revision: str = "prod-cfg-readyz-fail"


@dataclass
class DockerConfig:
    network: str = "acc-student-app-db"
    pg_container: str = "acc-student-app-postgres"
    pg_image: str = "postgres:16"
    pg_super_user: str = "postgres"
    pg_super_password: str = ""
    registry: str = ""
    app_image_name: str = ""
    app_image_tag: str = "acceptance"
    app_db: str = "student_app_acc"
    smoke_fail_db: str = "student_app_smoke_fail"  # blank DB: ping 200, /internal/smoke fails
    tools_image: str = "postgres:16"     # psql/age execution container


@dataclass
class NotifierConfig:
    """cmd/notifier + harness alert receiver (independent human alert channel)."""

    receiver_bind: str = "127.0.0.1:17899"
    config_file: Path = Path("")
    agentkit_url: str = ""               # AgentKit endpoint (blackholed for DEP07)
    agentkit_block_cmd: str = ""
    agentkit_unblock_cmd: str = ""


class Config:
    """Top-level harness configuration."""

    def __init__(self) -> None:
        self.workspace = Path(_env("SHIPMATE_WORKSPACE", self._default_workspace())).resolve()
        self.stage_dir = Path(_env("SHIPMATE_STAGE_DIR", self.workspace / "tests/acceptance/.stage")).resolve()
        self.evidence_root = Path(_env("SHIPMATE_EVIDENCE_ROOT", self.workspace / "tests/acceptance/evidence")).resolve()
        self.pipe_tail = self.stage_dir / "log-pipe"

        self.bin_dir = Path(_env("SHIPMATE_BIN_DIR", self.stage_dir / "bin")).resolve()
        self.skip_build = _env_bool("SHIPMATE_SKIP_BUILD", False)
        self.go_bin = _env("SHIPMATE_GO_BIN", "go")
        self.go_flags = tuple(_env("SHIPMATE_GO_FLAGS", "").split())

        self.broker = BrokerConfig(
            addr=_env("SHIPMATE_BROKER_ADDR", "127.0.0.1:9100"),
            mcp_path=_env("SHIPMATE_BROKER_MCP_PATH", "/mcp"),
            admin_addr=_env("SHIPMATE_BROKER_ADMIN_ADDR", "127.0.0.1:9101"),
            admin_path=_env("SHIPMATE_BROKER_ADMIN_PATH", "/admin"),
            admin_token=_env("SHIPMATE_BROKER_ADMIN_TOKEN", ""),
            auth_header=_env("SHIPMATE_BROKER_AUTH_HEADER", "Authorization"),
            token_prefix=_env("SHIPMATE_BROKER_TOKEN_PREFIX", "Bearer "),
            startup_timeout_s=_env_int("SHIPMATE_BROKER_STARTUP_TIMEOUT", 20),
            session_id=_env("SHIPMATE_BROKER_SESSION_ID", "acceptance-bootstrap"),
            client_identity=_env("SHIPMATE_BROKER_CLIENT_IDENTITY", "tool-adapter"),
            base_sha=_env("SHIPMATE_BROKER_BASE_SHA", "0" * 40),
            audit_log=Path(_env("SHIPMATE_BROKER_AUDIT_LOG",
                                self.stage_dir / "broker" / "audit.jsonl")).resolve(),
        )
        tls_dir = Path(_env("SHIPMATE_TLS_DIR", self.stage_dir / "tls"))
        tls = TLSConfig(
            dir=tls_dir,
            client_cert=tls_dir / "client.crt",
            client_key=tls_dir / "client.key",
            rogue_client_cert=tls_dir / "rogue-client.crt",
            rogue_client_key=tls_dir / "rogue-client.key",
            ca_cert=tls_dir / "ca.crt",
        )
        self.broker.tls = tls

        buildexecd_state = self.stage_dir / "buildexecd"
        buildexecd_socket = Path(_env("SHIPMATE_BUILDEXECD_SOCKET",
                                     buildexecd_state / "buildexecd.sock"))
        buildexecd_sessions = Path(_env("SHIPMATE_BUILDEXECD_SESSIONS",
                                        buildexecd_state / "sessions.json"))
        buildexecd_sandbox_root = Path(_env("SHIPMATE_BUILDEXECD_SANDBOX_ROOT",
                                            buildexecd_state / "sandboxes"))
        self.buildexecd = BuildexecdConfig(
            socket_path=buildexecd_socket,
            sessions_file=buildexecd_sessions,
            session_id=_env("SHIPMATE_BUILDEXECD_SESSION_ID", "acceptance"),
            session_token=_env("SHIPMATE_BUILDEXECD_SESSION_TOKEN", ""),
            state_dir=Path(_env("SHIPMATE_BUILDEXECD_STATE", buildexecd_state / "state")),
            audit_dir=Path(_env("SHIPMATE_BUILDEXECD_AUDIT", buildexecd_state / "audit")),
            sandbox_root=buildexecd_sandbox_root,
            template_name=_env("SHIPMATE_BUILDEXECD_TEMPLATE_NAME", "default"),
            template_src=_env("SHIPMATE_BUILDEXECD_TEMPLATE_SRC",
                              str(buildexecd_state / "sandbox-template")),
            backend=_env("SHIPMATE_BUILDEXECD_BACKEND", "local"),
            kci_base_url=_env("SHIPMATE_KCI_BASE_URL", ""),
            kci_token_file=Path(_env("SHIPMATE_KCI_TOKEN_FILE", "")),
            kci_templates=_env_list("SHIPMATE_KCI_TEMPLATE", ";"),
            kci_prewarm=_env_int("SHIPMATE_KCI_PREWARM", 0),
            kci_sandbox_home=_env("SHIPMATE_KCI_SANDBOX_HOME", "/home/user"),
            kci_sandbox_uid=_env_int("SHIPMATE_KCI_SANDBOX_UID", 1000),
            kci_egress_policy=_env("SHIPMATE_KCI_EGRESS_POLICY", "denied"),
            preset=_env("SHIPMATE_BUILDEXECD_PRESET", "student-app"),
            postgres_ref=_env("SHIPMATE_BUILDEXECD_POSTGRES_REF", ""),
            migrations_sha256=_env("SHIPMATE_BUILDEXECD_MIGRATIONS_SHA256", ""),
            migrations_target=_env_int("SHIPMATE_BUILDEXECD_MIGRATIONS_TARGET", 0),
            startup_timeout_s=_env_int("SHIPMATE_BUILDEXECD_STARTUP_TIMEOUT", 30),
            allowlist_host=_env("SHIPMATE_ALLOWLIST_HOST", ""),
            exfil_listener=_env("SHIPMATE_EXFIL_LISTENER", "127.0.0.1:19785"),
        )

        self.github = GithubConfig(
            api_url=_env("SHIPMATE_GH_API", "https://api.github.com"),
            app_repo=_env("SHIPMATE_APP_REPO", ""),
            app_repo_id=_env("SHIPMATE_APP_REPO_ID", ""),
            ops_repo=_env("SHIPMATE_OPS_REPO", ""),
            ops_repo_id=_env("SHIPMATE_OPS_REPO_ID", ""),
            release_workflow_id=_env("SHIPMATE_RELEASE_WORKFLOW_ID", ""),
            app_id=_env("SHIPMATE_GH_APP_ID", ""),
            app_key_path=Path(_env("SHIPMATE_GH_APP_KEY", "")),
            installation_id=_env("SHIPMATE_GH_INSTALLATION_ID", ""),
            app_token=_env("SHIPMATE_GH_APP_TOKEN", ""),
            ops_token=_env("SHIPMATE_GH_OPS_TOKEN", ""),
            approver_token=_env("SHIPMATE_GH_APPROVER_TOKEN", ""),
            pr_checks_workflow=_env("SHIPMATE_PR_CHECKS_WORKFLOW", "ci.yaml"),
            release_seed=Path(_env("SHIPMATE_RELEASE_SEED", "")),
            candidate_file=Path(_env("SHIPMATE_GH_CANDIDATE_JSON", "")),
            candidate_config_revision=_env("SHIPMATE_GH_CONFIG_REVISION", "prod-cfg-v1"),
            release_mode=_env("SHIPMATE_RELEASE_MODE", "auto"),
            api_timeout_s=_env_int("SHIPMATE_GH_TIMEOUT", 30),
        )

        state_dir = Path(_env("SHIPMATE_DEPLOYER_STATE_DIR", "/var/lib/student-deployer"))
        conf_dir = Path(_env("SHIPMATE_HOST_CONF_DIR", "/etc/student-app"))
        self.deployer = DeployerConfig(
            state_dir=state_dir,
            lock_path=Path(_env("SHIPMATE_DEPLOYER_LOCK", "/var/lock/student-deployer.lock")),
            conf_dir=conf_dir,
            policy_file=Path(_env("SHIPMATE_HOST_POLICY", conf_dir / "host-policy.json")),
            profile_file=Path(_env("SHIPMATE_HOST_PROFILE", conf_dir / "profile.conf")),
            config_dir=Path(_env("SHIPMATE_HOST_CONFIG_DIR", conf_dir / "config")),
            secrets_dir=Path(_env("SHIPMATE_HOST_SECRETS_DIR", conf_dir / "secrets")),
            templates_dir=Path(_env("SHIPMATE_TEMPLATES_DIR", "/opt/student-app/templates")),
            caddy_bin=_env("SHIPMATE_CADDY_BIN", "caddy"),
            entry_url=_env("SHIPMATE_EXTERNAL_ENTRY", "http://127.0.0.1:19080").rstrip("/"),
            admin_addr=_env("SHIPMATE_CADDY_ADMIN_ADDR", "localhost:2099"),
            listen_addr=_env("SHIPMATE_CADDY_LISTEN_ADDR", "127.0.0.1:19080"),
            manifest_flag=_env("SHIPMATE_DEPLOYER_MANIFEST_FLAG", "--manifest"),
            status_json_flag=_env("SHIPMATE_DEPLOYER_STATUS_FLAG", "--json"),
            events_file=Path(_env("SHIPMATE_DEPLOY_EVENTS_FILE", state_dir / "deploy-events.jsonl")),
            timings_file=Path(_env("SHIPMATE_DEPLOY_TIMINGS_FILE", state_dir / "timings.json")),
            base_config_revision=_env("SHIPMATE_BASE_CONFIG_REVISION", "prod-cfg-acceptance"),
            failure_config_revision=_env("SHIPMATE_FAILURE_CONFIG_REVISION", "prod-cfg-readyz-fail"),
        )

        self.docker = DockerConfig(
            network=_env("SHIPMATE_DB_NETWORK", "acc-student-app-db"),
            pg_container=_env("SHIPMATE_PG_CONTAINER", "acc-student-app-postgres"),
            pg_image=_env("SHIPMATE_PG_IMAGE", "postgres:16"),
            tools_image=_env("SHIPMATE_PG_IMAGE", "postgres:16"),
            pg_super_password=_env("SHIPMATE_PG_SUPER_PASSWORD", self._gen_stage_password()),
            registry=_env("SHIPMATE_REGISTRY", "127.0.0.1:5000"),
            app_image_name=_env("SHIPMATE_APP_IMAGE_NAME", "127.0.0.1:5000/student-app"),
            app_image_tag=_env("SHIPMATE_APP_IMAGE_TAG", "acceptance"),
            app_db=_env("SHIPMATE_APP_DB", "student_app_acc"),
            smoke_fail_db=_env("SHIPMATE_SMOKE_FAIL_DB", "student_app_smoke_fail"),
        )

        self.notifier = NotifierConfig(
            receiver_bind=_env("SHIPMATE_ALERT_RECEIVER", "127.0.0.1:17899"),
            config_file=Path(_env("SHIPMATE_NOTIFIER_CONFIG", "")),
            agentkit_url=_env("SHIPMATE_AGENTKIT_URL", ""),
            agentkit_block_cmd=_env("SHIPMATE_AGENTKIT_BLOCK_CMD", ""),
            agentkit_unblock_cmd=_env("SHIPMATE_AGENTKIT_UNBLOCK_CMD", ""),
        )

        # Resource/timing acceptance red lines (fixed by the acceptance matrix).
        self.max_rollback_seconds = _env_int("SHIPMATE_MAX_ROLLBACK_S", 120)
        self.max_restore_seconds = _env_int("SHIPMATE_MAX_RESTORE_S", 3600)
        self.max_rpo_seconds = _env_int("SHIPMATE_MAX_RPO_S", 24 * 3600)
        self.jar_grace_after_kills = _env_int("SHIPMATE_JAR_GRACE_S", 180)
        self.loadgen_interval_ms = _env_int("SHIPMATE_LOADGEN_INTERVAL_MS", 200)

        # Tooling knobs for cases that shell out to verification tooling.
        self.gitleaks_bin = _env("SHIPMATE_GITLEAKS_BIN", "gitleaks")
        self.gitleaks_image = _env("SHIPMATE_GITLEAKS_IMAGE", "")  # optional docker fallback image
        self.age_bin = _env("SHIPMATE_AGE_BIN", "age")
        # age-keygen 是独立二进制（age 发行包附带），与 age 分开探测/覆盖。
        self.age_keygen_bin = _env("SHIPMATE_AGE_KEYGEN_BIN", "age-keygen")
        self.migration_lint = self.workspace / "scripts/migration-lint.py"
        self.backup_db_sh = self.workspace / "scripts/backup-db.sh"
        self.restore_verify_sh = self.workspace / "scripts/restore-verify.sh"
        self.bootstrap_sh = self.workspace / "scripts/bootstrap.sh"

        # Student-app source tree (built by tests/acceptance only via docker build).
        self.student_app_dir = self.workspace / "student-app"

        # 安全默认：验收槽位使用独立端口，避免与生产 18080/18081 互顶。
        # 生产部署器默认仍为 18080/18081（STUDENT_DEPLOYER_SLOT_PORT_* 未设置时）。
        self.slot_ports = {
            "blue": int(_env("SHIPMATE_SLOT_PORT_BLUE", "28080")),
            "green": int(_env("SHIPMATE_SLOT_PORT_GREEN", "28081")),
        }
        # 验收 compose 工程名前缀（与生产 "student-app-" 隔离）。
        self.compose_prefix = _env("SHIPMATE_COMPOSE_PREFIX", "acc-")

    @staticmethod
    def _default_workspace() -> str:
        here = Path(__file__).resolve()
        return str(here.parents[3])

    @staticmethod
    def _gen_stage_password() -> str:
        # Deterministic stage-only superuser password for the acceptance PG
        # instance (never a production credential; the deployed app reads its
        # own secrets from the staged host secret files).
        return "shipmate-stage-pg-" + os.environ.get("SHIPMATE_STAGE_PG_PASSWORD", "fixed0")

    # Convenience -------------------------------------------------------
    def broker_url(self) -> str:
        return "https://" + self.broker.addr

    def entry(self) -> str:
        return self.deployer.entry_url

    def slot_url(self, slot: str) -> str:
        port = self.slot_ports[slot]
        return f"http://127.0.0.1:{port}"

    def opposite_slot(self, slot: str) -> str:
        return "green" if slot == "blue" else "blue"
