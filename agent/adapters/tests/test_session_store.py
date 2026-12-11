"""agent.adapters.session_store 单元测试：sqlite 与 postgres 两种实现的读写契约。

postgres 实现对着进程内的 PostgreSQL v3 线协议替身测试（MD5 与 SCRAM-SHA-256 认证、
扩展查询），替身按真实报文格式应答；TLS 协商只测拒绝路径。
"""

from __future__ import annotations

import base64
import hashlib
import hmac
import json
import socketserver
import sqlite3
import struct
import tempfile
import threading
import unittest
from pathlib import Path

from agent.adapters.session_store import (
    SQLITE_FILENAME,
    PostgresSessionStore,
    SessionRecordMissing,
    SessionStoreError,
    SqliteSessionStore,
    session_store_from_env,
)

PASSWORD = "pg-secret-0123456789"


def _msg(kind: bytes, body: bytes) -> bytes:
    return kind + struct.pack("!I", len(body) + 4) + body


def _fields(message: str) -> dict[str, str]:
    return dict(part.split("=", 1) for part in message.split(","))


class _FakePg:
    """线协议替身：一条连接内完成认证与若干条参数化查询。"""

    def __init__(self, *, auth: str = "md5", password: str = PASSWORD):
        self.auth, self.password = auth, password
        self.records: dict[str, str] = {}
        self.queries: list[tuple[str, tuple[str, ...]]] = []
        fake = self

        class Handler(socketserver.BaseRequestHandler):
            def recv(self, size: int) -> bytes:
                data = b""
                while len(data) < size:
                    chunk = self.request.recv(size - len(data))
                    if not chunk:
                        raise ConnectionError
                    data += chunk
                return data

            def send(self, kind: bytes, body: bytes = b"") -> None:
                self.request.sendall(_msg(kind, body))

            def handle(self) -> None:
                try:
                    self._handle()
                except (ConnectionError, struct.error):
                    pass

            def _handle(self) -> None:
                length = struct.unpack("!I", self.recv(4))[0]
                first = self.recv(4)
                if first == struct.pack("!I", 80877103):
                    self.request.sendall(b"N")      # 不提供 TLS
                    length = struct.unpack("!I", self.recv(4))[0]
                    first = self.recv(4)
                self.recv(length - 8)
                if not self._authenticate():
                    self.send(b"E", b"SFATAL\0C28P01\0Mpassword authentication failed\0\0")
                    self.send(b"Z", b"I")
                    return
                self.send(b"S", b"client_encoding\0UTF8\0")
                self.send(b"K", struct.pack("!II", 1, 2))
                self.send(b"Z", b"I")
                sql = ""
                params: tuple[str, ...] = ()
                while True:
                    kind = self.recv(1)
                    body = self.recv(struct.unpack("!I", self.recv(4))[0] - 4)
                    if kind == b"X":
                        return
                    if kind == b"P":
                        sql = body[1:].split(b"\0", 1)[0].decode()
                        self.send(b"1")
                    elif kind == b"B":
                        count = struct.unpack("!H", body[4:6])[0]
                        offset, params = 6, []
                        for _ in range(count):
                            size = struct.unpack("!I", body[offset:offset + 4])[0]
                            params.append(body[offset + 4:offset + 4 + size].decode())
                            offset += 4 + size
                        fake.queries.append((sql, tuple(params)))
                        self.send(b"2")
                    elif kind == b"D":
                        columns = ("record",) if sql.startswith("SELECT") else ()
                        description = struct.pack("!H", len(columns)) + b"".join(
                            name.encode() + b"\0" + struct.pack("!IhIhih", 0, 0, 25, -1, -1, 0)
                            for name in columns)
                        self.send(b"T" if columns else b"n", description)
                    elif kind == b"E":
                        self.send(b"C", self._execute(sql, params))
                    elif kind == b"S":
                        self.send(b"Z", b"I")

            def _execute(self, sql: str, params: tuple[str, ...]) -> bytes:
                if "INSERT" in sql:
                    fake.records[params[0]] = params[1]
                    return b"INSERT 0 1"
                if "record" in sql:
                    row = fake.records.get(params[0])
                    if row is None:
                        return b"SELECT 0"
                    data = row.encode()
                    self.send(b"D", struct.pack("!Hi", 1, len(data)) + data)
                    return b"SELECT 1"
                if params[0] in fake.records:
                    self.send(b"D", struct.pack("!Hi", 1, 1) + b"1")
                    return b"SELECT 1"
                return b"SELECT 0"

            def _authenticate(self) -> bool:
                if fake.auth == "md5":
                    self.send(b"R", struct.pack("!I", 5) + b"ab12")
                    reply = self.recv(1)
                    body = self.recv(struct.unpack("!I", self.recv(4))[0] - 4)
                    inner = hashlib.md5((fake.password + "agent").encode()).hexdigest()
                    expected = "md5" + hashlib.md5(inner.encode() + b"ab12").hexdigest()
                    return reply == b"p" and body == expected.encode() + b"\0"
                self.send(b"R", struct.pack("!I", 10) + b"SCRAM-SHA-256\0")
                self.recv(1)
                body = self.recv(struct.unpack("!I", self.recv(4))[0] - 4)
                mechanism, rest = body.split(b"\0", 1)
                size = struct.unpack("!I", rest[:4])[0]
                first_message = rest[4:4 + size].decode()
                bare = first_message[3:] if first_message.startswith("n,,") else first_message.split(",", 2)[2]
                client_nonce = _fields(bare)["r"]
                server_first = f"r={client_nonce}servernonce,s={base64.b64encode(b'salt1234').decode()},i=4096"
                self.send(b"R", struct.pack("!I", 11) + server_first.encode())
                self.recv(1)
                final = self.recv(struct.unpack("!I", self.recv(4))[0] - 4).decode()
                fields = _fields(final)
                proof = base64.b64decode(fields["p"])
                salted = hashlib.pbkdf2_hmac("sha256", fake.password.encode(), b"salt1234", 4096)
                client_key = hmac.new(salted, b"Client Key", hashlib.sha256).digest()
                stored_key = hashlib.sha256(client_key).digest()
                auth_message = f"{bare},{server_first},{final.rsplit(',p=', 1)[0]}".encode()
                signature = hmac.new(stored_key, auth_message, hashlib.sha256).digest()
                ok = hmac.compare_digest(hashlib.sha256(bytes(a ^ b for a, b in zip(proof, signature))).digest(), stored_key)
                server_key = hmac.new(salted, b"Server Key", hashlib.sha256).digest()
                verifier = base64.b64encode(hmac.new(server_key, auth_message, hashlib.sha256).digest()).decode()
                self.send(b"R", struct.pack("!I", 12) + f"v={verifier}".encode())
                self.send(b"R", struct.pack("!I", 0))
                return ok and mechanism == b"SCRAM-SHA-256"

        class Server(socketserver.ThreadingTCPServer):
            allow_reuse_address = True
            daemon_threads = True

        self._server = Server(("127.0.0.1", 0), Handler)
        threading.Thread(target=self._server.serve_forever, kwargs={"poll_interval": 0.05},
                         daemon=True).start()

    @property
    def dsn(self) -> str:
        return (f"postgresql://agent:{PASSWORD}@127.0.0.1:{self._server.server_address[1]}"
                f"/sessions?sslmode=disable")

    def close(self) -> None:
        self._server.shutdown()
        self._server.server_close()


RECORD = {"phase": "ci_read", "done": False, "context": {"note": "中文 \"quoted\""},
          "trace": [{"node": "ci_read"}]}


class SqliteSessionStoreTest(unittest.TestCase):
    def setUp(self):
        self.work = tempfile.TemporaryDirectory()
        self.addCleanup(self.work.cleanup)
        self.path = Path(self.work.name) / SQLITE_FILENAME

    def test_a_record_survives_a_new_store_instance(self):
        SqliteSessionStore(self.path).save("sess-1", RECORD)
        store = SqliteSessionStore(self.path)

        self.assertEqual(store.load("sess-1"), RECORD)
        self.assertTrue(store.exists("sess-1"))
        self.assertFalse(store.exists("sess-2"))
        self.assertEqual(oct(self.path.stat().st_mode & 0o777), "0o600")

    def test_saving_twice_replaces_the_record(self):
        store = SqliteSessionStore(self.path)
        store.save("sess-1", {"n": 1})
        store.save("sess-1", {"n": 2})

        self.assertEqual(store.load("sess-1"), {"n": 2})

    def test_a_missing_or_corrupt_record_is_an_error(self):
        store = SqliteSessionStore(self.path)
        with self.assertRaises(SessionRecordMissing):
            store.load("sess-absent")

        connection = sqlite3.connect(self.path)
        connection.execute("INSERT INTO agent_sessions VALUES ('sess-bad', '{not json', '0')")
        connection.commit()
        connection.close()

        with self.assertRaises(SessionStoreError):
            store.load("sess-bad")
        self.assertFalse(store.exists("' OR 1=1 --"), "session ids are bound as parameters")

    def test_an_unwritable_store_is_an_error(self):
        with self.assertRaises(SessionStoreError):
            SqliteSessionStore(self.work.name)


class PostgresSessionStoreTest(unittest.TestCase):
    def setUp(self):
        self.fake = _FakePg()
        self.addCleanup(self.fake.close)
        self.store = PostgresSessionStore(self.fake.dsn)

    def test_records_round_trip_over_the_wire(self):
        self.store.save("sess-1", RECORD)
        self.store.save("sess-1", {"n": 2})
        self.store.save("sess-2", {"n": 3})

        self.assertEqual(self.store.load("sess-1"), {"n": 2})
        self.assertTrue(self.store.exists("sess-2"))
        self.assertEqual(self.fake.records["sess-2"], json.dumps({"n": 3}, sort_keys=True))
        with self.assertRaises(SessionRecordMissing):
            self.store.load("sess-absent")
        self.assertFalse(self.store.exists("'; DROP TABLE agent_sessions; --"))
        self.assertEqual(len(self.fake.records), 2)

    def test_scram_sha256_authentication(self):
        fake = _FakePg(auth="scram")
        self.addCleanup(fake.close)

        PostgresSessionStore(fake.dsn).save("sess-1", RECORD)

        self.assertEqual(fake.records["sess-1"], json.dumps(RECORD, sort_keys=True,
                                                            ensure_ascii=False))

    def test_a_rejected_login_or_wrong_password_never_leaks_the_password(self):
        fake = _FakePg(password="other-password")
        self.addCleanup(fake.close)
        wrong_dsn = fake.dsn.replace(PASSWORD, "sentinel-password")

        for dsn in (wrong_dsn, fake.dsn):
            with self.subTest(dsn=dsn.endswith("disable")), self.assertRaises(SessionStoreError) as caught:
                PostgresSessionStore(dsn).exists("sess-1")
            self.assertNotIn("other-password", str(caught.exception))
            self.assertNotIn("sentinel-password", str(caught.exception))
        self.assertEqual(fake.records, {})

    def test_an_unreachable_server_is_an_error_without_the_dsn(self):
        self.fake.close()
        with self.assertRaises(SessionStoreError) as caught:
            self.store.exists("sess-1")
        self.assertNotIn(PASSWORD, str(caught.exception))

    def test_the_dsn_must_be_explicit_and_verifiable(self):
        base = f"postgresql://agent:{PASSWORD}@127.0.0.1:5432/sessions"
        refused = [
            base, base + "?sslmode=require", base + "?sslmode=prefer",
            base + "?sslmode=disable&sslmode=disable", base + "?sslmode=disable&host=elsewhere",
            "postgresql://agent@127.0.0.1/sessions?sslmode=disable",
            "postgresql://agent:pw@127.0.0.1?sslmode=disable",
            "mysql://agent:pw@127.0.0.1/sessions?sslmode=disable",
            "not a url",
        ]
        for dsn in refused:
            with self.subTest(dsn=dsn), self.assertRaises(SessionStoreError) as caught:
                PostgresSessionStore(dsn)
            self.assertNotIn(PASSWORD, str(caught.exception))
        PostgresSessionStore(base + "?sslmode=verify-full&sslrootcert=/etc/ssl/ca.pem")


class SessionStoreFromEnvTest(unittest.TestCase):
    def setUp(self):
        self.work = tempfile.TemporaryDirectory()
        self.addCleanup(self.work.cleanup)

    def test_each_backend_needs_its_own_variable(self):
        store = session_store_from_env(environ={
            "SHIPMATE_SESSION_STORE": "sqlite", "SHIPMATE_STATE_DIR": self.work.name})
        self.assertIsInstance(store, SqliteSessionStore)
        store.save("sess-1", RECORD)

        fake = _FakePg()
        self.addCleanup(fake.close)
        store = session_store_from_env(environ={
            "SHIPMATE_SESSION_STORE": "postgres", "KSADK_LANGGRAPH_CHECKPOINT_DSN": fake.dsn})
        self.assertIsInstance(store, PostgresSessionStore)
        store.save("sess-1", RECORD)
        self.assertTrue(store.exists("sess-1"))
        self.assertEqual(fake.records["sess-1"], json.dumps(RECORD, sort_keys=True,
                                                            ensure_ascii=False))

    def test_unknown_values_and_missing_variables_are_refused(self):
        cases = [
            ({"SHIPMATE_SESSION_STORE": "sqlite"}, "SHIPMATE_STATE_DIR"),
            ({"SHIPMATE_SESSION_STORE": "postgres"}, "KSADK_LANGGRAPH_CHECKPOINT_DSN"),
            ({"SHIPMATE_SESSION_STORE": "redis"}, "SHIPMATE_SESSION_STORE"),
            ({}, "SHIPMATE_SESSION_STORE"),
        ]
        for environ, name in cases:
            with self.subTest(environ=environ), self.assertRaises(SessionStoreError) as caught:
                session_store_from_env(environ=environ)
            self.assertIn(name, str(caught.exception))


if __name__ == "__main__":
    unittest.main()
