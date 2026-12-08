import base64
import importlib.util
import io
import json
import os
import shlex
import subprocess
import sys
import tarfile
import tempfile
import threading
import time
import types
import unittest
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path, PurePosixPath
from types import SimpleNamespace
from unittest import mock


class FakeFileNotFoundException(Exception):
    pass


class FakeTimeoutException(Exception):
    pass


class FakeFiles:
    def __init__(self):
        self.data = {}

    def read(self, path, format="text"):
        try:
            value = self.data[path]
        except KeyError as exc:
            raise FakeFileNotFoundException(path) from exc
        return value if format == "bytes" else value.decode()

    def write(self, path, data):
        self.data[path] = data.encode() if isinstance(data, str) else bytes(data)


class FakeCommandHandle:
    def __init__(self, box, root, rel):
        self.box = box
        self.root = root
        self.rel = rel
        self.data = b""

    def send_stdin(self, data):
        self.data += data

    def close_stdin(self):
        pass

    def wait(self):
        path = str(PurePosixPath(self.root).joinpath(self.rel))
        self.box.files.data[path] = self.data
        return SimpleNamespace(stdout="", stderr="", exit_code=0)

    def kill(self):
        pass


class FakeCommands:
    def __init__(self, box):
        self.box = box
        self.calls = []

    def run(self, command, envs=None, timeout=None, cwd=None, shell=None, background=False, stdin=False):
        self.calls.append((command, envs, timeout, cwd, shell))
        if self.box.command_error is not None:
            raise self.box.command_error
        if command.startswith("python3 -c "):
            parts = shlex.split(command)
            root, rel, op, limit = parts[3], parts[4], parts[5], int(parts[6])
            if op == "write":
                return FakeCommandHandle(self.box, root, rel)
            path = str(PurePosixPath(root).joinpath(rel))
            try:
                value = self.box.files.data[path]
            except KeyError:
                return SimpleNamespace(stdout="", stderr="", exit_code=10)
            if len(value) > limit:
                return SimpleNamespace(stdout="", stderr="", exit_code=20)
            return SimpleNamespace(
                stdout=base64.b64encode(value).decode(), stderr="", exit_code=0
            )
        if command.startswith("find "):
            return SimpleNamespace(stdout=self.box.find_output, stderr="", exit_code=0)
        return SimpleNamespace(
            stdout=self.box.stdout,
            stderr=self.box.stderr,
            exit_code=self.box.exit_code,
        )


class FakeSandbox:
    created = []
    instances = []

    def __init__(self, sandbox_id="sbx-1"):
        self.sandbox_id = sandbox_id
        self.files = FakeFiles()
        self.commands = FakeCommands(self)
        self.find_output = ""
        self.stdout = ""
        self.stderr = ""
        self.exit_code = 0
        self.command_error = None
        self.kill_error = None
        self.killed = False

    @classmethod
    def create(cls, template, **kwargs):
        cls.created.append((template, kwargs))
        box = cls()
        cls.instances.append(box)
        return box

    def kill(self):
        if self.kill_error is not None:
            raise self.kill_error
        self.killed = True


fake_e2b = types.ModuleType("e2b")
fake_e2b.Sandbox = FakeSandbox
sys.modules["e2b"] = fake_e2b
fake_e2b_exceptions = types.ModuleType("e2b.exceptions")
fake_e2b_exceptions.FileNotFoundException = FakeFileNotFoundException
fake_e2b_exceptions.TimeoutException = FakeTimeoutException
sys.modules["e2b.exceptions"] = fake_e2b_exceptions
os.environ.update(
    BRIDGE_TOKEN="bridge-test-token",
    AGENT_TOKEN="agent-test-token",
    KCI_TEMPLATE_ID="template-test",
    KCI_API_KEY="kci-test-key",
)
spec = importlib.util.spec_from_file_location(
    "kci_bridge", Path(__file__).with_name("bridge.py")
)
bridge = importlib.util.module_from_spec(spec)
spec.loader.exec_module(bridge)


class BridgeTest(unittest.TestCase):
    def new_client(self):
        client = bridge.app.test_client()
        client.environ_base["HTTP_AUTHORIZATION"] = "Bearer bridge-test-token"
        original_post = client.post

        def post(path, **kwargs):
            headers = dict(kwargs.pop("headers", {}) or {})
            token = "agent-test-token" if path.startswith("/agent/") else "bridge-test-token"
            headers.setdefault("Authorization", f"Bearer {token}")
            return original_post(path, headers=headers, **kwargs)

        client.post = post
        return client

    def setUp(self):
        bridge._sandboxes.clear()
        with bridge._agent_condition:
            bridge._agents.clear()
            bridge._idle_agents.clear()
            bridge._reverse_bindings.clear()
            bridge._sandbox_homes.clear()
        bridge.EXEC_MODE = "envd"
        FakeSandbox.created.clear()
        FakeSandbox.instances.clear()
        self.client = self.new_client()
        self.auth = {"Authorization": "Bearer bridge-test-token"}

    def register(self, box=None):
        box = box or FakeSandbox()
        bridge._sandboxes[box.sandbox_id] = box
        return box

    def create_reverse(self, home="/home/user"):
        bridge.EXEC_MODE = "reverse"

        def confirm_ping(task):
            self.assertEqual(task["kind"], "ping")
            return {
                "exit_code": 0,
                "stdout_b64": base64.b64encode(b"ok").decode(),
                "stderr_b64": "",
                "truncated": False,
                "error": "",
            }

        with ThreadPoolExecutor(max_workers=1) as executor:
            future = executor.submit(
                lambda: self.new_client().post(
                    "/v1/sandboxes",
                    headers=self.auth,
                    json={
                        "template": "template-test",
                        "session_id": "session-1",
                        "ttl_seconds": 90,
                        "network_mode": "denied",
                    },
                )
            )
            deadline = time.monotonic() + 2
            while not FakeSandbox.created and time.monotonic() < deadline:
                time.sleep(0.01)
            self.assertTrue(FakeSandbox.created)
            hello = self.client.post("/agent/hello", json={"name": "sandbox-host", "home": home, "euid": 0})
            self.assertEqual(hello.status_code, 200)
            agent_id = hello.get_json()["agent_id"]
            response = self.drive_future(future, agent_id, confirm_ping)
        self.assertEqual(response.status_code, 200, response.get_data(as_text=True))
        self.assertIs(FakeSandbox.created[-1][1]["allow_internet_access"], True)
        return response.get_json()["id"], agent_id

    def drive_reverse(self, rest_call, agent_id, handle_task):
        with ThreadPoolExecutor(max_workers=1) as executor:
            future = executor.submit(rest_call)
            return self.drive_future(future, agent_id, handle_task)

    def drive_future(self, future, agent_id, handle_task):
        while not future.done():
            response = self.new_client().post(
                "/agent/task", json={"agent_id": agent_id, "wait_seconds": 1}
            )
            if response.status_code == 204:
                if future.done():
                    return future.result(3)
                continue
            self.assertEqual(response.status_code, 200, response.get_data(as_text=True))
            task = response.get_json()
            payload = handle_task(task)
            payload["agent_id"] = agent_id
            payload["task_id"] = task["task_id"]
            result = self.new_client().post("/agent/result", json=payload)
            self.assertEqual(result.status_code, 200, result.get_data(as_text=True))
        return future.result(3)

    def serve_task(self, agent_id, handle_task):
        response = self.new_client().post(
            "/agent/task", json={"agent_id": agent_id, "wait_seconds": 2}
        )
        self.assertEqual(response.status_code, 200, response.get_data(as_text=True))
        task = response.get_json()
        payload = handle_task(task)
        payload["agent_id"] = agent_id
        payload["task_id"] = task["task_id"]
        result = self.new_client().post("/agent/result", json=payload)
        self.assertEqual(result.status_code, 200)
        return task

    def test_health_auth_and_create(self):
        self.assertEqual(self.client.get("/healthz").status_code, 200)
        self.assertEqual(bridge.app.test_client().post("/v1/sandboxes", json={}).status_code, 401)
        response = self.client.post(
            "/v1/sandboxes",
            headers=self.auth,
            json={
                "template": "template-test",
                "session_id": "session-1",
                "ttl_seconds": 90,
                "network_mode": "denied",
            },
        )
        self.assertEqual(response.status_code, 200)
        self.assertEqual(response.get_json(), {"id": "sbx-1"})
        template, kwargs = FakeSandbox.created[0]
        self.assertEqual(template, "template-test")
        self.assertEqual(kwargs["timeout"], 90)
        self.assertEqual(kwargs["api_key"], "kci-test-key")
        self.assertIs(kwargs["allow_internet_access"], False)

    def test_create_rejects_wrong_template_and_network(self):
        for body in (
            {"template": "other", "network_mode": "denied"},
            {"template": "template-test", "network_mode": "allowed"},
        ):
            response = self.client.post("/v1/sandboxes", headers=self.auth, json=body)
            self.assertEqual(response.status_code, 400)
        self.assertEqual(FakeSandbox.created, [])

    def test_exec_preserves_argv_and_caps_output(self):
        box = self.register()
        box.stdout = "abcdef"
        box.stderr = "xy"
        response = self.client.post(
            "/v1/sandboxes/sbx-1/exec",
            headers=self.auth,
            json={
                "argv": ["printf", "a b"],
                "budget_seconds": 30,
                "output_cap_bytes": 5,
                "env": {"HOME": "/home/user"},
            },
        )
        self.assertEqual(response.status_code, 200)
        payload = response.get_json()
        self.assertEqual(base64.b64decode(payload["stdout_b64"]), b"abcde")
        self.assertEqual(base64.b64decode(payload["stderr_b64"]), b"")
        self.assertTrue(payload["truncated"])
        self.assertEqual(
            box.commands.calls,
            [
                (
                    "'printf' 'a b'",
                    {"HOME": "/home/user"},
                    30,
                    "/home/user",
                    ["/bin/sh", "-c"],
                )
            ],
        )

    def test_exec_error_does_not_leak_secrets(self):
        box = self.register()
        box.command_error = RuntimeError("kci-test-key bridge-test-token")
        response = self.client.post(
            "/v1/sandboxes/sbx-1/exec", headers=self.auth, json={"argv": ["true"]}
        )
        self.assertEqual(response.status_code, 502)
        body = response.get_data(as_text=True)
        self.assertNotIn("kci-test-key", body)
        self.assertNotIn("bridge-test-token", body)

    def test_file_round_trip_is_binary_and_confined_to_home(self):
        box = self.register()
        payload = b"\x00\xffpayload"
        response = self.client.put(
            "/v1/sandboxes/sbx-1/file?path=dir/a.bin",
            headers=self.auth,
            data=payload,
        )
        self.assertEqual(response.status_code, 200)
        self.assertEqual(box.files.data["/home/user/dir/a.bin"], payload)
        response = self.client.get(
            "/v1/sandboxes/sbx-1/file?path=dir/a.bin", headers=self.auth
        )
        self.assertEqual(response.data, payload)
        response = self.client.get(
            "/v1/sandboxes/sbx-1/file?path=../etc/passwd", headers=self.auth
        )
        self.assertEqual(response.status_code, 400)

    def test_safe_file_script_rejects_symlink_escape(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp) / "home"
            outside = Path(tmp) / "outside"
            root.mkdir()
            outside.mkdir()
            secret = outside / "secret"
            secret.write_bytes(b"secret")
            (root / "link").symlink_to(secret)
            result = subprocess.run(
                [sys.executable, "-c", bridge._SAFE_FILE_SCRIPT, str(root), "link", "read", "1024"],
                capture_output=True,
                check=False,
            )
            self.assertNotEqual(result.returncode, 0)
            (root / "link").unlink()
            (root / "dir").symlink_to(outside, target_is_directory=True)
            result = subprocess.run(
                [sys.executable, "-c", bridge._SAFE_FILE_SCRIPT, str(root), "dir/new.txt", "write", "1024"],
                input=b"payload",
                capture_output=True,
                check=False,
            )
            self.assertNotEqual(result.returncode, 0)
            self.assertFalse((outside / "new.txt").exists())

    def test_safe_file_script_round_trip(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp) / "home"
            root.mkdir()
            result = subprocess.run(
                [
                    sys.executable,
                    "-c",
                    bridge._SAFE_FILE_SCRIPT,
                    str(root),
                    "dir/a.bin",
                    "write",
                    "1024",
                ],
                input=b"\x00\xff",
                capture_output=True,
                check=False,
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual((root / "dir" / "a.bin").read_bytes(), b"\x00\xff")
            result = subprocess.run(
                [
                    sys.executable,
                    "-c",
                    bridge._SAFE_FILE_SCRIPT,
                    str(root),
                    "dir/a.bin",
                    "read",
                    "1024",
                ],
                capture_output=True,
                check=False,
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(base64.b64decode(result.stdout), b"\x00\xff")

    def test_file_operations_use_nofollow_dirfd_helper(self):
        box = self.register()
        box.files.data["/home/user/a.txt"] = b"payload"
        response = self.client.get(
            "/v1/sandboxes/sbx-1/file?path=a.txt", headers=self.auth
        )
        self.assertEqual(response.status_code, 200)
        command = box.commands.calls[-1][0]
        self.assertTrue(command.startswith("python3 -c "))
        self.assertIn("O_NOFOLLOW", command)
        self.assertIn("dir_fd", command)

    def test_export_returns_workspace_tar_without_probe(self):
        box = self.register()
        box.find_output = ".sbx-probe\0dir/a.bin\0"
        box.files.data = {
            "/home/user/.sbx-probe": b"probe",
            "/home/user/dir/a.bin": b"payload",
        }
        response = self.client.post("/v1/sandboxes/sbx-1/export", headers=self.auth)
        self.assertEqual(response.status_code, 200)
        payload = response.data
        response.close()
        with tarfile.open(fileobj=io.BytesIO(payload), mode="r:") as archive:
            self.assertEqual(archive.getnames(), ["dir/a.bin"])
            self.assertEqual(archive.extractfile("dir/a.bin").read(), b"payload")

    def test_export_enforces_file_limit(self):
        box = self.register()
        box.find_output = "big.bin\0"
        box.files.data = {"/home/user/big.bin": b"123456789"}
        with mock.patch.object(bridge, "MAX_EXPORT_FILE_BYTES", 8):
            response = self.client.post("/v1/sandboxes/sbx-1/export", headers=self.auth)
        self.assertEqual(response.status_code, 413)

    def test_delete_contract(self):
        response = self.client.delete("/v1/sandboxes/missing", headers=self.auth)
        self.assertEqual(response.status_code, 404)
        box = self.register()
        response = self.client.delete("/v1/sandboxes/sbx-1", headers=self.auth)
        self.assertEqual(response.status_code, 204)
        self.assertTrue(box.killed)
        self.assertNotIn("sbx-1", bridge._sandboxes)

    def test_failed_delete_keeps_instance_registered(self):
        box = self.register()
        box.kill_error = RuntimeError("kill failed")
        response = self.client.delete("/v1/sandboxes/sbx-1", headers=self.auth)
        self.assertEqual(response.status_code, 502)
        self.assertIn("sbx-1", bridge._sandboxes)

    def test_runtime_health_and_exec_response(self):
        self.assertEqual(self.client.get("/").status_code, 200)
        self.assertEqual(self.client.get("/healthz").status_code, 200)
        box = self.register()
        box.stdout = "ok"
        operation = {
            "op": "exec",
            "sandbox_id": box.sandbox_id,
            "argv": ["printf", "ok"],
        }
        response = self.client.post(
            "/invocations",
            json={"input": json.dumps(operation), "session_id": "runtime-session"},
        )
        self.assertEqual(response.status_code, 200)
        payload = response.get_json()
        self.assertEqual(payload["session_id"], "runtime-session")
        result = json.loads(payload["response"])
        self.assertEqual(base64.b64decode(result["stdout_b64"]), b"ok")

    def test_runtime_read_file_uses_base64_json(self):
        box = self.register()
        box.files.data["/home/user/a.bin"] = b"\x00\xff"
        response = self.client.post(
            "/invocations",
            json={
                "op": "read_file",
                "sandbox_id": box.sandbox_id,
                "path": "a.bin",
                "session_id": "runtime-session",
            },
        )
        self.assertEqual(response.status_code, 200)
        result = json.loads(response.get_json()["response"])
        self.assertEqual(base64.b64decode(result["body_b64"]), b"\x00\xff")

    def test_runtime_rejects_bad_input_and_maps_timeout(self):
        response = self.client.post("/invocations", data="not-json", content_type="application/json")
        self.assertEqual(response.status_code, 400)
        box = self.register()
        box.command_error = FakeTimeoutException("timeout")
        response = self.client.post(
            "/invocations",
            json={
                "op": "exec",
                "sandbox_id": box.sandbox_id,
                "argv": ["sleep", "2"],
                "session_id": "runtime-session",
            },
        )
        self.assertEqual(response.status_code, 504)

    def test_runtime_same_session_conflict(self):
        self.register()
        entered = threading.Event()
        release = threading.Event()

        def blocking_exec(sid, body):
            entered.set()
            release.wait(2)
            return {"exit_code": 0}, 200

        operation = {
            "op": "exec",
            "sandbox_id": "sbx-1",
            "argv": ["true"],
            "session_id": "shared-session",
        }
        with mock.patch.object(bridge, "_exec", side_effect=blocking_exec):
            with ThreadPoolExecutor(max_workers=1) as executor:
                first = executor.submit(
                    lambda: bridge.app.test_client().post("/invocations", json=operation, headers=self.auth)
                )
                self.assertTrue(entered.wait(1))
                second = self.client.post("/invocations", json=operation)
                self.assertEqual(second.status_code, 409)
                release.set()
                self.assertEqual(first.result(2).status_code, 200)

    def test_runtime_unexpected_failure_is_502(self):
        operation = {
            "op": "exec",
            "sandbox_id": "sbx-1",
            "argv": ["true"],
            "session_id": "runtime-session",
        }
        with mock.patch.object(bridge, "_exec", side_effect=RuntimeError("failed")):
            response = self.client.post("/invocations", json=operation)
        self.assertEqual(response.status_code, 502)

    def test_runtime_create_timeout_is_504(self):
        operation = {
            "op": "create",
            "template": "template-test",
            "network_mode": "denied",
            "session_id": "runtime-session",
        }
        with mock.patch.object(
            bridge.Sandbox, "create", side_effect=FakeTimeoutException("timeout")
        ):
            response = self.client.post("/invocations", json=operation)
        self.assertEqual(response.status_code, 504)

    def test_reverse_exec_queue_and_result_conflict(self):
        sandbox_id, agent_id = self.create_reverse()

        def handle(task):
            self.assertEqual(task["kind"], "exec")
            self.assertEqual(task["argv"], ["printf", "ok"])
            with bridge._agent_condition:
                expires_at = bridge._agents[agent_id]["current"]["expires_at"]
            self.assertGreater(expires_at, time.monotonic() + task["budget_seconds"])
            conflict = self.client.post("/agent/task", json={"agent_id": agent_id})
            self.assertEqual(conflict.status_code, 409)
            recovered = self.client.post(
                "/agent/task", json={"agent_id": agent_id, "recover": True}
            )
            self.assertEqual(recovered.status_code, 200)
            self.assertEqual(recovered.get_json()["task_id"], task["task_id"])
            wrong = self.client.post(
                "/agent/result",
                json={"agent_id": agent_id, "task_id": "wrong", "exit_code": 0},
            )
            self.assertEqual(wrong.status_code, 409)
            return {
                "exit_code": 0,
                "stdout_b64": base64.b64encode(b"ok").decode(),
                "stderr_b64": "",
                "truncated": False,
                "error": "",
            }

        response = self.drive_reverse(
            lambda: bridge.app.test_client().post(
                f"/v1/sandboxes/{sandbox_id}/exec",
                headers=self.auth,
                json={"argv": ["printf", "ok"], "budget_seconds": 5},
            ),
            agent_id,
            handle,
        )
        self.assertEqual(response.status_code, 200, response.get_data(as_text=True))
        self.assertEqual(base64.b64decode(response.get_json()["stdout_b64"]), b"ok")

    def test_reverse_read_write_and_export(self):
        sandbox_id, agent_id = self.create_reverse(home="/home/dev")
        files = {}

        def handle(task):
            base = {
                "exit_code": 0,
                "stdout_b64": "",
                "stderr_b64": "",
                "truncated": False,
                "error": "",
            }
            if task["kind"] == "write":
                files[task["path"]] = base64.b64decode(task["data_b64"])
                return base
            if task["kind"] == "read":
                self.assertEqual(task["output_cap_bytes"], bridge.MAX_REVERSE_FILE_BYTES)
                encoded_size = 4 * ((task["output_cap_bytes"] + 2) // 3)
                self.assertLessEqual(encoded_size, bridge.app.config["MAX_CONTENT_LENGTH"])
                base["stdout_b64"] = base64.b64encode(files[task["path"]]).decode()
                return base
            if task["kind"] == "exec":
                self.assertEqual(task["argv"][1], "/home/dev")
                base["stdout_b64"] = base64.b64encode(b"a.bin\0").decode()
                return base
            self.fail(task)

        written = self.drive_reverse(
            lambda: bridge.app.test_client().put(
                f"/v1/sandboxes/{sandbox_id}/file?path=a.bin",
                headers=self.auth,
                data=b"payload",
            ),
            agent_id,
            handle,
        )
        self.assertEqual(written.status_code, 200, written.get_data(as_text=True))
        read = self.drive_reverse(
            lambda: bridge.app.test_client().get(
                f"/v1/sandboxes/{sandbox_id}/file?path=a.bin", headers=self.auth
            ),
            agent_id,
            handle,
        )
        self.assertEqual(read.data, b"payload")
        exported = self.drive_reverse(
            lambda: bridge.app.test_client().post(
                f"/v1/sandboxes/{sandbox_id}/export", headers=self.auth
            ),
            agent_id,
            handle,
        )
        self.assertEqual(exported.status_code, 200, exported.get_data(as_text=True))
        payload = exported.data
        exported.close()
        with tarfile.open(fileobj=io.BytesIO(payload), mode="r:") as archive:
            self.assertEqual(archive.extractfile("a.bin").read(), b"payload")

    def test_reverse_exec_timeout(self):
        sandbox_id, agent_id = self.create_reverse()
        with mock.patch.object(bridge, "AGENT_TASK_GRACE_SECONDS", 1), ThreadPoolExecutor(max_workers=1) as executor:
            future = executor.submit(
                lambda: self.new_client().post(
                    f"/v1/sandboxes/{sandbox_id}/exec",
                    headers=self.auth,
                    json={"argv": ["sleep", "30"], "budget_seconds": 1},
                )
            )
            response = self.client.post("/agent/task", json={"agent_id": agent_id})
            self.assertEqual(response.status_code, 200)
            self.assertEqual(future.result(3).status_code, 504)
            with bridge._agent_condition:
                self.assertIsNone(bridge._agents[agent_id]["current"])

    def test_reverse_binding_loss_is_503(self):
        sandbox_id, agent_id = self.create_reverse()
        with bridge._agent_condition:
            bridge._reverse_bindings.clear()
            bridge._agents.pop(agent_id)
        box = bridge._sandboxes[sandbox_id]
        response = self.client.post(
            f"/v1/sandboxes/{sandbox_id}/exec",
            headers=self.auth,
            json={"argv": ["true"], "budget_seconds": 1},
        )
        self.assertEqual(response.status_code, 503)
        self.assertEqual(box.commands.calls, [])

    def test_reverse_rejects_relative_path_escape_before_queue(self):
        sandbox_id, _ = self.create_reverse()
        with mock.patch.object(bridge, "_reverse_task", side_effect=AssertionError("queued")):
            read = self.client.get(
                f"/v1/sandboxes/{sandbox_id}/file?path=../etc/passwd", headers=self.auth
            )
            write = self.client.put(
                f"/v1/sandboxes/{sandbox_id}/file?path=../etc/passwd",
                headers=self.auth,
                data=b"x",
            )
        self.assertEqual(read.status_code, 400)
        self.assertEqual(write.status_code, 400)

    def test_reverse_exec_waits_for_agent_timeout_result(self):
        sandbox_id, agent_id = self.create_reverse()
        seen = {}

        def handle(task):
            seen["budget"] = task["budget_seconds"]
            return {
                "exit_code": 124,
                "stdout_b64": "",
                "stderr_b64": "",
                "truncated": False,
                "error": "timeout",
            }

        original = bridge._reverse_task

        def spy(sid, kind, payload, timeout):
            seen["timeout"] = timeout
            return original(sid, kind, payload, timeout)

        with mock.patch.object(bridge, "_reverse_task", side_effect=spy):
            response = self.drive_reverse(
                lambda: self.new_client().post(
                    f"/v1/sandboxes/{sandbox_id}/exec",
                    headers=self.auth,
                    json={"argv": ["sleep", "30"], "budget_seconds": 5},
                ),
                agent_id,
                handle,
            )
        self.assertEqual(response.status_code, 200)
        self.assertTrue(response.get_json()["timed_out"])
        self.assertEqual(seen["budget"], 5)
        self.assertEqual(seen["timeout"], 5 + bridge.AGENT_TASK_GRACE_SECONDS)

    def test_reverse_agent_error_is_sanitized_502(self):
        sandbox_id, agent_id = self.create_reverse()

        def handle(task):
            return {
                "exit_code": 1,
                "stdout_b64": "",
                "stderr_b64": "",
                "truncated": False,
                "error": "RuntimeError: bridge-test-token failed",
            }

        response = self.drive_reverse(
            lambda: self.new_client().post(
                f"/v1/sandboxes/{sandbox_id}/exec",
                headers=self.auth,
                json={"argv": ["false"], "budget_seconds": 5},
            ),
            agent_id,
            handle,
        )
        self.assertEqual(response.status_code, 502)
        body = response.get_data(as_text=True)
        self.assertIn("RuntimeError", body)
        self.assertNotIn("bridge-test-token", body)

    def test_reverse_expired_current_task_is_reaped(self):
        sandbox_id, agent_id = self.create_reverse()
        with mock.patch.object(bridge, "AGENT_TASK_GRACE_SECONDS", 1), ThreadPoolExecutor(max_workers=1) as executor:
            future = executor.submit(
                lambda: bridge.app.test_client().post(
                    f"/v1/sandboxes/{sandbox_id}/exec",
                    headers=self.auth,
                    json={"argv": ["sleep", "30"], "budget_seconds": 1},
                )
            )
            response = self.client.post("/agent/task", json={"agent_id": agent_id})
            self.assertEqual(response.status_code, 200)
            with bridge._agent_condition:
                bridge._agents[agent_id]["current"]["expires_at"] = time.monotonic()
                bridge._agent_condition.notify_all()
            deadline = time.monotonic() + 2
            while agent_id in bridge._agents and time.monotonic() < deadline:
                time.sleep(0.02)
            self.assertNotIn(agent_id, bridge._agents)
            self.assertEqual(self.client.post("/agent/task", json={"agent_id": agent_id}).status_code, 404)
            self.assertEqual(future.result(3).status_code, 504)

    def test_reverse_create_bind_timeout(self):
        bridge.EXEC_MODE = "reverse"
        with mock.patch.object(bridge, "AGENT_BIND_TIMEOUT_SECONDS", 1), mock.patch.object(
            bridge, "AGENT_PING_TIMEOUT_SECONDS", 1
        ), ThreadPoolExecutor(max_workers=1) as executor:
            future = executor.submit(
                lambda: self.new_client().post(
                    "/v1/sandboxes",
                    headers=self.auth,
                    json={
                        "template": "template-test",
                        "session_id": "session-1",
                        "ttl_seconds": 90,
                        "network_mode": "denied",
                    },
                )
            )
            deadline = time.monotonic() + 2
            while not FakeSandbox.created and time.monotonic() < deadline:
                time.sleep(0.01)
            self.assertTrue(FakeSandbox.created)
            agent_id = self.client.post(
                "/agent/hello", json={"name": "dead", "home": "/home/user", "euid": 0}
            ).get_json()["agent_id"]
            response = self.drive_future(
                future,
                agent_id,
                lambda task: {
                    "exit_code": 1,
                    "stdout_b64": "",
                    "stderr_b64": "",
                    "truncated": False,
                    "error": "dead",
                },
            )
        self.assertEqual(response.status_code, 504, response.get_data(as_text=True))
        self.assertTrue(FakeSandbox.created)
        self.assertTrue(FakeSandbox.instances[-1].killed)
        self.assertNotIn(agent_id, bridge._agents)

    def test_reverse_binding_uses_hello_fifo(self):
        bridge.EXEC_MODE = "reverse"
        boxes = [FakeSandbox("sbx-a"), FakeSandbox("sbx-b")]
        body = {
            "template": "template-test",
            "session_id": "session-1",
            "ttl_seconds": 90,
            "network_mode": "denied",
        }
        def ping(task):
            return {
                "exit_code": 0,
                "stdout_b64": base64.b64encode(b"ok").decode(),
                "stderr_b64": "",
                "truncated": False,
                "error": "",
            }

        created_boxes = []

        def create_box(*args, **kwargs):
            box = boxes[len(created_boxes)]
            created_boxes.append(box)
            return box

        with mock.patch.object(bridge.Sandbox, "create", side_effect=create_box):
            with ThreadPoolExecutor(max_workers=2) as executor:
                futures = [
                    executor.submit(
                        lambda: self.new_client().post("/v1/sandboxes", headers=self.auth, json=body)
                    )
                    for _ in boxes
                ]
                deadline = time.monotonic() + 2
                while not created_boxes and time.monotonic() < deadline:
                    time.sleep(0.01)
                self.assertTrue(created_boxes)
                first = self.client.post(
                    "/agent/hello", json={"name": "first", "home": "/home/user", "euid": 0}
                ).get_json()["agent_id"]
                self.serve_task(first, ping)
                deadline = time.monotonic() + 2
                while len(created_boxes) < 2 and time.monotonic() < deadline:
                    time.sleep(0.01)
                self.assertEqual(len(created_boxes), 2)
                second = self.client.post(
                    "/agent/hello", json={"name": "second", "home": "/home/user", "euid": 0}
                ).get_json()["agent_id"]
                self.serve_task(second, ping)
                responses = [future.result(5) for future in futures]
        self.assertTrue(all(response.status_code == 200 for response in responses))
        self.assertEqual(bridge._reverse_bindings, {"sbx-a": first, "sbx-b": second})

    def test_reverse_rejects_unprivileged_agent(self):
        """非 root 的 agent 无法降权，令牌会暴露给任务进程，必须拒收。"""
        self.client.post("/agent/hello", json={"name": "x", "home": "/home/user", "euid": 1000})
        response = self.client.post(
            "/agent/hello", json={"name": "x", "home": "/home/user", "euid": 1000}
        )
        self.assertEqual(response.status_code, 403)

    def test_reverse_rejects_agent_from_before_create(self):
        bridge.EXEC_MODE = "reverse"
        old_agent = self.client.post(
            "/agent/hello", json={"name": "old", "home": "/home/user", "euid": 0}
        ).get_json()["agent_id"]
        with ThreadPoolExecutor(max_workers=1) as executor:
            future = executor.submit(
                lambda: self.new_client().post(
                    "/v1/sandboxes",
                    headers=self.auth,
                    json={
                        "template": "template-test",
                        "session_id": "session-1",
                        "ttl_seconds": 90,
                        "network_mode": "denied",
                    },
                )
            )
            deadline = time.monotonic() + 2
            while not FakeSandbox.created and time.monotonic() < deadline:
                time.sleep(0.01)
            self.assertTrue(FakeSandbox.created)
            new_agent = self.client.post(
                "/agent/hello", json={"name": "new", "home": "/home/user", "euid": 0}
            ).get_json()["agent_id"]
            response = self.drive_future(
                future,
                new_agent,
                lambda task: {
                    "exit_code": 0,
                    "stdout_b64": base64.b64encode(b"ok").decode(),
                    "stderr_b64": "",
                    "truncated": False,
                    "error": "",
                },
            )
        self.assertEqual(response.status_code, 200)
        self.assertEqual(bridge._reverse_bindings[response.get_json()["id"]], new_agent)
        self.assertNotEqual(bridge._reverse_bindings[response.get_json()["id"]], old_agent)

    def test_agent_empty_poll_is_204(self):
        agent_id = self.client.post("/agent/hello", json={"name": "idle", "home": "/home/user", "euid": 0}).get_json()["agent_id"]
        response = self.client.post(
            "/agent/task", json={"agent_id": agent_id, "wait_seconds": 1}
        )
        self.assertEqual(response.status_code, 204)

    def test_agent_endpoints_require_bearer(self):
        client = bridge.app.test_client()
        for path, body in (
            ("/agent/hello", {"name": "host"}),
            ("/agent/task", {"agent_id": "a"}),
            ("/agent/result", {"agent_id": "a", "task_id": "t", "exit_code": 0}),
        ):
            with self.subTest(path=path):
                self.assertEqual(client.post(path, json=body).status_code, 401)

    def test_invocations_requires_bearer(self):
        response = bridge.app.test_client().post(
            "/invocations", json={"op": "ping", "session_id": "s"}
        )
        self.assertEqual(response.status_code, 401)

    def test_trust_any_does_not_bypass_required_auth(self):
        with mock.patch.dict(os.environ, {"TRUST_ANY": "1"}):
            client = bridge.app.test_client()
            self.assertEqual(client.post("/agent/hello", json={}).status_code, 401)
            self.assertEqual(client.post("/v1/sandboxes", json={}).status_code, 401)
            self.assertNotEqual(client.post("/invocations", json={}).status_code, 401)

    def test_bridge_and_agent_tokens_are_not_interchangeable(self):
        agent_response = bridge.app.test_client().post(
            "/agent/hello",
            json={"name": "host", "home": "/home/user", "euid": 0},
            headers={"Authorization": "Bearer bridge-test-token"},
        )
        self.assertEqual(agent_response.status_code, 401)
        bridge_response = bridge.app.test_client().post(
            "/invocations",
            json={},
            headers={"Authorization": "Bearer agent-test-token"},
        )
        self.assertEqual(bridge_response.status_code, 401)

    def test_agent_hello_rejects_non_string_home(self):
        response = self.client.post(
            "/agent/hello", json={"name": "host", "home": 1000}
        )
        self.assertEqual(response.status_code, 400)

    def test_sandbox_create_failure_cleans_new_agents(self):
        for exception, expected_status in ((RuntimeError("create failed"), 502), (FakeTimeoutException("timeout"), 504)):
            with self.subTest(exception=type(exception).__name__):
                with bridge._agent_condition:
                    bridge._agents.clear()
                    bridge._idle_agents.clear()
                    bridge._reverse_bindings.clear()
                    bridge._sandbox_homes.clear()
                bridge.EXEC_MODE = "reverse"
                entered = threading.Event()
                release = threading.Event()

                def fail_create(*args, **kwargs):
                    entered.set()
                    release.wait(2)
                    raise exception

                with mock.patch.object(bridge.Sandbox, "create", side_effect=fail_create):
                    with ThreadPoolExecutor(max_workers=1) as executor:
                        future = executor.submit(
                            lambda: self.new_client().post(
                                "/v1/sandboxes",
                                headers=self.auth,
                                json={
                                    "template": "template-test",
                                    "session_id": "session-1",
                                    "ttl_seconds": 90,
                                    "network_mode": "denied",
                                },
                            )
                        )
                        self.assertTrue(entered.wait(1))
                        hello = self.client.post(
                            "/agent/hello", json={"name": "late", "home": "/home/user", "euid": 0}
                        )
                        self.assertEqual(hello.status_code, 200)
                        release.set()
                        response = future.result(3)
                self.assertEqual(response.status_code, expected_status)
                self.assertEqual(bridge._agents, {})

    def test_debug_endpoints_are_disabled_by_default(self):
        client = bridge.app.test_client()
        self.assertEqual(client.get("/whoami").status_code, 404)
        self.assertEqual(client.get("/selftest").status_code, 404)


if __name__ == "__main__":
    unittest.main()
