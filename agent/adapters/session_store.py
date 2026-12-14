"""会话记录存储：``SessionStore`` 端口与 ``sqlite`` / ``postgres`` 两种实现。

两种实现都按 ``session_id`` 读写 ``State.to_record()`` 的记录。``sqlite`` 用标准库
``sqlite3`` 写状态目录下的单文件；``postgres`` 用标准库实现的 PostgreSQL v3 线协议
（TLS、MD5 与 SCRAM-SHA-256 认证、扩展查询）读写 ``agent_sessions`` 表，表结构由
``session_schema.sql`` 提供。存储不可读写、记录缺失或损坏均抛错，由入口映射为 ``500``。
"""

from __future__ import annotations

import base64
import hashlib
import hmac
import json
import os
import secrets
import socket
import sqlite3
import ssl
import struct
import threading
from contextlib import closing
from pathlib import Path
from typing import Any, Mapping, Protocol
from urllib.parse import parse_qs, unquote, urlsplit

SESSION_STORES = ("sqlite", "postgres")
_ENV_SESSION_STORE = "SHIPMATE_SESSION_STORE"
_ENV_STATE_DIR = "SHIPMATE_STATE_DIR"
_ENV_DSN = "KSADK_LANGGRAPH_CHECKPOINT_DSN"
SQLITE_FILENAME = "agent_sessions.sqlite3"
_TABLE = "agent_sessions"
_TIMEOUT_S = 10.0


class SessionStoreError(RuntimeError):
    """会话存储不可读写或记录损坏；文本不含 DSN 与口令。"""


class SessionRecordMissing(SessionStoreError):
    """存储中没有该 ``session_id`` 的记录。"""


class SessionStore(Protocol):
    def load(self, session_id: str) -> dict[str, Any]: ...
    def save(self, session_id: str, record: Mapping[str, Any]) -> None: ...
    def exists(self, session_id: str) -> bool: ...
    def summaries(self) -> list[dict[str, Any]]: ...


def _decode_record(raw: Any) -> dict[str, Any]:
    try:
        record = json.loads(raw) if isinstance(raw, (str, bytes)) else raw
    except ValueError:
        record = None
    if not isinstance(record, dict):
        raise SessionStoreError("session record is not a JSON object")
    return record


class SqliteSessionStore:
    """状态目录下的单文件存储；每次操作独立连接，进程内串行。"""

    def __init__(self, path: str | os.PathLike):
        self._path = Path(path)
        self._path.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
        if not self._path.exists():
            os.close(os.open(self._path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600))
        os.chmod(self._path, 0o600)
        self._guard = threading.Lock()
        self._run(
            f"CREATE TABLE IF NOT EXISTS {_TABLE} ("
            "session_id TEXT PRIMARY KEY, record TEXT NOT NULL, updated_at TEXT NOT NULL)")

    def _run(self, sql: str, *params: str) -> list[tuple[Any, ...]]:
        with self._guard, closing(self._connect()) as conn:
            try:
                with conn:
                    return conn.execute(sql, params).fetchall()
            except sqlite3.Error as exc:
                raise SessionStoreError(
                    f"sqlite session store is unusable: {type(exc).__name__}") from None

    def _connect(self) -> sqlite3.Connection:
        try:
            return sqlite3.connect(self._path, timeout=_TIMEOUT_S)
        except sqlite3.Error as exc:
            raise SessionStoreError(
                f"sqlite session store is unusable: {type(exc).__name__}") from None

    def load(self, session_id: str) -> dict[str, Any]:
        rows = self._run(f"SELECT record FROM {_TABLE} WHERE session_id = ?", session_id)
        if not rows:
            raise SessionRecordMissing(f"no session record for {session_id}")
        return _decode_record(rows[0][0])

    def save(self, session_id: str, record: Mapping[str, Any]) -> None:
        self._run(
            f"INSERT INTO {_TABLE} (session_id, record, updated_at) VALUES (?, ?, strftime('%s','now')) "
            f"ON CONFLICT(session_id) DO UPDATE SET record = excluded.record, "
            f"updated_at = excluded.updated_at",
            session_id, json.dumps(dict(record), ensure_ascii=False, sort_keys=True))

    def exists(self, session_id: str) -> bool:
        return bool(self._run(f"SELECT 1 FROM {_TABLE} WHERE session_id = ?", session_id))

    def summaries(self) -> list[dict[str, Any]]:
        rows = self._run(
            "SELECT json_object('session_id', session_id, 'repo', json_extract(record, '$.repo'), "
            "'termination', json_extract(record, '$.termination'), "
            f"'proposal', json_extract(record, '$.proposal')) FROM {_TABLE}")
        return [_decode_record(row[0]) for row in rows]


# ---- PostgreSQL v3 线协议（仅标准库）----

_SSL_MODES = ("disable", "verify-ca", "verify-full")
_PROTOCOL = 196608          # 3.0
_SSL_REQUEST = 80877103
_CB_NAME = "tls-server-end-point"
_CB_HEADER = f"p={_CB_NAME},,"


def _b64(data: bytes) -> str:
    return base64.b64encode(data).decode("ascii")


def _unb64(text: str) -> bytes:
    try:
        return base64.b64decode(text, validate=True)
    except (ValueError, TypeError):
        raise SessionStoreError("postgres SCRAM message is not valid base64") from None


def _fields(message: str) -> dict[str, str]:
    parts = message.split(",")
    if not parts or any("=" not in part for part in parts):
        raise SessionStoreError("postgres SCRAM message is malformed")
    return dict(part.split("=", 1) for part in parts)


def _saslname(user: str) -> str:
    return user.replace("=", "=3D").replace(",", "=2C")


def _scram_keys(password: str, server_first: str) -> tuple[bytes, bytes]:
    fields = _fields(server_first)
    iterations = int(fields["i"]) if fields.get("i", "").isdigit() else 0
    if iterations <= 0:
        raise SessionStoreError("postgres SCRAM server-first message is invalid")
    salted = hashlib.pbkdf2_hmac("sha256", password.encode("utf-8"), _unb64(fields["s"]),
                                 iterations)
    return (hmac.new(salted, b"Client Key", hashlib.sha256).digest(),
            hmac.new(salted, b"Server Key", hashlib.sha256).digest())


class _PgWire:
    """一条连接：启动、认证、扩展查询；``run`` 返回全部文本行。"""

    def __init__(self, dsn: str):
        self._cfg = _parse_dsn(dsn)
        self._sock: socket.socket | ssl.SSLSocket | None = None

    def run(self, sql: str, params: tuple[str, ...]) -> list[tuple[str, ...]]:
        try:
            self._connect()
            self._query(sql, params)
            return self._collect()
        except SessionStoreError:
            raise
        except (OSError, ValueError, struct.error) as exc:
            raise SessionStoreError(
                f"postgres connection failed: {type(exc).__name__}") from None
        finally:
            self.close()

    def close(self) -> None:
        if self._sock is not None:
            try:
                self._send(b"X", b"")
            except OSError:
                pass
            self._sock.close()
            self._sock = None

    # ---- 报文原语
    def _send(self, kind: bytes, body: bytes) -> None:
        self._sock.sendall(kind + struct.pack("!I", len(body) + 4) + body)

    def _read(self, size: int) -> bytes:
        data = b""
        while len(data) < size:
            chunk = self._sock.recv(size - len(data))
            if not chunk:
                raise SessionStoreError("postgres closed the connection")
            data += chunk
        return data

    def _message(self) -> tuple[bytes, bytes]:
        kind = self._read(1)
        return kind, self._read(struct.unpack("!I", self._read(4))[0] - 4)

    # ---- 连接与认证
    def _connect(self) -> None:
        cfg = self._cfg
        self._sock = socket.create_connection((cfg["host"], cfg["port"]), timeout=_TIMEOUT_S)
        if cfg["sslmode"] != "disable":
            self._start_tls()
        body = struct.pack("!I", _PROTOCOL) + "".join(
                f"{key}\0{value}\0" for key, value in (
                    ("user", cfg["user"]), ("database", cfg["database"]),
                    ("application_name", "shipmate-agent-runtime"))).encode("utf-8") + b"\0"
        self._sock.sendall(struct.pack("!I", len(body) + 4) + body)
        self._authenticate()

    def _start_tls(self) -> None:
        self._sock.sendall(struct.pack("!II", 8, _SSL_REQUEST))
        if self._read(1) != b"S":
            raise SessionStoreError(
                f"postgres refused TLS (sslmode={self._cfg['sslmode']})")
        try:
            context = ssl.create_default_context()
            if self._cfg["sslrootcert"]:
                context.load_verify_locations(cafile=self._cfg["sslrootcert"])
            if self._cfg["sslmode"] == "verify-ca":
                context.check_hostname = False
            self._sock = context.wrap_socket(self._sock, server_hostname=self._cfg["host"])
        except (OSError, ssl.SSLError) as exc:
            raise SessionStoreError(
                f"postgres TLS handshake failed: {type(exc).__name__}") from None

    def _authenticate(self) -> None:
        scram: dict[str, Any] = {}
        while True:
            kind, body = self._message()
            if kind == b"R":
                code = struct.unpack("!I", body[:4])[0]
                if code == 3:
                    password = self._cfg["password"].encode("utf-8") + b"\0"
                    self._send(b"p", password)
                elif code == 5:
                    inner = hashlib.md5((self._cfg["password"] + self._cfg["user"]).encode()).hexdigest()
                    digest = "md5" + hashlib.md5(inner.encode() + body[4:8]).hexdigest()
                    self._send(b"p", digest.encode("ascii") + b"\0")
                elif code == 10:
                    scram = self._scram_start(body[4:])
                elif code == 11:
                    self._scram_continue(scram, body[4:].decode("utf-8"))
                elif code == 12:
                    self._scram_finish(scram, body[4:].decode("utf-8"))
                elif code != 0:
                    raise SessionStoreError(
                        f"postgres requested an unsupported auth method ({code})")
            elif kind == b"E":
                self._server_error(body)
            elif kind == b"Z":
                return
            elif kind == b"v":
                raise SessionStoreError("postgres requested an unsupported protocol version")

    def _server_error(self, body: bytes) -> None:
        fields = {chr(part[0]): part[1:].decode("utf-8", "replace")
                  for part in body.split(b"\0") if part}
        raise SessionStoreError(
            f"postgres error {fields.get('C', 'unknown')}: {fields.get('M', '')}".strip())

    def _scram_start(self, mechanisms: bytes) -> dict[str, Any]:
        names = {name.decode("utf-8", "replace") for name in mechanisms.split(b"\0")}
        plus = isinstance(self._sock, ssl.SSLSocket) and "SCRAM-SHA-256-PLUS" in names
        if plus:
            mechanism, c_value = "SCRAM-SHA-256-PLUS", _CB_HEADER + _CB_NAME + ",," + hashlib.sha256(
                self._sock.getpeercert(binary_form=True)).hexdigest()
        elif "SCRAM-SHA-256" in names:
            mechanism, c_value = "SCRAM-SHA-256", "n,,"
        else:
            raise SessionStoreError("postgres offers no supported SCRAM mechanism")
        nonce = _b64(secrets.token_bytes(24))
        bare = f"n={_saslname(self._cfg['user'])},r={nonce}"
        first = (c_value + bare).encode("utf-8")
        self._send(b"p", mechanism.encode("ascii") + b"\0" + struct.pack("!I", len(first)) + first)
        return {"bare": bare, "nonce": nonce, "c": c_value}

    def _scram_continue(self, scram: dict[str, Any], server_first: str) -> None:
        fields = _fields(server_first)
        if not fields.get("r", "").startswith(scram["nonce"]) or fields["r"] == scram["nonce"]:
            raise SessionStoreError("postgres SCRAM nonce does not extend the client nonce")
        client_key, _ = _scram_keys(self._cfg["password"], server_first)
        final_without_proof = f"c={_b64(scram['c'].encode('utf-8'))},r={fields['r']}"
        auth_message = f"{scram['bare']},{server_first},{final_without_proof}".encode("utf-8")
        signature = hmac.new(hashlib.sha256(client_key).digest(), auth_message, hashlib.sha256).digest()
        proof = bytes(a ^ b for a, b in zip(client_key, signature))
        scram["auth_message"], scram["server_first"] = auth_message, server_first
        self._send(b"p", f"{final_without_proof},p={_b64(proof)}".encode("utf-8"))

    def _scram_finish(self, scram: dict[str, Any], server_final: str) -> None:
        _, server_key = _scram_keys(self._cfg["password"], scram["server_first"])
        expected = _b64(hmac.new(server_key, scram["auth_message"], hashlib.sha256).digest())
        if not hmac.compare_digest(_fields(server_final).get("v", ""), expected):
            raise SessionStoreError("postgres SCRAM server signature mismatch")

    # ---- 扩展查询
    def _query(self, sql: str, params: tuple[str, ...]) -> None:
        self._send(b"P", b"\0" + sql.encode("utf-8") + b"\0" + struct.pack("!H", 0))
        bind = b"\0\0" + struct.pack("!H", 0) + struct.pack("!H", len(params))
        for value in params:
            data = value.encode("utf-8")
            bind += struct.pack("!I", len(data)) + data
        self._send(b"B", bind + struct.pack("!H", 0))
        self._send(b"D", b"P\0")
        self._send(b"E", b"\0" + struct.pack("!I", 0))
        self._send(b"S", b"")

    def _collect(self) -> list[tuple[str, ...]]:
        rows: list[tuple[str, ...]] = []
        while True:
            kind, body = self._message()
            if kind == b"D":
                count, offset, row = struct.unpack("!H", body[:2])[0], 2, []
                for _ in range(count):
                    size = struct.unpack("!I", body[offset:offset + 4])[0]
                    row.append(None if size == 0xFFFFFFFF else body[offset + 4:offset + 4 + size])
                    offset += 4 + max(size, 0)
                rows.append(tuple(row))
            elif kind == b"E":
                self._server_error(body)
            elif kind == b"Z":
                return rows


def _parse_dsn(dsn: str) -> dict[str, Any]:
    try:
        url = urlsplit(dsn)
        query = parse_qs(url.query, strict_parsing=True) if url.query else {}
    except ValueError:
        raise SessionStoreError("postgres DSN is malformed") from None
    if "sslmode" not in query:
        raise SessionStoreError("postgres DSN must state sslmode explicitly")
    if (url.scheme not in ("postgresql", "postgres") or not url.hostname
            or url.username is None or url.password is None
            or not url.path.lstrip("/") or url.fragment):
        raise SessionStoreError("postgres DSN must carry user, password, host and database")
    if set(query) - {"sslmode", "sslrootcert"} or any(len(v) != 1 for v in query.values()):
        raise SessionStoreError("postgres DSN accepts single-valued sslmode and sslrootcert only")
    mode = query["sslmode"][0]
    if mode not in _SSL_MODES:
        raise SessionStoreError(
            f"postgres DSN sslmode must be one of: {', '.join(_SSL_MODES)}")
    return {
        "host": url.hostname, "port": url.port or 5432,
        "user": unquote(url.username), "password": unquote(url.password),
        "database": unquote(url.path.lstrip("/")), "sslmode": mode,
        "sslrootcert": query.get("sslrootcert", [""])[0],
    }


class PostgresSessionStore:
    """``postgres`` 实现：每次操作建立一条连接并执行一条参数化查询。"""

    def __init__(self, dsn: str):
        _parse_dsn(dsn)
        self._dsn = dsn

    def load(self, session_id: str) -> dict[str, Any]:
        rows = _PgWire(self._dsn).run(f"SELECT record FROM {_TABLE} WHERE session_id = $1",
                                      (session_id,))
        if not rows:
            raise SessionRecordMissing(f"no session record for {session_id}")
        return _decode_record(rows[0][0])

    def save(self, session_id: str, record: Mapping[str, Any]) -> None:
        _PgWire(self._dsn).run(
            f"INSERT INTO {_TABLE} (session_id, record) VALUES ($1, $2::json) "
            f"ON CONFLICT (session_id) DO UPDATE SET record = EXCLUDED.record, "
            f"updated_at = now()",
            (session_id, json.dumps(dict(record), ensure_ascii=False, sort_keys=True)))

    def exists(self, session_id: str) -> bool:
        return bool(_PgWire(self._dsn).run(
            f"SELECT 1 FROM {_TABLE} WHERE session_id = $1", (session_id,)))

    def summaries(self) -> list[dict[str, Any]]:
        rows = _PgWire(self._dsn).run(
            "SELECT json_build_object('session_id', session_id, 'repo', record->'repo', "
            f"'termination', record->'termination', 'proposal', record->'proposal') FROM {_TABLE}", ())
        return [_decode_record(row[0]) for row in rows]


def session_store_from_env(*, environ: Mapping[str, str] | None = None) -> SessionStore:
    """按 ``SHIPMATE_SESSION_STORE`` 装配；取值未知或所需变量缺失即拒绝，不回退。"""
    env = os.environ if environ is None else environ
    backend = env.get(_ENV_SESSION_STORE, "").strip()
    if backend == "sqlite":
        state_dir = env.get(_ENV_STATE_DIR, "").strip()
        if not state_dir:
            raise SessionStoreError(f"{_ENV_STATE_DIR} is required when {_ENV_SESSION_STORE}=sqlite")
        return SqliteSessionStore(Path(state_dir) / SQLITE_FILENAME)
    if backend == "postgres":
        dsn = env.get(_ENV_DSN, "").strip()
        if not dsn:
            raise SessionStoreError(f"{_ENV_DSN} is required when {_ENV_SESSION_STORE}=postgres")
        return PostgresSessionStore(dsn)
    raise SessionStoreError(
        f"{_ENV_SESSION_STORE} must be one of: {', '.join(SESSION_STORES)}")


__all__ = [
    "SESSION_STORES", "SQLITE_FILENAME", "SessionStore", "SessionStoreError",
    "SessionRecordMissing", "SqliteSessionStore", "PostgresSessionStore",
    "session_store_from_env",
]
