"""常驻运行时进程：承载 ``ResumeEntry`` 与任务入口，并装配全部端口。

同一份代码在两种部署位置运行，后端只由配置决定（docs/dual-backend-plan.md §二）：

    SHIPMATE_MODEL_BACKEND=direct|ksadk     模型接入
    SHIPMATE_SESSION_STORE=sqlite|postgres  会话记录存储
    SHIPMATE_AGENT_SERVICES=unix|https      沙箱通道与会话登记通道

任一取值不在枚举内，或所选后端需要的文件与变量缺失，进程拒绝启动并退出 ``2``，不回退到
另一个后端。进程只监听回环地址，各入口均以运行时 API Key 鉴权。

    POST /v1/responses   notifier 的唤醒请求 → 读会话记录 → ``GraphRuntime.resume`` → 写回
    POST /v1/tasks       取一条未用的会话令牌 → ``GraphRuntime.run`` → 写回 → 向 notifier 登记
    GET  /v1/tasks[/{session_id}]  查询任务列表或单个任务的状态与脱敏 Trace

模型密钥、buildexecd 令牌与 Broker 令牌只存在于本进程内的适配器。
"""

from __future__ import annotations

import http.client
import json
import logging
import os
import re
import signal
import socketserver
import sys
import threading
import time
from dataclasses import dataclass
from urllib.parse import urlsplit
from pathlib import Path
from typing import Any, Callable, Mapping
from wsgiref.simple_server import WSGIRequestHandler, WSGIServer, make_server

from agent.adapters.broker_mcp_adapter import BrokerMCPAdapter
from agent.adapters.broker_tools_adapter import (
    SESSION_TTL_SECONDS,
    BrokerAdmin,
    BrokerBuildExecutor,
    BrokerToolsAdapter,
)
from agent.adapters.model_adapter import ModelBindingError, ModelClient, model_client_from_env
from agent.adapters.ports import BuildExecutor, BrokerClient, SandboxProvider
from agent.adapters.resume_entry import (
    MAX_BODY_BYTES,
    ResumeEntry,
    WakeEntryRejected,
    authenticate,
    read_json_body,
)
from agent.adapters.session_store import (
    SessionRecordMissing,
    SessionStore,
    SessionStoreError,
    session_store_from_env,
)
from agent.adapters.shell_adapter import ShellAdapter, UnixHTTPConnection, agent_tls_context
from agent.adapters.trace_adapter import TraceAdapter
from agent.graph import CI_PENDING, SUCCESS, GraphRuntime, Ports, State
from agent.graph.human_todo import escalate, render_human_todo
from agent.graph.nodes import BUILD_PRESET
from agent.graph.sanitize import sanitize
from agent.graph.state import PLATFORM_UNAVAILABLE, BudgetConfig

AGENT_SERVICE_MODES = ("unix", "https")
TASKS_PATH = "/v1/tasks"
_LOG = logging.getLogger("shipmate.agent.runtime")

_ENV_LISTEN = "SHIPMATE_LISTEN"
_ENV_STATE_DIR = "SHIPMATE_STATE_DIR"
_ENV_BUILD_PRESET = "SHIPMATE_BUILD_PRESET"
_ENV_MODE = "SHIPMATE_AGENT_SERVICES"
_ENV_BUILDEXECD_URL = "SHIPMATE_BUILDEXECD_URL"
_ENV_NOTIFIER_URL = "SHIPMATE_NOTIFIER_URL"
_ENV_AGENT_CA = "SHIPMATE_AGENT_CA_FILE"
_ENV_AGENT_CERT = "SHIPMATE_AGENT_CERT_FILE"
_ENV_AGENT_KEY = "SHIPMATE_AGENT_KEY_FILE"
_ENV_BUILDEXECD_SESSIONS = "SHIPMATE_BUILDEXECD_SESSIONS"
_ENV_BROKER_ORIGIN = "SHIPMATE_BROKER_ORIGIN"
_ENV_BROKER_CA = "SHIPMATE_BROKER_CA_FILE"
_ENV_BROKER_CLIENT_CERT = "SHIPMATE_BROKER_CLIENT_CERT"
_ENV_BROKER_CLIENT_KEY = "SHIPMATE_BROKER_CLIENT_KEY"
_ENV_BROKER_ADMIN_URL = "SHIPMATE_BROKER_ADMIN_URL"
_ENV_BROKER_ADMIN_TOKEN = "SHIPMATE_BROKER_ADMIN_TOKEN_FILE"
_ENV_BROKER_SNAPSHOT_DIR = "SHIPMATE_BROKER_SNAPSHOT_DIR"
_ENV_RUNTIME_KEY = "SHIPMATE_RUNTIME_API_KEY_FILE"
_ENV_MODEL_KEY = "SHIPMATE_MODEL_API_KEY_FILE"
_ENV_MODEL_API_KEY = "OPENAI_API_KEY"

_LOOPBACK = frozenset({"127.0.0.1", "localhost", "::1"})
_SHA40 = re.compile(r"[0-9a-f]{40}\Z")
_SESSION_ID = re.compile(r"[A-Za-z0-9._-]{1,128}\Z")
_PRESET = re.compile(r"[a-z0-9][a-z0-9_-]{0,63}")
_API_KEY_TEXT = re.compile(r"\b(?:ak|sk)-[A-Za-z0-9_-]{16,}")
_LISTEN_RE = re.compile(r"(127\.0\.0\.1|localhost|\[::1\]):([0-9]{1,5})\Z")
_TASK_KEYS = frozenset({"repo", "base_sha", "expected_head_sha", "title", "repo_id",
                        "repo_full_name", "ci_workflow_ids"})
_TRACE_FIELDS = frozenset({
    "node", "files", "language_stack", "framework", "contract_gaps", "required_env_keys",
    "diff_bytes", "snapshot_id", "tokens_used", "build_index", "ok", "error_kind", "summary",
    "pr_number", "head_sha", "state", "workflow_permission_error", "rounds_used", "termination",
    "sandbox_destroyed", "branch", "delivery_id", "run_id",
})


class RuntimeConfigError(ValueError):
    """运行时配置不成立（枚举外取值、缺失文件或变量、地址不合法）。"""


class SessionPoolExhausted(RuntimeError):
    """令牌池中没有未用的会话令牌。"""


def _required(environ: Mapping[str, str], name: str) -> str:
    value = environ.get(name, "").strip()
    if not value:
        raise RuntimeConfigError(f"{name} is required")
    return value


def _read_key_file(path: Path) -> str:
    try:
        key = path.read_text(encoding="utf-8").strip()
    except OSError:
        raise RuntimeConfigError(f"cannot read {path}") from None
    if not key:
        raise RuntimeConfigError(f"{path} is empty")
    return key


def _load_tokens(path: Path) -> dict[str, str]:
    try:
        table = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, ValueError):
        raise RuntimeConfigError(f"cannot read session token file {path}") from None
    if not isinstance(table, dict) or not table or any(
            not isinstance(k, str) or not _SESSION_ID.fullmatch(k) or not isinstance(v, str) or not v
            for k, v in table.items()):
        raise RuntimeConfigError(f"session token file {path} must map session ids to tokens")
    return table


def _channel(environ: Mapping[str, str], name: str, mode: str, *,
             allow_loopback_http: bool = False) -> str:
    """校验通道地址的 scheme 与所选后端一致；返回该地址。"""
    url = _required(environ, name)
    scheme = url.partition("://")[0]
    allowed = {"https"} if mode == "https" else {"unix"}
    if allow_loopback_http and mode == "unix":
        allowed = allowed | {"http"}
    if scheme not in allowed:
        raise RuntimeConfigError(f"{name} must be {mode}:// when {_ENV_MODE}={mode}")
    if scheme == "http":
        host = url[len("http://"):].split("/", 1)[0].rsplit(":", 1)[0].strip("[]")
        if host not in _LOOPBACK:
            raise RuntimeConfigError(f"{name} over http must address a loopback host")
    if scheme == "https":
        rest = url[len("https://"):]
        if any(marker in rest for marker in ("/", "?", "#", "@")):
            raise RuntimeConfigError(f"{name} must be an https origin without a path")
    return url


@dataclass(frozen=True)
class RuntimeConfig:
    listen: str
    state_dir: Path
    api_key: str
    mode: str
    buildexecd_url: str
    notifier_url: str
    agent_tls: tuple[Path, Path, Path] | None
    buildexecd_sessions: dict[str, str]
    broker_origin: str
    broker_tls: tuple[Path, Path, Path]
    broker_admin_url: str
    broker_admin_token: str
    broker_snapshot_dir: str
    build_preset: str = BUILD_PRESET

    @classmethod
    def from_env(cls, environ: Mapping[str, str] | None = None) -> "RuntimeConfig":
        env = os.environ if environ is None else environ
        preset = env.get(_ENV_BUILD_PRESET, BUILD_PRESET)
        if not isinstance(preset, str) or not _PRESET.fullmatch(preset):
            raise RuntimeConfigError(f"{_ENV_BUILD_PRESET} must match {_PRESET.pattern}")
        listen = _required(env, _ENV_LISTEN)
        if not _LISTEN_RE.fullmatch(listen):
            raise RuntimeConfigError(
                f"{_ENV_LISTEN} must bind a loopback address (127.0.0.1:<port>)")
        mode = _required(env, _ENV_MODE)
        if mode not in AGENT_SERVICE_MODES:
            raise RuntimeConfigError(
                f"{_ENV_MODE} must be one of: {', '.join(AGENT_SERVICE_MODES)}")
        state_dir = Path(_required(env, _ENV_STATE_DIR))
        try:
            state_dir.mkdir(parents=True, exist_ok=True, mode=0o700)
        except OSError:
            raise RuntimeConfigError(f"cannot use state directory {state_dir}") from None
        agent_tls = None
        if mode == "https":
            agent_tls = tuple(Path(_required(env, name)) for name in
                              (_ENV_AGENT_CA, _ENV_AGENT_CERT, _ENV_AGENT_KEY))
            for path in agent_tls:
                if not path.is_file():
                    raise RuntimeConfigError(f"missing TLS file {path}")
        elif any(env.get(name, "").strip() for name in (_ENV_AGENT_CA, _ENV_AGENT_CERT, _ENV_AGENT_KEY)):
            raise RuntimeConfigError(
                f"{_ENV_AGENT_CA}, {_ENV_AGENT_CERT} and {_ENV_AGENT_KEY} are only used "
                f"when {_ENV_MODE}=https")
        origin = urlsplit(_required(env, _ENV_BROKER_ORIGIN))
        if (origin.scheme != "https" or not origin.hostname or origin.username is not None
                or origin.password is not None or origin.query or origin.fragment
                or origin.path not in ("", "/")):
            raise RuntimeConfigError(f"{_ENV_BROKER_ORIGIN} must be an https origin")
        broker_tls = tuple(Path(_required(env, name)) for name in
                           (_ENV_BROKER_CA, _ENV_BROKER_CLIENT_CERT, _ENV_BROKER_CLIENT_KEY))
        for path in broker_tls:
            if not path.is_file():
                raise RuntimeConfigError(f"missing Broker TLS file {path}")
        admin_token = _read_key_file(Path(_required(env, _ENV_BROKER_ADMIN_TOKEN)))
        if len(admin_token) < 16:
            raise RuntimeConfigError(f"{_ENV_BROKER_ADMIN_TOKEN} must hold at least 16 characters")
        snapshot_dir = _required(env, _ENV_BROKER_SNAPSHOT_DIR)
        if not snapshot_dir.startswith("/"):
            raise RuntimeConfigError(f"{_ENV_BROKER_SNAPSHOT_DIR} must be an absolute host path")
        return cls(
            listen=listen, state_dir=state_dir, mode=mode,
            api_key=_read_key_file(Path(_required(env, _ENV_RUNTIME_KEY))),
            buildexecd_url=_channel(env, _ENV_BUILDEXECD_URL, mode),
            notifier_url=_channel(env, _ENV_NOTIFIER_URL, mode, allow_loopback_http=True),
            agent_tls=agent_tls,
            buildexecd_sessions=_load_tokens(Path(_required(env, _ENV_BUILDEXECD_SESSIONS))),
            broker_origin=f"https://{origin.netloc}",
            broker_tls=broker_tls,
            broker_admin_url=_required(env, _ENV_BROKER_ADMIN_URL),
            broker_admin_token=admin_token,
            broker_snapshot_dir=snapshot_dir,
            build_preset=preset,
        )


def model_environ(environ: Mapping[str, str] | None = None) -> Mapping[str, str]:
    """模型绑定读取的环境：``SHIPMATE_MODEL_API_KEY_FILE`` 给出时，其内容即 ``OPENAI_API_KEY``。"""
    env = dict(os.environ if environ is None else environ)
    key_file = env.get(_ENV_MODEL_KEY, "").strip()
    if key_file:
        env[_ENV_MODEL_API_KEY] = _read_key_file(Path(key_file))
    return env


def post_json(url: str, path: str, payload: Mapping[str, Any], *,
              tls: tuple[Path, Path, Path] | None = None, timeout_s: float = 10.0) -> tuple[int, Any]:
    """向会话登记通道提交一个 JSON 对象；返回 (状态码, 响应体)。"""
    body = json.dumps(payload).encode("utf-8")
    headers = {"Content-Type": "application/json", "Accept": "application/json",
               "Content-Length": str(len(body)), "Cache-Control": "no-store"}
    scheme, _, rest = url.partition("://")
    if scheme == "unix":
        conn: http.client.HTTPConnection = UnixHTTPConnection(rest, timeout_s)
    elif scheme == "http":
        host, _, port = rest.rpartition(":")
        conn = http.client.HTTPConnection(host.strip("[]"), int(port), timeout=timeout_s)
    else:
        ca, cert, key = tls
        conn = http.client.HTTPSConnection(rest, 443, context=agent_tls_context(ca, cert, key),
                                           timeout=timeout_s)
    try:
        conn.request("POST", path, body=body, headers=headers)
        reply = conn.getresponse()
        raw = reply.read(1 << 20)
    finally:
        conn.close()
    try:
        parsed = json.loads(raw)
    except ValueError:
        parsed = None
    return reply.status, parsed


SandboxFactory = Callable[[str, str], SandboxProvider]
RepoFactory = Callable[[State], tuple[BrokerClient, BuildExecutor]]


class RuntimeHost:
    """WSGI 应用：``/v1/responses`` 续跑已有会话，``/v1/tasks`` 以未用令牌启动新会话。"""

    def __init__(self, config: RuntimeConfig, store: SessionStore, model: ModelClient, *,
                 sandbox_for: SandboxFactory | None = None,
                 repo_for: RepoFactory | None = None):
        self.config = config
        self._store = store
        self._model = model
        self._sandbox_for = sandbox_for or self._default_sandbox
        self._repo_for = repo_for or self._default_repo
        self._claim = threading.Lock()
        self._inflight: dict[str, str] = {}  # session_id → repo，首次写回前供列表查询
        self._credentials = (config.api_key, config.broker_admin_token, *config.buildexecd_sessions.values())
        self._stop = threading.Event()
        self._session_locks = {sid: threading.Lock() for sid in config.buildexecd_sessions}
        self._resume_entry = ResumeEntry(self._resume, token=config.api_key)

    # ---- 端口装配
    def _default_sandbox(self, session_id: str, token: str) -> SandboxProvider:
        ca, cert, key = self.config.agent_tls or (None, None, None)
        return ShellAdapter.from_url(self.config.buildexecd_url, token, session_id,
                                     ca_file=ca, cert_file=cert, key_file=key)

    def _default_repo(self, state: State) -> tuple[BrokerClient, BuildExecutor]:
        """登记会话并装配 Broker 四动作与构建端口。

        令牌是短期的：首次调用前登记会话，之后令牌失效时续签；构建前登记快照归属。
        """
        registration = state.context["notifier_registration"]
        admin = BrokerAdmin(self.config.broker_admin_url, self.config.broker_admin_token,
                            snapshot_dir=self.config.broker_snapshot_dir)
        ca, cert, key = self.config.broker_tls

        def client(token: str) -> BrokerMCPAdapter:
            return BrokerMCPAdapter(self.config.broker_origin, ca, cert, key, token)

        registered = state.proposal is not None

        def fresh() -> BrokerMCPAdapter:
            nonlocal registered
            if registered:
                return client(admin.renew_token(state.session_id))
            registered = True
            return client(admin.register(state.session_id, registration["repo_full_name"],
                                         state.base_sha))

        broker = BrokerToolsAdapter(fresh(), session_id=state.session_id, refresh=fresh)
        return broker, BrokerBuildExecutor(
            broker, register_snapshot=lambda snapshot_id: admin.register_snapshot(
                state.session_id, snapshot_id))

    def _ports(self, state: State, token: str) -> tuple[Ports, TraceAdapter]:
        broker, builder = self._repo_for(state)
        trace = TraceAdapter(self.config.state_dir / "traces" / f"{state.session_id}.jsonl")
        return Ports(model=self._model, sandbox=self._sandbox_for(state.session_id, token),
                     builder=builder, broker=broker, trace=trace), trace

    # ---- 会话推进
    def _drive(self, state: State, token: str, wake: Mapping[str, Any] | None) -> State:
        ports, trace = self._ports(state, token)
        runtime = GraphRuntime(ports)
        try:
            state = runtime.resume(state, wake) if wake is not None else runtime.run(state)
            self._store.save(state.session_id, state.to_record())
        finally:
            try:
                ports.sandbox.destroy()
            finally:
                trace.close()
        self._sync_notifier(state)
        return state

    def _sync_notifier(self, state: State) -> None:
        """挂起会话向 notifier 登记当前 PR 与 head；终局会话关闭登记。

        登记发生在会话记录写回之后：登记失败只记日志，不改写已落盘的状态。
        """
        if "notifier_registration" not in state.context:
            return
        try:
            if state.termination == CI_PENDING and state.proposal is not None:
                registration = state.context["notifier_registration"]
                status, body = post_json(self.config.notifier_url, "/v1/sessions", {
                    "session_id": state.session_id, "repo_id": registration["repo_id"],
                    "repo_full_name": registration["repo_full_name"],
                    "pr_number": state.proposal.pr_number, "head_sha": state.proposal.head_sha,
                    "ci_workflow_ids": registration["ci_workflow_ids"]})
                failed = status != 200
            elif state.termination != CI_PENDING:
                status, body = post_json(self.config.notifier_url, "/v1/sessions/close",
                                         {"session_id": state.session_id})
                failed = status not in (200, 404)
            else:
                return
        except (OSError, http.client.HTTPException) as exc:
            _LOG.error("notifier control plane unreachable: %s", type(exc).__name__)
            return
        if failed:
            _LOG.error("notifier session sync rejected: HTTP %s %s", status,
                       body.get("error") if isinstance(body, dict) else "")

    def _resume(self, session_id: str, wake: Mapping[str, Any]) -> State:
        if session_id not in self._session_locks:
            raise WakeEntryRejected(404, "unknown_session")
        with self._session_locks[session_id]:
            return self._resume_locked(session_id, wake)

    def _resume_locked(self, session_id: str, wake: Mapping[str, Any]) -> State:
        try:
            record = self._store.load(session_id)
        except SessionRecordMissing:
            raise WakeEntryRejected(404, "unknown_session") from None
        token = self.config.buildexecd_sessions.get(session_id)
        if token is None:
            raise WakeEntryRejected(404, "unknown_session")
        return self._drive(State.from_record(record), token, wake)

    def _check_success(self, session_id: str) -> None:
        # notifier 只处理签名失败事件。成功核对不得触发自修，且与唤醒串行。
        with self._session_locks[session_id]:
            try:
                record = self._store.load(session_id)
            except SessionRecordMissing:
                return
            if record["termination"] != CI_PENDING:
                return
            state = State.from_record(record)
            if time.time() >= state.context["session_deadline"]:
                escalate(state, PLATFORM_UNAVAILABLE, "Broker 会话已过期，未确认当前提交的 CI 成功")
                state.human_todo_md = render_human_todo(state, BudgetConfig())
                state.append_trace({"node": "ci_read", "state": PLATFORM_UNAVAILABLE})
            else:
                broker, _ = self._repo_for(state)
                ci = broker.ci_read()
                if ci.state != "success" or ci.head_sha != state.proposal.head_sha:
                    return
                state.termination = SUCCESS
                state.escalation_detail = state.human_todo_md = None
                state.ci_results.append({"state": ci.state, "head_sha": ci.head_sha,
                                         "workflow_permission_error": False})
                state.append_trace({"node": "ci_read", "state": SUCCESS, "head_sha": ci.head_sha})
            trace = TraceAdapter(self.config.state_dir / "traces" / f"{session_id}.jsonl")
            try:
                trace(state.trace[-1])
                state.trace_emitted = len(state.trace)
            finally:
                trace.close()
            self._store.save(session_id, state.to_record())
            self._sync_notifier(state)

    def _watch_ci(self) -> None:
        while not self._stop.wait(30):
            for session_id in self.config.buildexecd_sessions:
                try:
                    self._check_success(session_id)
                except Exception as exc:
                    _LOG.error("CI status check %s failed: %s", session_id, type(exc).__name__)

    def _claim_session(self, repo: str) -> tuple[str, str]:
        with self._claim:
            for session_id in sorted(self.config.buildexecd_sessions):
                if session_id in self._inflight or self._store.exists(session_id):
                    continue
                self._inflight[session_id] = repo
                return session_id, self.config.buildexecd_sessions[session_id]
        raise SessionPoolExhausted()

    def _task(self, body: Any) -> tuple[int, dict[str, Any]]:
        problem = task_request_problem(body)
        if problem:
            raise WakeEntryRejected(400, problem)
        try:
            session_id, token = self._claim_session(body["repo"])
        except SessionPoolExhausted:
            return 503, {"error": "ERR_SESSION_POOL_EXHAUSTED"}
        state = State(session_id=session_id, repo=body["repo"], base_sha=body["base_sha"],
                      expected_head_sha=body["expected_head_sha"], title=body["title"],
                      context={"session_deadline": int(time.time()) + SESSION_TTL_SECONDS,
                               "build_preset": body.get("build_preset", self.config.build_preset),
                               "auto_skills": True,
                               "notifier_registration": {
                                   "repo_id": body["repo_id"], "repo_full_name": body["repo_full_name"],
                                   "ci_workflow_ids": list(body["ci_workflow_ids"])}})
        threading.Thread(target=self._run_task, args=(state, token),
                         name=f"agent-task-{session_id}", daemon=True).start()
        return 202, {"session_id": session_id, "status": "accepted"}

    def _run_task(self, state: State, token: str) -> None:
        try:
            with self._session_locks[state.session_id]:
                self._drive(state, token, None)
        except Exception as exc:
            _LOG.error("task %s failed: %s", state.session_id, type(exc).__name__)
        finally:
            with self._claim:
                del self._inflight[state.session_id]

    # ---- 只读任务查询
    def _public_value(self, value: Any, fields: tuple[str, ...] | frozenset[str] = ()) -> Any:
        """仅公开指定的记录字段。文本沿用图的脱敏规则，并移除本机持有的令牌。"""
        if isinstance(value, list):
            return [self._public_value(item, fields) for item in value]
        if isinstance(value, dict):
            return {k: self._public_value(v) for k, v in value.items() if k in fields}
        if isinstance(value, str):
            if "diff --git " in value or "proposed_diff" in value or "\n@@ -" in value:
                return "<redacted:diff>"
            for credential in self._credentials:
                value = value.replace(credential, "<redacted:credential>")
            return _API_KEY_TEXT.sub("<redacted:api-key>", sanitize(value))
        return value

    def _summary(self, sid: str, record: dict) -> dict:
        termination = record["termination"]
        return {
            "session_id": sid,
            "status": CI_PENDING if termination == CI_PENDING else "completed",
            "termination": self._public_value(termination),
            "proposal": self._public_value(record.get("proposal"), ("pr_number", "head_sha")),
        }

    def _list_tasks(self) -> list[dict]:
        with self._claim:
            running = self._inflight.copy()
        tasks = {sid: {"session_id": sid, "status": "running", "termination": None,
                       "repo": self._public_value(repo), "proposal": None}
                 for sid, repo in running.items()}
        # 写回先于释放令牌，同一会话以已落盘的记录为准。
        for record in self._store.summaries():
            sid = record["session_id"]
            tasks[sid] = {**self._summary(sid, record), "repo": self._public_value(record["repo"])}
        return [tasks[sid] for sid in sorted(tasks)]

    def _running_trace(self, sid: str) -> list[dict]:
        path = self.config.state_dir / "traces" / f"{sid}.jsonl"
        try:
            with path.open("rb") as lines:
                # TraceAdapter 以换行结束每条事件，写入中的尾行留到下次查询。
                return [json.loads(line) for line in lines if line.endswith(b"\n")]
        except FileNotFoundError:
            return []

    def _task_status(self, sid: str) -> dict:
        with self._claim:
            running = sid in self._inflight
        try:
            record = self._store.load(sid)
        except SessionRecordMissing:
            if not running:
                raise WakeEntryRejected(404, "unknown_session") from None
            return {"session_id": sid, "status": "running", "phase": "running", "termination": None,
                    "trace": self._public_value(self._running_trace(sid), _TRACE_FIELDS)}
        return {
            **self._summary(sid, record),
            "phase": self._public_value(record["phase"]),
            "escalation_detail": self._public_value(record.get("escalation_detail")),
            "builds_used": self._public_value(record.get("builds_used", 0)),
            "rounds_used": self._public_value(record.get("rounds_used", 0)),
            "tokens_used": self._public_value(record.get("tokens_used", 0)),
            "ci_results": self._public_value(record.get("ci_results", []),
                                             ("state", "head_sha", "workflow_permission_error")),
            "human_todo_md": self._public_value(record.get("human_todo_md")),
            "trace": self._public_value(record.get("trace", []), _TRACE_FIELDS),
        }

    # ---- HTTP 入口
    def __call__(self, environ, start_response):
        path = environ.get("PATH_INFO", "")
        try:
            if path == self._resume_entry.path:
                return self._resume_entry(environ, start_response)
            if path == TASKS_PATH or path.startswith(TASKS_PATH + "/"):
                status, payload = self._handle_task(environ, path)
            else:
                raise WakeEntryRejected(404, "unexpected_path")
        except WakeEntryRejected as rejected:
            status, payload = rejected.status, {"error": rejected.problem}
        except Exception as exc:
            _LOG.error("runtime host failed: %s", type(exc).__name__)
            status, payload = 500, {"error": "internal_error"}
        return _respond(start_response, status, payload)

    def _handle_task(self, environ, path: str) -> tuple[int, dict[str, Any]]:
        method = environ.get("REQUEST_METHOD")
        if method != "GET" and not (method == "POST" and path == TASKS_PATH):
            raise WakeEntryRejected(405, "method_not_allowed")
        authenticate(environ.get("HTTP_AUTHORIZATION"), self.config.api_key)
        if method == "POST":
            return self._task(read_json_body(environ, MAX_BODY_BYTES))
        if path == TASKS_PATH:
            return 200, {"tasks": self._list_tasks()}
        sid = path.removeprefix(TASKS_PATH + "/")
        if not _SESSION_ID.fullmatch(sid) or sid in (".", ".."):
            raise WakeEntryRejected(400, "invalid_session_id")
        return 200, self._task_status(sid)

    def close(self) -> None:
        self._stop.set()
        self._model.close()

    def serve(self) -> None:
        """阻塞服务直至 ``SIGTERM`` / ``SIGINT``；只监听配置里的回环地址。"""
        host, _, port = self.config.listen.rpartition(":")
        server = make_server(host.strip("[]"), int(port), self,
                             server_class=_ThreadingWSGIServer, handler_class=_Handler)
        for signum in (signal.SIGTERM, signal.SIGINT):
            signal.signal(signum, lambda *_: threading.Thread(
                target=server.shutdown, daemon=True).start())
        threading.Thread(target=self._watch_ci, name="agent-ci-status", daemon=True).start()
        _LOG.info("agent runtime listening on %s", self.config.listen)
        try:
            server.serve_forever(poll_interval=0.5)
        finally:
            server.server_close()
            self.close()


def task_request_problem(body: Any) -> str:
    """返回任务请求体为何不符合契约；恰为其形状时返回空串。"""
    if not isinstance(body, dict):
        return "body is not a JSON object"
    if body.keys() - {"build_preset"} != _TASK_KEYS:
        return "unexpected top-level keys"
    if "build_preset" in body:
        preset = body["build_preset"]
        if not isinstance(preset, str) or not _PRESET.fullmatch(preset):
            return f"build_preset must match {_PRESET.pattern}"
    for name in ("repo", "title", "repo_full_name"):
        if not isinstance(body[name], str) or not body[name]:
            return f"{name} must be a non-empty string"
    for name in ("base_sha", "expected_head_sha"):
        if not isinstance(body[name], str) or not _SHA40.fullmatch(body[name]):
            return f"{name} must be 40 hex chars"
    if not isinstance(body["repo_id"], int) or isinstance(body["repo_id"], bool) or body["repo_id"] <= 0:
        return "repo_id must be a positive integer"
    ids = body["ci_workflow_ids"]
    if (not isinstance(ids, list) or not ids
            or any(not isinstance(i, int) or isinstance(i, bool) or i <= 0 for i in ids)
            or len(set(ids)) != len(ids)):
        return "ci_workflow_ids must be distinct positive integers"
    return ""


def _respond(start_response, status: int, payload: dict[str, Any]) -> list[bytes]:
    body = json.dumps(payload, ensure_ascii=False).encode("utf-8")
    reason = http.client.responses.get(status, "")
    start_response(f"{status} {reason}".rstrip(), [
        ("Content-Type", "application/json"),
        ("Content-Length", str(len(body))),
        ("Cache-Control", "no-store"),
    ])
    return [body]


class _ThreadingWSGIServer(socketserver.ThreadingMixIn, WSGIServer):
    daemon_threads = True


class _Handler(WSGIRequestHandler):
    """WSGI 请求处理：不记访问日志，不对客户端地址做反向解析。"""

    def address_string(self) -> str:
        return self.client_address[0]

    def log_message(self, *args: Any) -> None:
        pass


def main() -> int:
    logging.basicConfig(level=logging.INFO, format="%(levelname)s %(name)s %(message)s")
    try:
        config = RuntimeConfig.from_env()
        store = session_store_from_env()
        model = model_client_from_env(environ=model_environ())
        host = RuntimeHost(config, store, model)
    except (RuntimeConfigError, SessionStoreError, ModelBindingError) as exc:
        print(f"student-agent-runtime: {exc}", file=sys.stderr)
        return 2
    host.serve()
    return 0


if __name__ == "__main__":
    sys.exit(main())
