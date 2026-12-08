import base64
import importlib.util
import io
import json
import os
import sys
import tarfile
import threading
import types
import unittest
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path
from types import SimpleNamespace
from unittest import mock


class FakeFileNotFoundException(Exception):
    pass


class FakeTimeoutException(Exception):
    pass


class FakeStream:
    def __init__(self, value):
        self.value = value

    def __enter__(self):
        return self

    def __exit__(self, *args):
        pass

    def __iter__(self):
        return iter((self.value,))


class FakeFiles:
    def __init__(self):
        self.data = {}

    def read(self, path, format="text"):
        try:
            value = self.data[path]
        except KeyError as exc:
            raise FakeFileNotFoundException(path) from exc
        if format == "stream":
            return FakeStream(value)
        return value if format == "bytes" else value.decode()

    def write(self, path, data):
        self.data[path] = data.encode() if isinstance(data, str) else bytes(data)


class FakeCommands:
    def __init__(self, box):
        self.box = box
        self.calls = []

    def run(self, command, envs=None, timeout=None, cwd=None, shell=None):
        self.calls.append((command, envs, timeout, cwd, shell))
        if self.box.command_error is not None:
            raise self.box.command_error
        if command.startswith("find "):
            return SimpleNamespace(stdout=self.box.find_output, stderr="", exit_code=0)
        if command.startswith("realpath "):
            output = self.box.realpath_output or command.rsplit("'", 2)[1]
            return SimpleNamespace(stdout=output + "\n", stderr="", exit_code=0)
        return SimpleNamespace(
            stdout=self.box.stdout,
            stderr=self.box.stderr,
            exit_code=self.box.exit_code,
        )


class FakeSandbox:
    created = []

    def __init__(self, sandbox_id="sbx-1"):
        self.sandbox_id = sandbox_id
        self.files = FakeFiles()
        self.commands = FakeCommands(self)
        self.find_output = ""
        self.stdout = ""
        self.stderr = ""
        self.exit_code = 0
        self.command_error = None
        self.realpath_output = None
        self.kill_error = None
        self.killed = False

    @classmethod
    def create(cls, template, **kwargs):
        cls.created.append((template, kwargs))
        return cls()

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
    KCI_TEMPLATE_ID="template-test",
    KCI_API_KEY="kci-test-key",
)
spec = importlib.util.spec_from_file_location(
    "kci_bridge", Path(__file__).with_name("bridge.py")
)
bridge = importlib.util.module_from_spec(spec)
spec.loader.exec_module(bridge)


class BridgeTest(unittest.TestCase):
    def setUp(self):
        bridge._sandboxes.clear()
        FakeSandbox.created.clear()
        self.client = bridge.app.test_client()
        self.auth = {"Authorization": "Bearer bridge-test-token"}

    def register(self, box=None):
        box = box or FakeSandbox()
        bridge._sandboxes[box.sandbox_id] = box
        return box

    def test_health_auth_and_create(self):
        self.assertEqual(self.client.get("/healthz").status_code, 200)
        self.assertEqual(self.client.post("/v1/sandboxes", json={}).status_code, 401)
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

    def test_file_rejects_symlink_escape(self):
        box = self.register()
        box.realpath_output = "/etc/passwd"
        response = self.client.get(
            "/v1/sandboxes/sbx-1/file?path=link", headers=self.auth
        )
        self.assertEqual(response.status_code, 400)
        self.assertEqual(box.files.data, {})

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
                    lambda: bridge.app.test_client().post("/invocations", json=operation)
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


if __name__ == "__main__":
    unittest.main()
