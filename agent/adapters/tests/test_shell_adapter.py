"""agent.adapters.shell_adapter 单元测试：unix 套接字线契约、越界拒绝与零令牌泄露。

假 buildexecd 是进程内的脚本化应答器：在真实 unix 域套接字上按 (方法, 路径) 依序
吐出预设应答（每条只服务一次，未预设的请求走 ``default``），并记录适配器发出的每个
请求（方法、路径、认证头、请求体）。
"""

from __future__ import annotations

import functools
import http.server
import json
import os
import socketserver
import ssl
import tempfile
import threading
import unittest
from collections import deque
from unittest import mock
from pathlib import Path

from agent.adapters import shell_adapter
from agent.adapters.ports import ToolSchemaError
from agent.adapters.shell_adapter import (
    SandboxError,
    SandboxFileTooLarge,
    SandboxRejected,
    SandboxUnavailable,
    ShellAdapter,
    UnixHTTPConnection,
    agent_tls_context,
)

TOKEN_A = "a" * 43
TOKEN_B = "b" * 43
SESSION = "sess-a"
CREATE = ("POST", "/v1/sandboxes?template=default")
FILE = ("PUT", "/v1/sandboxes/sbx-1/file?path=proposal.diff")
READ = ("GET", "/v1/sandboxes/sbx-1/file?path=proposal.diff")
EXEC = ("POST", "/v1/sandboxes/sbx-1/exec")
SNAPSHOT = ("POST", "/v1/sandboxes/sbx-1/snapshot")
DELETE = ("DELETE", "/v1/sandboxes/sbx-1")
MISSING = (404, b'{"code":"ERR_SANDBOX_NOT_FOUND"}', "application/json")
FORBIDDEN = (403, b'{"code":"ERR_AUTH_INVALID"}', "application/json")
TOO_LARGE = (413, b'{"code":"ERR_SANDBOX_FILE_TOO_LARGE"}', "application/json")


def created(sandbox_id: str = "sbx-1", session: str = SESSION):
    return 201, json.dumps({"sandbox_id": sandbox_id, "session_id": session}).encode()


class _ScriptedHandler(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def __init__(self, fixture, *args, **kwargs):
        self.fixture = fixture
        super().__init__(*args, **kwargs)

    def _dispatch(self):
        length = int(self.headers.get("Content-Length") or 0)
        self.fixture.requests.append({
            "method": self.command, "path": self.path, "body": self.rfile.read(length),
            "authorization": self.headers.get("Authorization"),
            "content_type": self.headers.get("Content-Type"),
        })
        queue = self.fixture.raw.get((self.command, self.path))
        if queue:
            self.close_connection = True
            self.wfile.write(queue.popleft())
            return
        queue = self.fixture.replies.get((self.command, self.path))
        status, body, content_type = queue.popleft() if queue else self.fixture.default
        self.send_response(status)
        self.send_header("Content-Type", content_type)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    do_GET = do_POST = do_PUT = do_DELETE = _dispatch

    def log_message(self, *args):
        pass


class _ScriptedDaemon:
    def __init__(self):
        self.requests: list[dict] = []
        self.replies: dict[tuple[str, str], deque] = {}
        self.raw: dict[tuple[str, str], deque] = {}
        self.default = MISSING
        self._dir = tempfile.TemporaryDirectory()
        self.dir = self._dir.name
        self.socket_path = str(f"{self._dir.name}/bx.sock")
        self._server = socketserver.UnixStreamServer(
            self.socket_path, functools.partial(_ScriptedHandler, self))
        self._server.daemon_threads = True
        self._thread = threading.Thread(target=self._server.serve_forever, daemon=True)
        self._thread.start()

    def reply(self, key, status=200, body=b"", content_type="application/json"):
        self.replies.setdefault(key, deque()).append((status, body, content_type))

    def reply_json(self, key, status=200, payload=None):
        self.reply(key, status, json.dumps(payload if payload is not None else {}).encode())

    def reply_raw(self, key, raw):
        self.raw.setdefault(key, deque()).append(raw)

    @property
    def calls(self):
        return [(request["method"], request["path"]) for request in self.requests]

    def close(self):
        self._server.shutdown()
        self._server.server_close()
        self._thread.join(timeout=5)
        self._dir.cleanup()


class ShellAdapterTest(unittest.TestCase):
    def setUp(self):
        self.daemon = _ScriptedDaemon()
        self.addCleanup(self.daemon.close)
        self.adapter = ShellAdapter(self.daemon.socket_path, TOKEN_A, SESSION)

    def test_instance_is_created_on_first_use_with_the_bearer_token(self):
        self.daemon.reply(CREATE, *created())
        self.daemon.reply_json(FILE, payload={"sandbox_id": "sbx-1"})

        self.adapter.write_file("proposal.diff", "diff --git")

        self.assertEqual(self.adapter.sandbox_id, "sbx-1")
        create, put = self.daemon.requests
        self.assertEqual([r["authorization"] for r in self.daemon.requests],
                         ["Bearer " + TOKEN_A] * 2)
        self.assertEqual(create["body"], b"\0" * 1024)
        self.assertEqual(create["content_type"], "application/x-tar")
        self.assertEqual((put["body"], put["content_type"]),
                         (b"diff --git", "application/octet-stream"))

    def test_read_returns_raw_text_and_none_only_for_a_missing_file(self):
        self.daemon.reply(CREATE, *created())
        self.daemon.reply(READ, body="héllo\n".encode("utf-8"),
                          content_type="application/octet-stream")

        self.assertEqual(self.adapter.read_file("proposal.diff"), "héllo\n")
        self.assertIsNone(self.adapter.read_file("missing.txt"))

    def test_non_canonical_but_safe_paths_are_normalized_like_the_daemon(self):
        self.daemon.reply(CREATE, *created())
        self.daemon.reply_json(("PUT", "/v1/sandboxes/sbx-1/file?path=dir%2Fproposal.diff"),
                               payload={"sandbox_id": "sbx-1"})

        self.adapter.write_file("dir//other/../proposal.diff", "x")

        self.assertEqual(self.daemon.calls[-1],
                         ("PUT", "/v1/sandboxes/sbx-1/file?path=dir%2Fproposal.diff"))

    def test_escaping_paths_are_rejected_before_any_request(self):
        for bad in ("../etc/passwd", "/etc/passwd", "a/../../x", "a\\b", "", "a/..",
                    "./", "a\x00b", "a:b", "x" * 4097, 7, None):
            with self.subTest(path=bad):
                with self.assertRaises(ToolSchemaError):
                    self.adapter.write_file(bad, "x")
                with self.assertRaises(ToolSchemaError):
                    self.adapter.read_file(bad)
        self.assertEqual(self.daemon.requests, [])

    def test_oversized_write_is_rejected_before_any_request(self):
        adapter = ShellAdapter(self.daemon.socket_path, TOKEN_A, SESSION, max_file_bytes=16)

        with self.assertRaises(SandboxFileTooLarge) as caught:
            adapter.write_file("proposal.diff", "x" * 17)

        self.assertEqual((caught.exception.size, caught.exception.limit), (17, 16))
        self.assertEqual(self.daemon.requests, [])

        self.daemon.reply(CREATE, *created())
        self.daemon.reply_json(FILE, payload={"sandbox_id": "sbx-1"})
        at_limit = "é" * 8   # 16 UTF-8 bytes
        adapter.write_file("proposal.diff", at_limit)
        self.assertEqual(self.daemon.requests[-1]["body"], at_limit.encode("utf-8"))

    def test_server_side_file_limits_are_explicit_failures(self):
        self.daemon.reply(CREATE, *created())
        self.daemon.reply(READ, *TOO_LARGE)
        self.daemon.reply(FILE, *TOO_LARGE)

        for call in (lambda: self.adapter.read_file("proposal.diff"),
                     lambda: self.adapter.write_file("proposal.diff", "x")):
            with self.assertRaises(SandboxRejected) as caught:
                call()
            self.assertEqual((caught.exception.status, caught.exception.code),
                             (413, "ERR_SANDBOX_FILE_TOO_LARGE"))

    def test_cross_session_access_fails_explicitly_on_every_operation(self):
        self.daemon.default = FORBIDDEN
        # 会话 B 的绑定拿到会话 A 的实例 id：每个操作都被 403 拒绝，read 不降级为 None。
        foreign = ShellAdapter(self.daemon.socket_path, TOKEN_B, "sess-b")
        foreign.sandbox_id = "sbx-1"
        operations = (
            lambda: foreign.read_file("proposal.diff"),
            lambda: foreign.write_file("proposal.diff", "x"),
            foreign.list_files,
            foreign.export_snapshot,
            foreign.destroy,
        )
        for call in operations:
            with self.assertRaises(SandboxRejected) as caught:
                call()
            self.assertEqual((caught.exception.status, caught.exception.code),
                             (403, "ERR_AUTH_INVALID"))
            self.assertNotIn(TOKEN_B, str(caught.exception))
        self.assertEqual(foreign.sandbox_id, "sbx-1", "a failed destroy must stay retryable")
        self.assertEqual([r["authorization"] for r in self.daemon.requests],
                         ["Bearer " + TOKEN_B] * len(operations))

    def test_session_mismatch_at_create_tears_the_instance_down(self):
        self.daemon.reply(CREATE, *created(sandbox_id="sbx-9", session="someone-else"))

        with self.assertRaises(SandboxError) as caught:
            self.adapter.create()

        self.assertNotIsInstance(caught.exception, SandboxRejected)
        self.assertIn("different session", str(caught.exception))
        self.assertEqual(self.daemon.calls,
                         [CREATE, ("DELETE", "/v1/sandboxes/sbx-9")])
        self.assertIsNone(self.adapter.sandbox_id)

    def test_exec_sends_fixed_argv_and_applies_the_output_cap(self):
        self.daemon.reply(CREATE, *created())
        self.daemon.reply_json(EXEC, payload={
            "exit_code": 3, "signal": "", "stdout": "x" * 3000, "stderr": "boom",
            "truncated": False, "timed_out": False})

        result = self.adapter.exec_command(["go", "test", "./..."], 90, 1024)

        self.assertEqual(self.daemon.requests[-1]["body"],
                         b'{"cmd": ["go", "test", "./..."], "timeout_seconds": 90}')
        self.assertEqual((result.exit_code, result.truncated, len(result.stdout)), (3, True, 1024))

        self.daemon.reply_json(EXEC, payload={"exit_code": 0, "stdout": "é" * 600})
        cut = self.adapter.exec_command(["cat", "f"], 5, 1023)
        self.assertTrue(cut.truncated)
        self.assertLessEqual(len(cut.stdout.encode("utf-8")), 1023)
        self.assertNotIn("\ufffd", cut.stdout)

        self.daemon.reply_json(EXEC, payload={"exit_code": 0, "stdout": "ok", "truncated": True})
        self.assertTrue(self.adapter.exec_command(["true"], 5, 4096).truncated)

    def test_invalid_exec_arguments_are_rejected_before_any_request(self):
        for argv, timeout_s, cap in (([], 5, 64), (["a\x00b"], 5, 64), ([1], 5, 64),
                                     ("ls", 5, 64), (["ls"], 0, 64), (["ls"], 5, 0),
                                     (["ls"], True, 64), (["ls"], 5, "64")):
            with self.subTest(argv=argv, timeout_s=timeout_s, cap=cap):
                with self.assertRaises(ToolSchemaError):
                    self.adapter.exec_command(argv, timeout_s, cap)
        self.assertEqual(self.daemon.requests, [])

    def test_failed_exec_chain_is_reported_as_a_rejection(self):
        self.daemon.reply(CREATE, *created())
        self.daemon.reply(EXEC, 502, b'{"code":"ERR_SANDBOX_EXEC_FAILED","detail":"isolation"}')

        with self.assertRaises(SandboxRejected) as caught:
            self.adapter.exec_command(["ls"], 5, 64)

        self.assertEqual((caught.exception.status, caught.exception.code),
                         (502, "ERR_SANDBOX_EXEC_FAILED"))

    def test_list_files_runs_a_fixed_find_argv_and_sorts(self):
        self.daemon.reply(CREATE, *created())
        self.daemon.reply_json(EXEC, payload={"exit_code": 0, "stdout": "./b.txt\n./a/c.txt\n"})
        self.daemon.reply_json(EXEC, payload={"exit_code": 0, "stdout": ""})
        self.daemon.reply_json(EXEC, payload={"exit_code": 1, "stdout": ""})

        self.assertEqual(self.adapter.list_files(), ["a/c.txt", "b.txt"])
        self.assertEqual(json.loads(self.daemon.requests[-1]["body"]),
                         {"cmd": ["find", ".", "-type", "f"], "timeout_seconds": 60})

        self.assertEqual(self.adapter.list_files("src"), [])
        self.assertEqual(json.loads(self.daemon.requests[-1]["body"])["cmd"],
                         ["find", "src", "-type", "f"])

        with self.assertRaises(SandboxError):
            self.adapter.list_files()
        with self.assertRaises(ToolSchemaError):
            self.adapter.list_files("../etc")

    def test_truncated_listing_fails_instead_of_returning_a_partial_list(self):
        self.daemon.reply(CREATE, *created())
        self.daemon.reply_json(EXEC, payload={"exit_code": 0, "stdout": "./only.txt\n",
                                              "truncated": True})

        with self.assertRaises(SandboxError):
            self.adapter.list_files()

    def test_snapshot_returns_the_content_addressed_id(self):
        snapshot_id = "c" * 64
        self.daemon.reply(CREATE, *created())
        self.daemon.reply_json(SNAPSHOT, 201, {"sandbox_id": "sbx-1",
                                               "snapshot_id": snapshot_id})
        self.daemon.reply_json(SNAPSHOT, 201, {"snapshot_id": "not-a-sha256"})

        self.assertEqual(self.adapter.export_snapshot(), snapshot_id)
        self.assertEqual(self.daemon.requests[-1]["body"], b"{}")
        with self.assertRaises(SandboxError):
            self.adapter.export_snapshot()

    def test_destroy_requires_verified_zero_state_and_is_idempotent(self):
        self.daemon.reply(CREATE, *created())
        self.daemon.reply_json(DELETE, payload={"sandbox_id": "sbx-1",
                                                "verified_zero_state": True})
        self.daemon.reply(CREATE, *created())
        self.daemon.reply_json(DELETE, payload={"sandbox_id": "sbx-1",
                                                "verified_zero_state": False})
        self.daemon.reply(DELETE, *MISSING)

        self.adapter.create()
        self.adapter.destroy()
        self.adapter.destroy()   # 未创建或已销毁：空操作，不发请求

        self.assertEqual(self.daemon.calls.count(DELETE), 1)
        self.assertIsNone(self.adapter.sandbox_id)

        self.adapter.create()
        with self.assertRaises(SandboxError):
            self.adapter.destroy()
        self.assertEqual(self.adapter.sandbox_id, "sbx-1", "an unverified destroy must stay retryable")

        self.adapter.destroy()   # 实例已被平台回收：同样视为已销毁
        self.assertIsNone(self.adapter.sandbox_id)

    def test_a_destroyed_session_gets_a_fresh_instance_on_its_next_operation(self):
        self.daemon.reply(CREATE, *created(sandbox_id="sbx-1"))
        self.daemon.reply_json(FILE, payload={"sandbox_id": "sbx-1"})
        self.daemon.reply_json(DELETE, payload={"verified_zero_state": True})
        self.daemon.reply(CREATE, *created(sandbox_id="sbx-2"))
        self.daemon.reply_json(("PUT", "/v1/sandboxes/sbx-2/file?path=proposal.diff"),
                               payload={"sandbox_id": "sbx-2"})

        self.adapter.write_file("proposal.diff", "first")
        self.adapter.destroy()
        self.adapter.write_file("proposal.diff", "resumed")

        self.assertEqual(self.adapter.sandbox_id, "sbx-2")
        self.assertEqual(self.daemon.calls.count(CREATE), 2)

    def test_unreachable_daemon_and_echoed_tokens_never_leak_the_credential(self):
        missing = ShellAdapter(f"{self.daemon.dir}/missing.sock", TOKEN_A, SESSION)
        with self.assertRaises(SandboxUnavailable):
            missing.write_file("proposal.diff", "x")

        self.daemon.reply(CREATE, *created())
        self.daemon.reply_raw(READ, f"Bearer {TOKEN_A} garbage\r\n\r\n".encode())
        with self.assertRaises(SandboxUnavailable) as caught:
            self.adapter.read_file("proposal.diff")
        self.assertNotIn(TOKEN_A, str(caught.exception))
        self.assertIn("<redacted>", str(caught.exception))

    def test_malformed_replies_are_reported_without_the_credential(self):
        self.daemon.reply(CREATE, 201, b"not json")
        with self.assertRaises(SandboxError) as caught:
            self.adapter.create()
        self.assertIn("malformed sandbox.create", str(caught.exception))
        self.assertNotIn(TOKEN_A, str(caught.exception))

    def test_constructor_rejects_weak_credentials_and_unsafe_template_names(self):
        for args in ((self.daemon.socket_path, "short", SESSION),
                     (self.daemon.socket_path, "a" * 43 + "\n", SESSION),
                     (self.daemon.socket_path, TOKEN_A, ""),
                     ("", TOKEN_A, SESSION)):
            with self.subTest(args=args):
                with self.assertRaises(ValueError):
                    ShellAdapter(*args)
        with self.assertRaises(ValueError):
            ShellAdapter(self.daemon.socket_path, TOKEN_A, SESSION, template="../t")

    def test_from_sessions_file_binds_the_token_of_the_named_session(self):
        self.daemon.reply(CREATE, *created(session="sess-b"))
        path = f"{self.daemon.dir}/sessions.json"
        fd = os.open(path, os.O_WRONLY | os.O_CREAT, 0o600)
        with open(fd, "w", encoding="utf-8") as handle:
            json.dump({"sess-b": TOKEN_B, "sess-c": "c" * 53}, handle)

        bound = ShellAdapter.from_sessions_file(self.daemon.socket_path, path, "sess-b")
        self.assertEqual(bound.create(), "sbx-1")
        self.assertEqual(self.daemon.requests[-1]["authorization"], "Bearer " + TOKEN_B)
        with self.assertRaises(ValueError):
            ShellAdapter.from_sessions_file(self.daemon.socket_path, path, "sess-zz")
        with self.assertRaises(ValueError):
            ShellAdapter.from_sessions_file(self.daemon.socket_path, path + ".missing", "sess-b")

    def test_accepts_path_objects_for_the_socket_and_sessions_paths(self):
        self.daemon.reply(CREATE, *created(session="sess-b"))
        self.daemon.reply(CREATE, *created(sandbox_id="sbx-2", session=SESSION))
        path = f"{self.daemon.dir}/sessions.json"
        fd = os.open(path, os.O_WRONLY | os.O_CREAT, 0o600)
        with open(fd, "w", encoding="utf-8") as handle:
            json.dump({SESSION: TOKEN_A, "sess-b": TOKEN_B}, handle)

        bound = ShellAdapter.from_sessions_file(Path(self.daemon.socket_path), Path(path), "sess-b")
        self.assertEqual(bound.create(), "sbx-1")
        direct = ShellAdapter(Path(self.daemon.socket_path), TOKEN_A, SESSION)
        self.assertEqual(direct.create(), "sbx-2")


class ShellChannelTest(unittest.TestCase):
    """``ShellAdapter.from_url``：unix 走本机套接字，https 走 mTLS，其余一律拒绝。"""

    def setUp(self):
        self.daemon = _ScriptedDaemon()
        self.addCleanup(self.daemon.close)
        self.daemon.reply_json(CREATE, 201, {"sandbox_id": "sbx-1", "session_id": SESSION})
        self.daemon.reply_json(FILE, 200, {"sandbox_id": "sbx-1"})

    def test_a_unix_url_takes_the_local_socket_path(self):
        adapter = ShellAdapter.from_url(f"unix://{self.daemon.socket_path}", TOKEN_A, SESSION)

        adapter.write_file("proposal.diff", "diff")

        self.assertEqual(self.daemon.calls, [CREATE, FILE])
        self.assertEqual(self.daemon.requests[0]["authorization"], "Bearer " + TOKEN_A)

    def test_an_https_url_carries_the_same_contract_over_mtls(self):
        with mock.patch.object(shell_adapter, "agent_tls_context", return_value=object()) as tls:
            adapter = ShellAdapter.from_url("https://agent-services.example.invalid:8443", TOKEN_A,
                                            SESSION, ca_file="ca.pem", cert_file="cert.pem",
                                            key_file="key.pem")
        tls.assert_called_once_with("ca.pem", "cert.pem", "key.pem")
        self.assertEqual((adapter._host, adapter._port), ("agent-services.example.invalid", 8443))
        # 握手由 ssl 上下文负责；这里把连接换成本机套接字替身，验证路由与请求形状不变。
        adapter._connection = lambda timeout_s: UnixHTTPConnection(self.daemon.socket_path, timeout_s)

        adapter.write_file("proposal.diff", "diff")

        self.assertEqual(self.daemon.calls, [CREATE, FILE])
        self.assertEqual(self.daemon.requests[0]["authorization"], "Bearer " + TOKEN_A)

    def test_unsafe_urls_and_tls_files_are_refused(self):
        cases = [
            ({"url": "http://127.0.0.1:8080"}, "must be unix:// or https://"),
            ({"url": "unix://run/relative.sock"}, "absolute socket path"),
            ({"url": f"unix://{self.daemon.socket_path}", "ca_file": "ca.pem"}, "takes no TLS files"),
            ({"url": "https://agent.example.invalid"}, "requires ca_file"),
            ({"url": "https://u:p@agent.example.invalid", "ca_file": "c", "cert_file": "c",
              "key_file": "k"}, "origin without path"),
            ({"url": "https://agent.example.invalid/v1", "ca_file": "c", "cert_file": "c",
              "key_file": "k"}, "origin without path"),
            ({"url": ""}, "agent services URL is required"),
        ]
        for options, problem in cases:
            with self.subTest(options=options), self.assertRaises(ValueError) as caught:
                ShellAdapter.from_url(options.pop("url"), TOKEN_A, SESSION, **options)
            self.assertIn(problem, str(caught.exception))

    def test_the_tls_context_requires_real_files(self):
        with self.assertRaises((ssl.SSLError, OSError)):
            agent_tls_context("missing-ca.pem", "missing-cert.pem", "missing-key.pem")


if __name__ == "__main__":
    unittest.main()
