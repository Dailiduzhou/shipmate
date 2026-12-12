"""agent.adapters.model_adapter 单元测试：单回合契约、出口脱敏、零上游正文泄露与
``.env`` 装配形状。网关假件只替代 ``ksadk.model_gateway`` 的 ``complete`` 协程；
``from_env`` 的装配形状用注入 ``sys.modules`` 的桩模块断言。
"""

from __future__ import annotations

import asyncio
import collections
import http.server
import json
import os
import sys
import threading
import time
import types
import unittest
from dataclasses import dataclass, field
from unittest import mock

from agent.adapters import model_adapter
from agent.adapters.model_adapter import (
    ModelBindingUnavailable,
    ModelGatewayUnavailable,
    ModelProtocolError,
    DirectModelAdapter,
    KsadkModelAdapter,
    model_client_from_env,
    model_endpoint,
)
from agent.adapters.ports import ModelMessage, ModelTurn, ToolCall

POLICY = object()
TOOLS = [{"type": "function", "name": "shell", "parameters": {"type": "object"}}]
ENV = {
    "OPENAI_API_KEY": "sk-model-key-0123456789",
    "OPENAI_BASE_URL": "https://models.example.invalid/v1",
    "OPENAI_MODEL_NAME": "glm-5.1",
}


@dataclass(frozen=True)
class _Usage:
    total_tokens: int = 0


@dataclass(frozen=True)
class _Call:
    id: str
    name: str
    arguments: str


@dataclass(frozen=True)
class _Response:
    content: str = ""
    finish_reason: str = "stop"
    usage: _Usage = field(default_factory=_Usage)
    tool_calls: tuple = ()


class FakeGateway:
    def __init__(self, responses=(), error=None, delay_s=0.0):
        self.responses = list(responses)
        self.error = error
        self.delay_s = delay_s
        self.calls: list = []
        self.closed = False

    async def complete(self, model, **kwargs):
        self.calls.append((model, kwargs))
        if self.delay_s:
            await asyncio.sleep(self.delay_s)
        if self.error is not None:
            raise self.error
        return self.responses.pop(0)

    async def aclose(self):
        self.closed = True


class ModelTurnTest(unittest.TestCase):
    def setUp(self):
        self.gateway = FakeGateway()
        self.adapter = KsadkModelAdapter(self.gateway, "glm-5.1", network_policy=POLICY,
                                         timeout_s=5)
        self.addCleanup(self.adapter.close)

    def test_tool_call_is_decoded_into_a_single_turn(self):
        self.gateway.responses = [_Response(
            tool_calls=(_Call("call_1", "shell", '{"unified_diff": "+x"}'),),
            usage=_Usage(120))]

        turn = self.adapter.complete(
            [ModelMessage("system", "s"), ModelMessage("user", "u")], TOOLS)

        self.assertEqual(turn, ModelTurn(
            tool_calls=(ToolCall(name="shell", arguments={"unified_diff": "+x"}),),
            usage_tokens=120))
        model, kwargs = self.gateway.calls[0]
        self.assertIs(model, "glm-5.1")
        self.assertEqual(kwargs, {
            "messages": [{"role": "system", "content": "s"},
                         {"role": "user", "content": "u"}],
            "network_policy": POLICY,
            "timeout_seconds": 5.0,
            "max_attempts": 1,
            "backoff_seconds": 0.0,
            "tools": TOOLS,
            "parallel_tool_calls": False,
            "max_output_tokens": None,
        })

    def test_text_turns_and_usage_fallback(self):
        self.gateway.responses = [_Response(content="done", usage=_Usage(31))]
        self.gateway.responses.append(_Response(content="   "))
        self.gateway.responses.append(
            _Response(tool_calls=(_Call("c", "shell", '{"a": 1}'),),
                      usage=type("U", (), {"total_tokens": None, "input_tokens": 7,
                                           "output_tokens": 5})()))

        messages = [ModelMessage("user", "u")]
        self.assertEqual(self.adapter.complete(messages, []),
                         ModelTurn(text="done", usage_tokens=31))
        self.assertEqual(self.adapter.complete(messages, []).text, None)
        self.assertEqual(self.adapter.complete(messages, []).usage_tokens, 12)

    def test_tool_role_message_carries_its_name(self):
        self.gateway.responses = [_Response(content="ok")]

        self.adapter.complete(
            [ModelMessage("tool", "result", tool_name="shell"),
             ModelMessage("assistant", "earlier")], [])

        self.assertEqual(self.gateway.calls[0][1]["messages"], [
            {"role": "tool", "content": "result", "name": "shell"},
            {"role": "assistant", "content": "earlier"},
        ])

    def test_several_tool_calls_in_one_turn_are_all_returned_in_order(self):
        self.gateway.responses = [_Response(tool_calls=(
            _Call("c", "shell", '{"unified_diff":"+x"}'), _Call("d", "shell", '{"unified_diff":"+y"}')))]

        turn = self.adapter.complete([ModelMessage("user", "u")], TOOLS)

        self.assertEqual([call.arguments for call in turn.tool_calls],
                         [{"unified_diff": "+x"}, {"unified_diff": "+y"}])
        self.assertIsNone(turn.text)

    def test_malformed_turns_are_protocol_errors(self):
        bad = [
            _Response(tool_calls=(_Call("c", "shell", "not json"),)),
            _Response(tool_calls=(_Call("c", "shell", "[1, 2]"),)),
            _Response(tool_calls=(_Call("c", "", "{}"),)),
            _Response(usage=type("U", (), {"total_tokens": -3})()),
            _Response(content=42),
        ]
        self.gateway.responses = bad

        for _ in bad:
            with self.assertRaises(ModelProtocolError):
                self.adapter.complete([ModelMessage("user", "u")], TOOLS)

    def test_outgoing_context_is_redacted_at_the_egress(self):
        secret = "ghp_0123456789abcdefghijklmn"
        canary = "CANARY-9f3a2b1c"
        gateway = FakeGateway(responses=[_Response(content="ok")])
        adapter = KsadkModelAdapter(gateway, "m", network_policy=POLICY,
                                    canary_samples=(canary,))
        self.addCleanup(adapter.close)
        message = ModelMessage("user", f"value {secret} canary {canary}")

        adapter.complete([message], [])

        sent = gateway.calls[0][1]["messages"][0]["content"]
        self.assertNotIn(secret, sent)
        self.assertNotIn(canary, sent)
        self.assertIn("<redacted:github-token>", sent)
        self.assertIn("<redacted:canary>", sent)
        self.assertEqual(message.content, f"value {secret} canary {canary}")

    def test_gateway_failures_surface_without_provider_text(self):
        echoed = RuntimeError("Authorization: Bearer sk-live-1234567890; provider echoed the prompt")
        denied = RuntimeError("redirect")
        denied.code = "NETWORK_TARGET_DENIED"

        class BrokenGateway:
            def complete(self, model, **kwargs):
                raise TypeError("unexpected keyword")

        texts = []
        for gateway in (FakeGateway(error=echoed), FakeGateway(error=denied), BrokenGateway()):
            adapter = KsadkModelAdapter(gateway, "m", network_policy=POLICY, timeout_s=5)
            self.addCleanup(adapter.close)
            with self.assertRaises(ModelGatewayUnavailable) as caught:
                adapter.complete([ModelMessage("user", "u")], TOOLS)
            text = str(caught.exception)
            texts.append(text)
            self.assertTrue(text.startswith("model gateway call failed: "), text)
            for leak in ("sk-live-1234567890", "provider echoed", "redirect"):
                self.assertNotIn(leak, text)
            self.assertIsNone(caught.exception.__cause__)
        self.assertIn("model gateway call failed: RuntimeError NETWORK_TARGET_DENIED", texts)
        self.assertIn("model gateway call failed: TypeError", texts)

    def test_a_slow_gateway_is_bounded_by_the_turn_timeout(self):
        adapter = KsadkModelAdapter(FakeGateway(responses=[_Response()], delay_s=5),
                                   "m", network_policy=POLICY, timeout_s=0.2)
        self.addCleanup(adapter.close)

        with mock.patch.object(model_adapter, "_BRIDGE_GRACE_S", 0.3), \
                self.assertRaises(ModelGatewayUnavailable) as caught:
            adapter.complete([ModelMessage("user", "u")], [])

        self.assertIn("timed out", str(caught.exception))

    def test_calls_work_on_a_thread_that_already_runs_an_event_loop(self):
        self.gateway.responses = [_Response(content="done")]

        async def main():
            return await asyncio.to_thread(
                self.adapter.complete, [ModelMessage("user", "u")], [])

        self.assertEqual(asyncio.run(main()).text, "done")

    def test_two_adapters_do_not_share_a_gateway_loop(self):
        other_gateway = FakeGateway(responses=[_Response(content="second")])
        other = KsadkModelAdapter(other_gateway, "m", network_policy=POLICY, timeout_s=5)
        self.addCleanup(other.close)
        self.gateway.responses = [_Response(content="first")]

        self.assertEqual(self.adapter.complete([ModelMessage("user", "u")], []).text, "first")
        self.assertEqual(other.complete([ModelMessage("user", "u")], []).text, "second")

    def test_close_shuts_the_gateway_down_and_rejects_non_positive_limits(self):
        adapter = KsadkModelAdapter(self.gateway, "m", network_policy=POLICY)
        adapter.close()
        self.assertTrue(self.gateway.closed)
        for options in ({"timeout_s": 0}, {"max_output_tokens": -1}, {"max_output_tokens": 1.5}):
            with self.subTest(options=options), self.assertRaises(ValueError):
                KsadkModelAdapter(self.gateway, "m", network_policy=POLICY, **options)


class _StubResolver:
    def __init__(self):
        self.session: dict[str, str] = {}

    def put_session(self, name, value):
        self.session[name] = value


class _RecordingGateway:
    instances: list = []

    def __init__(self, *, credential_resolver):
        self.credential_resolver = credential_resolver
        self.calls: list = []
        type(self).instances.append(self)

    async def complete(self, model, **kwargs):
        self.calls.append((model, kwargs))
        return _Response(content="ok")


def _stub_model_gateway():
    module = types.ModuleType("ksadk.model_gateway")
    module.CredentialResolver = _StubResolver
    module.ModelGatewayClient = _RecordingGateway
    module.ModelParameters = lambda: {"defaults": "server-side"}
    module.NetworkPolicy = lambda **kwargs: kwargs
    module.ResolvedModel = lambda **kwargs: kwargs
    package = types.ModuleType("ksadk")
    package.model_gateway = module
    return {"ksadk": package, "ksadk.model_gateway": module}


class FromEnvTest(unittest.TestCase):
    def setUp(self):
        _RecordingGateway.instances.clear()
        patcher = mock.patch.dict(sys.modules, _stub_model_gateway())
        patcher.start()
        self.addCleanup(patcher.stop)

    def test_missing_platform_variables_are_named_and_refused(self):
        for name in ENV:
            environ = {key: value for key, value in ENV.items() if key != name}
            with self.subTest(missing=name), self.assertRaises(ModelBindingUnavailable) as caught:
                KsadkModelAdapter.from_env(environ=environ)
            self.assertIn(name, str(caught.exception))

    def test_unknown_wire_api_is_refused_instead_of_defaulting(self):
        with self.assertRaises(ModelBindingUnavailable) as caught:
            KsadkModelAdapter.from_env(environ={**ENV, "KSADK_MODEL_WIRE_API": "grpc"})
        self.assertIn("KSADK_MODEL_WIRE_API", str(caught.exception))

    def test_unsafe_base_urls_are_refused(self):
        for base in ("ftp://models.example.invalid/v1", "https://user:pw@models.example.invalid/v1",
                     "https://models.example.invalid/v1?key=abc", "models.example.invalid"):
            with self.subTest(base=base), self.assertRaises(ModelBindingUnavailable):
                KsadkModelAdapter.from_env(environ={**ENV, "OPENAI_BASE_URL": base})

    def test_missing_sdk_is_reported_as_unavailable(self):
        with mock.patch.dict(sys.modules, {"ksadk": None}):
            with self.assertRaises(ModelBindingUnavailable) as caught:
                KsadkModelAdapter.from_env(environ=ENV)
        self.assertIn("ksadk==0.8.9", str(caught.exception))

    def test_binding_holds_the_key_in_the_gateway_credential_table_only(self):
        with mock.patch.dict(os.environ, {"OPENAI_API_KEY": "stale-process-value"}):
            adapter = KsadkModelAdapter.from_env(environ=ENV)
            self.addCleanup(adapter.close)
            adapter.complete([ModelMessage("user", "hello")], TOOLS)
            # 进程环境保持原样：Key 只进网关的会话级凭据表。
            self.assertEqual(os.environ.get("OPENAI_API_KEY"), "stale-process-value")

        gateway = _RecordingGateway.instances[-1]
        self.assertEqual(gateway.credential_resolver.session,
                         {"OPENAI_API_KEY": ENV["OPENAI_API_KEY"]})
        model, kwargs = gateway.calls[0]
        self.assertEqual(model, {
            "provider": "openai-compatible",
            "model": "glm-5.1",
            "endpoint_url": "https://models.example.invalid/v1/chat/completions",
            "credential_ref": "env://OPENAI_API_KEY",
            "parameters": {"defaults": "server-side"},
            "wire_api": "chat",
        })
        self.assertEqual(kwargs["network_policy"], {
            "mode": "restricted",
            "allowed_hosts": ["models.example.invalid"],
            "allow_private_network": False,
        })
        self.assertNotIn(ENV["OPENAI_API_KEY"], json.dumps(kwargs))
        self.assertEqual(kwargs["max_attempts"], 1)

    def test_wire_api_and_private_network_policy_are_explicit(self):
        environ = {**ENV, "KSADK_MODEL_WIRE_API": "responses"}
        adapter = KsadkModelAdapter.from_env(environ=environ, allow_private_network=True,
                                             timeout_s=30, max_output_tokens=2048)
        self.addCleanup(adapter.close)
        adapter.complete([ModelMessage("user", "hello")], [])

        model, kwargs = _RecordingGateway.instances[-1].calls[0]
        self.assertEqual(model["wire_api"], "responses")
        self.assertEqual(model["endpoint_url"], "https://models.example.invalid/v1/responses")
        self.assertEqual(kwargs["network_policy"]["allow_private_network"], True)
        self.assertEqual((kwargs["timeout_seconds"], kwargs["max_output_tokens"]), (30.0, 2048))


class ModelEndpointTest(unittest.TestCase):
    def test_endpoint_derivation(self):
        self.assertEqual(model_endpoint("https://h.example/v1/", "chat"),
                         "https://h.example/v1/chat/completions")
        self.assertEqual(model_endpoint("https://h.example", "responses"),
                         "https://h.example/responses")
        self.assertEqual(model_endpoint("https://h.example/v1/chat/completions", "responses"),
                         "https://h.example/v1/chat/completions")

    def test_unsafe_base_urls(self):
        for base in ("https://u:p@h.example/v1", "https://h.example/v1?x=1", "https://h.example/v1#f",
                     "http:///v1"):
            with self.subTest(base=base), self.assertRaises(ModelBindingUnavailable):
                model_endpoint(base, "chat")


class _ModelServer:
    """回环上的 OpenAI 兼容端点替身：记录每个请求，按脚本依序应答。"""

    def __init__(self):
        self.requests: list[dict] = []
        self.replies: collections.deque = collections.deque()
        server = self

        class Handler(http.server.BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def do_POST(self):
                length = int(self.headers.get("Content-Length") or 0)
                server.requests.append({"path": self.path, "authorization": self.headers.get("Authorization"),
                                        "body": self.rfile.read(length)})
                if server.replies:
                    status, body, headers = server.replies.popleft()
                else:
                    status, body, headers = 200, b'{"usage":{"total_tokens":0}}', {}
                if isinstance(body, (dict, list)):
                    body = json.dumps(body).encode()
                self.send_response(status)
                for name, value in headers.items():
                    self.send_header(name, value)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)

            def log_message(self, *args):
                pass

        self._server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        threading.Thread(target=self._server.serve_forever, kwargs={"poll_interval": 0.05},
                         daemon=True).start()

    @property
    def base_url(self) -> str:
        return f"http://127.0.0.1:{self._server.server_port}/v1"

    def reply(self, body, status=200, **headers):
        self.replies.append((status, body, headers))

    def sent(self) -> dict:
        return json.loads(self.requests[-1]["body"])

    def close(self) -> None:
        self._server.shutdown()
        self._server.server_close()


def _chat(*turns: _Response) -> dict:
    """把契约假件的 ``_Response`` 编成 chat/completions 应答。"""
    turn = turns[0]
    calls = [{"id": call.id, "type": "function",
              "function": {"name": call.name, "arguments": call.arguments}}
             for call in turn.tool_calls]
    return {"choices": [{"finish_reason": turn.finish_reason, "message": {
        "role": "assistant", "content": turn.content, "tool_calls": calls}}],
        "usage": {"total_tokens": turn.usage.total_tokens}}


class DirectModelAdapterTest(unittest.TestCase):
    def setUp(self):
        self.server = _ModelServer()
        self.addCleanup(self.server.close)
        self.key = ENV["OPENAI_API_KEY"]
        self.environ = {**ENV, "OPENAI_BASE_URL": self.server.base_url}

    def adapter(self, **options) -> DirectModelAdapter:
        adapter = DirectModelAdapter.from_env(environ=self.environ, **options)
        self.addCleanup(adapter.close)
        return adapter

    def test_one_turn_is_exactly_one_tool_call_or_final_text(self):
        self.server.reply(_chat(_Response(tool_calls=(_Call("call_1", "shell", '{"unified_diff":"+x"}'),),
                                        usage=_Usage(120))))
        self.server.reply(_chat(_Response(content="done", usage=_Usage(31))))
        adapter = self.adapter()

        turn = adapter.complete([ModelMessage("system", "s"), ModelMessage("user", "u")], TOOLS)
        self.assertEqual(turn, ModelTurn(
            tool_calls=(ToolCall(name="shell", arguments={"unified_diff": "+x"}),), usage_tokens=120))
        self.assertEqual(adapter.complete([ModelMessage("user", "u")], []),
                         ModelTurn(text="done", usage_tokens=31))

        sent = json.loads(self.server.requests[0]["body"])
        self.assertEqual(sent["model"], "glm-5.1")
        self.assertEqual(sent["messages"], [{"role": "system", "content": "s"},
                                            {"role": "user", "content": "u"}])
        self.assertEqual(sent["tools"], [{"type": "function", "function": {
            "name": "shell", "parameters": {"type": "object"}}}])
        self.assertIs(sent["parallel_tool_calls"], False)
        self.assertNotIn("max_tokens", sent)
        self.assertEqual(self.server.requests[0]["path"], "/v1/chat/completions")
        self.assertEqual(self.server.requests[0]["authorization"], "Bearer " + self.key)

    def test_tool_role_message_carries_its_name_and_the_token_limit_is_sent(self):
        self.server.reply(_chat(_Response(content="ok")))
        self.adapter(max_output_tokens=2048).complete(
            [ModelMessage("tool", "result", tool_name="shell")], [])

        sent = self.server.sent()
        self.assertEqual(sent["messages"], [{"role": "tool", "content": "result", "name": "shell"}])
        self.assertEqual(sent["max_tokens"], 2048)

    def test_responses_wire_api_is_normalized_to_the_same_turn(self):
        self.environ = {**self.environ, "KSADK_MODEL_WIRE_API": "responses"}
        self.server.reply({"output": [{"type": "function_call", "call_id": "call_9",
                                       "name": "shell", "arguments": '{"unified_diff":"+x"}'}],
                           "usage": {"input_tokens": 7, "output_tokens": 5}})
        self.server.reply({"output": [{"type": "message", "content": [
            {"type": "output_text", "text": "done"}]}], "usage": {"total_tokens": 3}})

        self.assertEqual(self.adapter().complete([ModelMessage("user", "u")], TOOLS),
                         ModelTurn(tool_calls=(ToolCall(
                             name="shell", arguments={"unified_diff": "+x"}),), usage_tokens=12))
        self.assertEqual(self.adapter().complete([ModelMessage("user", "u")], []).text, "done")
        self.assertEqual(self.server.requests[0]["path"], "/v1/responses")
        self.assertEqual(json.loads(self.server.requests[0]["body"])["tools"], TOOLS,
                         "the responses wire format keeps the flat tool shape")
        self.assertNotIn("parallel_tool_calls", json.loads(self.server.requests[0]["body"]))

    def test_malformed_turns_are_protocol_errors(self):
        bad = [
            _chat(_Response(tool_calls=(_Call("c", "shell", "not json"),))),
            _chat(_Response(tool_calls=(_Call("c", "shell", "[1, 2]"),))),
            _chat(_Response(tool_calls=(_Call("c", "", "{}"),))),
            _chat(_Response(content=42)),
            {"choices": [{"message": {"role": "assistant", "content": "x"}}],
             "usage": {"total_tokens": -3}},
            {"choices": []},
            {"choices": [{"message": {"role": "assistant", "content": "x"}}]},
            b"not json",
        ]
        for body in bad:
            self.server.reply(body)
        adapter = self.adapter()

        for _ in bad:
            with self.assertRaises(ModelProtocolError):
                adapter.complete([ModelMessage("user", "u")], TOOLS)

    def test_outgoing_context_is_redacted_at_the_egress(self):
        secret, canary = "ghp_0123456789abcdefghijklmn", "CANARY-9f3a2b1c"
        self.server.reply(_chat(_Response(content="ok")))

        self.adapter(canary_samples=(canary,)).complete(
            [ModelMessage("user", f"value {secret} canary {canary}")], [])

        wire = self.server.requests[0]["body"].decode("utf-8")
        self.assertNotIn(secret, wire)
        self.assertNotIn(canary, wire)
        self.assertIn("<redacted:github-token>", wire)

    def test_failures_carry_a_stable_code_and_never_the_key_or_upstream_text(self):
        self.server.reply({"error": "echoed the key " + self.key}, status=500)
        self.server.reply({}, status=302, Location=f"{self.server.base_url}/leak")
        adapter = DirectModelAdapter(self.server.base_url, self.key, "glm-5.1", timeout_s=0.2)
        self.assertIn("HTTP 500", str(self._failure(adapter)))
        self.assertIn("HTTP 302", str(self._failure(adapter)))
        self.assertEqual([request["path"] for request in self.server.requests],
                         ["/v1/chat/completions"] * 2, "a redirect is never followed")

    def _failure(self, adapter) -> ModelGatewayUnavailable:
        with self.assertRaises(ModelGatewayUnavailable) as caught:
            adapter.complete([ModelMessage("user", "u")], TOOLS)
        text = str(caught.exception)
        self.assertTrue(text.startswith("model gateway call failed: "), text)
        self.assertNotIn(self.key, text)
        self.assertNotIn("echoed", text)
        self.assertIsNone(caught.exception.__cause__)
        return caught.exception

    def test_a_slow_endpoint_is_bounded_by_the_turn_timeout(self):
        class Delayed(http.server.BaseHTTPRequestHandler):
            def do_POST(self):
                time.sleep(1)
                self.rfile.read(int(self.headers.get("Content-Length") or 0))
                self.send_response(200)
                self.send_header("Content-Length", "2")
                self.end_headers()
                self.wfile.write(b"{}")

            def log_message(self, *args):
                pass

        slow = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Delayed)
        threading.Thread(target=slow.serve_forever, kwargs={"poll_interval": 0.05},
                         daemon=True).start()
        self.addCleanup(slow.server_close)
        self.addCleanup(slow.shutdown)
        adapter = DirectModelAdapter(f"http://127.0.0.1:{slow.server_port}/v1", self.key,
                                     "glm-5.1", timeout_s=0.2)

        with self.assertRaises(ModelGatewayUnavailable) as caught:
            adapter.complete([ModelMessage("user", "u")], [])

        self.assertIn("TimeoutError", str(caught.exception))

    def test_provider_options_are_merged_without_overriding_the_turn(self):
        self.server.reply(_chat(_Response(content="ok")))

        with self.assertRaises(ValueError):
            DirectModelAdapter(self.server.base_url, self.key, "m",
                               extra_body={"model": "other", "thinking": {"type": "disabled"}})
        with self.assertRaises(ValueError):
            DirectModelAdapter(self.server.base_url, self.key, "m", extra_body=["thinking"])
        environ = {**self.environ, "SHIPMATE_MODEL_EXTRA_BODY": '{"thinking": {"type": "disabled"}}'}
        adapter = DirectModelAdapter.from_env(environ=environ, timeout_s=5)
        self.addCleanup(adapter.close)

        adapter.complete([ModelMessage("user", "u")], [])

        sent = self.server.sent()
        self.assertEqual(sent["thinking"], {"type": "disabled"})
        self.assertEqual((sent["model"], sent["messages"]), ("glm-5.1", [{"role": "user", "content": "u"}]))
        with self.assertRaises(ModelBindingUnavailable) as caught:
            DirectModelAdapter.from_env(environ={**self.environ, "SHIPMATE_MODEL_EXTRA_BODY": "[1]"})
        self.assertIn("SHIPMATE_MODEL_EXTRA_BODY", str(caught.exception))

    def test_binding_refuses_unsafe_endpoints_and_names_missing_variables(self):
        for base in ("http://models.example.invalid/v1", "https://u:p@models.example.invalid/v1",
                     "ftp://models.example.invalid/v1"):
            with self.subTest(base=base), self.assertRaises(ModelBindingUnavailable):
                DirectModelAdapter.from_env(environ={**self.environ, "OPENAI_BASE_URL": base})
        for name in ENV:
            environ = {key: value for key, value in self.environ.items() if key != name}
            with self.subTest(missing=name), self.assertRaises(ModelBindingUnavailable) as caught:
                DirectModelAdapter.from_env(environ=environ)
            self.assertIn(name, str(caught.exception))
        with self.assertRaises(ModelBindingUnavailable) as caught:
            DirectModelAdapter.from_env(environ={**self.environ, "KSADK_MODEL_WIRE_API": "grpc"})
        self.assertIn("KSADK_MODEL_WIRE_API", str(caught.exception))
        for options in ({"timeout_s": 0}, {"max_output_tokens": -1}, {"wire_api": "grpc"}):
            with self.subTest(options=options), self.assertRaises(ValueError):
                DirectModelAdapter(self.server.base_url, self.key, "m", **options)
        with self.assertRaises(ValueError):
            DirectModelAdapter(self.server.base_url, "", "m")


class ModelBackendSelectorTest(unittest.TestCase):
    def setUp(self):
        _RecordingGateway.instances.clear()
        patcher = mock.patch.dict(sys.modules, _stub_model_gateway())
        patcher.start()
        self.addCleanup(patcher.stop)
        self.server = _ModelServer()
        self.addCleanup(self.server.close)

    def test_each_backend_selects_exactly_one_adapter(self):
        environ = {**ENV, "OPENAI_BASE_URL": self.server.base_url,
                   "SHIPMATE_MODEL_BACKEND": "direct"}
        direct = model_client_from_env(environ=environ, timeout_s=5)
        self.addCleanup(direct.close)
        self.assertIsInstance(direct, DirectModelAdapter)

        environ = {**ENV, "SHIPMATE_MODEL_BACKEND": "ksadk"}
        ksadk = model_client_from_env(environ=environ, timeout_s=5)
        self.addCleanup(ksadk.close)
        self.assertIsInstance(ksadk, KsadkModelAdapter)
        self.assertEqual(len(_RecordingGateway.instances), 1, "direct never loads the ksadk gateway")

    def test_an_unknown_or_missing_backend_is_refused(self):
        for value in ("", " Direct ", "auto", "openai"):
            with self.subTest(value=value), self.assertRaises(ModelBindingUnavailable) as caught:
                model_client_from_env(environ={**ENV, "SHIPMATE_MODEL_BACKEND": value})
            self.assertIn("SHIPMATE_MODEL_BACKEND", str(caught.exception))


if __name__ == "__main__":
    unittest.main()
