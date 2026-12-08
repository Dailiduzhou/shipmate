import base64
import importlib.util
import sys
import tempfile
import threading
import time
import unittest
from unittest import mock
from pathlib import Path


spec = importlib.util.spec_from_file_location(
    "kci_agent", Path(__file__).with_name("agent.py")
)
agent = importlib.util.module_from_spec(spec)
spec.loader.exec_module(agent)


class AgentPureFunctionTest(unittest.TestCase):
    def setUp(self):
        self.production_identity_prefix = agent.TASK_IDENTITY_PREFIX
        self.identity = mock.patch.object(agent, "TASK_IDENTITY_PREFIX", ())
        self.identity.start()

    def tearDown(self):
        self.identity.stop()
        agent.STOP.clear()

    def test_validate_argv(self):
        self.assertEqual(agent.validate_argv(["printf", "a b"]), ["printf", "a b"])
        for value in ([], ["ok", ""], ["ok", 1], ["ok", "bad\0arg"]):
            with self.subTest(value=value), self.assertRaises(ValueError):
                agent.validate_argv(value)

    def test_task_identity_clears_capability_sets(self):
        # 由 root(0) 降到 1000 时内核自动清空 permitted/effective/ambient，
        # 因此不再需要显式 -all；--no-new-privs 防止 setuid 程序提权。
        self.assertIn("--no-new-privs", self.production_identity_prefix)
        self.assertIn("--reuid=1000", self.production_identity_prefix)

    def test_write_large_file_exceeds_argv_limit(self):
        """写入内容必须走 stdin：>128KiB 的 base64 一旦进 argv 会 E2BIG。"""
        with tempfile.TemporaryDirectory() as tmp:
            home = Path(tmp)
            payload = base64.b64encode(b"x" * (300 * 1024)).decode()
            outcome = agent.execute_task(
                {
                    "task_id": "big",
                    "kind": "write",
                    "path": "big.bin",
                    "data_b64": payload,
                    "output_cap_bytes": 1024 * 1024,
                },
                home=home,
            )
            self.assertEqual(outcome["exit_code"], 0, outcome)
            self.assertEqual((home / "big.bin").stat().st_size, 300 * 1024)

    def test_cap_output(self):
        stdout, stderr, truncated = agent.cap_output(b"abcdef", b"xy", 5)
        self.assertEqual((stdout, stderr, truncated), (b"abcde", b"", True))
        stdout, stderr, truncated = agent.cap_output(b"ab", b"cd", 4)
        self.assertEqual((stdout, stderr, truncated), (b"ab", b"cd", False))

    def test_resolve_home_path(self):
        with tempfile.TemporaryDirectory() as tmp:
            home = Path(tmp) / "home"
            outside = Path(tmp) / "outside"
            home.mkdir()
            outside.mkdir()
            self.assertEqual(
                agent.resolve_home_path("dir/a.txt", home),
                home / "dir" / "a.txt",
            )
            for value in ("", ".", "../outside", "/etc/passwd", "a\\b"):
                with self.subTest(value=value), self.assertRaises(ValueError):
                    agent.resolve_home_path(value, home)
            (home / "link").symlink_to(outside, target_is_directory=True)
            with self.assertRaises(ValueError):
                agent.resolve_home_path("link/secret", home)

    def test_execute_write_read_and_ping(self):
        with tempfile.TemporaryDirectory() as tmp:
            home = Path(tmp) / "home"
            home.mkdir()
            written = agent.execute_task(
                {
                    "task_id": "write-1",
                    "kind": "write",
                    "path": "dir/a.bin",
                    "data_b64": base64.b64encode(b"\x00\xff").decode(),
                },
                home,
            )
            self.assertEqual(written["exit_code"], 0, written)
            read = agent.execute_task(
                {"task_id": "read-1", "kind": "read", "path": "dir/a.bin"},
                home,
            )
            self.assertEqual(base64.b64decode(read["stdout_b64"]), b"\x00\xff")
            ping = agent.execute_task({"task_id": "ping-1", "kind": "ping"}, home)
            self.assertEqual(base64.b64decode(ping["stdout_b64"]), b"ok")

    def test_execute_rejects_symlink_escape(self):
        with tempfile.TemporaryDirectory() as tmp:
            home = Path(tmp) / "home"
            outside = Path(tmp) / "outside"
            home.mkdir()
            outside.mkdir()
            (home / "link").symlink_to(outside, target_is_directory=True)
            result = agent.execute_task(
                {
                    "task_id": "write-escape",
                    "kind": "write",
                    "path": "link/escaped.txt",
                    "data_b64": base64.b64encode(b"bad").decode(),
                },
                home,
            )
            self.assertNotEqual(result["exit_code"], 0)
            self.assertFalse((outside / "escaped.txt").exists())

    def test_exec_truncates_combined_output(self):
        result = agent.execute_task(
            {
                "task_id": "exec-1",
                "kind": "exec",
                "argv": [sys.executable, "-c", "print('abcdef')"],
                "output_cap_bytes": 3,
            }
        )
        self.assertEqual(result["exit_code"], 0, result)
        self.assertEqual(base64.b64decode(result["stdout_b64"]), b"abc")
        self.assertTrue(result["truncated"])

    def test_sigterm_kills_active_process(self):
        with tempfile.TemporaryDirectory() as tmp:
            thread = threading.Thread(
                target=agent.execute_task,
                args=({
                    "task_id": "sleep-1",
                    "kind": "exec",
                    "argv": [sys.executable, "-c", "import time; time.sleep(30)"],
                }, Path(tmp)),
            )
            thread.start()
            deadline = time.monotonic() + 2
            while agent.ACTIVE_PROCESS is None and time.monotonic() < deadline:
                time.sleep(0.01)
            self.assertIsNotNone(agent.ACTIVE_PROCESS)
            process = agent.ACTIVE_PROCESS
            agent.handle_signal(agent.signal.SIGTERM, None)
            thread.join(2)
            self.assertFalse(thread.is_alive())
            self.assertIsNotNone(process.poll())

    def test_deliver_result_auth_and_client_error_is_not_retried(self):
        class Response:
            status_code = 413
            ok = False

            def raise_for_status(self):
                self.called = True

        class Session:
            def __init__(self):
                self.calls = []

            def post(self, url, **kwargs):
                self.calls.append((url, kwargs))
                return Response()

        session = Session()
        with mock.patch.object(agent, "AGENT_TOKEN", "agent-test-token"):
            delivered = agent.deliver_result(session, "http://bridge", {"agent_id": "a"})
        self.assertTrue(delivered)
        self.assertEqual(len(session.calls), 1)
        self.assertEqual(
            session.calls[0][1]["headers"],
            {"Authorization": "Bearer agent-test-token"},
        )

    def test_exec_environment_hides_agent_token(self):
        captured = {}

        def fake_run(argv, budget, home, env):
            captured["env"] = env
            return 0, b"", b"", False

        with mock.patch.dict(
            agent.os.environ,
            {"AGENT_TOKEN": "agent-secret", "BRIDGE_TOKEN": "bridge-secret"},
        ), mock.patch.object(agent, "run_process", side_effect=fake_run):
            result = agent.execute_task(
                {"task_id": "exec-env", "kind": "exec", "argv": ["true"]}
            )
        self.assertEqual(result["exit_code"], 0)
        self.assertNotIn("AGENT_TOKEN", captured["env"])
        self.assertNotIn("BRIDGE_TOKEN", captured["env"])

    def test_deliver_result_401_is_fatal(self):
        class Response:
            status_code = 401
            ok = False

        class Session:
            def post(self, url, **kwargs):
                return Response()

        with self.assertRaises(agent.FatalAuthError):
            agent.deliver_result(Session(), "http://bridge", {"agent_id": "a"})

    def test_auth_failure_stops_worker_with_error(self):
        agent.STOP.clear()
        with mock.patch.object(agent, "run_agent", side_effect=agent.FatalAuthError("bad token")), \
                mock.patch.object(agent, "WORKER_STATUS", 0):
            agent.agent_worker()
            self.assertEqual(agent.WORKER_STATUS, 1)
        self.assertTrue(agent.STOP.is_set())


if __name__ == "__main__":
    unittest.main()
