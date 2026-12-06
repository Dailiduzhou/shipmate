"""agent.adapters.model_adapter 单元测试：单回合契约、出口脱敏、零上游正文泄露与
``.env`` 装配形状。网关假件只替代 ``ksadk.model_gateway`` 的 ``complete`` 协程；
``from_env`` 的装配形状用注入 ``sys.modules`` 的桩模块断言。
"""

from __future__ import annotations

import asyncio
import json
import os
import sys
import types
import unittest
from dataclasses import dataclass, field
from unittest import mock

from agent.adapters import model_adapter
from agent.adapters.model_adapter import (
    ModelBindingUnavailable,
    ModelGatewayUnavailable,
    ModelProtocolError,
    KsadkModelAdapter,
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
            tool_call=ToolCall(name="shell", arguments={"unified_diff": "+x"}),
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

    def test_malformed_turns_are_protocol_errors(self):
        bad = [
            _Response(tool_calls=(_Call("c", "shell", "not json"),)),
            _Response(tool_calls=(_Call("c", "shell", "[1, 2]"),)),
            _Response(tool_calls=(_Call("c", "", "{}"),)),
            _Response(tool_calls=(_Call("c", "shell", "{}"), _Call("d", "shell", "{}"))),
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


if __name__ == "__main__":
    unittest.main()
