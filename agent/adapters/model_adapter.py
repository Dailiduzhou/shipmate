"""``ModelClient`` → KSADK 模型网关绑定。

绑定 ``ksadk.model_gateway`` 这一公开传输边界（对齐 ``ksadk==0.8.9``）：``ModelGatewayClient``、
``ResolvedModel``、``NetworkPolicy`` 与 ``CredentialResolver``。平台注入的变量沿用官方 ``.env``
契约：``OPENAI_API_KEY`` / ``OPENAI_BASE_URL`` / ``OPENAI_MODEL_NAME`` 与可选的
``KSADK_MODEL_WIRE_API``（``chat`` | ``responses``）。

模型 API Key 只存在于本适配器与网关的会话级凭据表：不写入进程环境，不进入请求以外的
任何位置、异常文本或 Trace。发往模型的上下文在出口再打码一次凭据形态与已登记 Canary。
``ksadk`` 只在 :meth:`KsadkModelAdapter.from_env` 内导入：离线测试注入网关假件。
"""

from __future__ import annotations

import asyncio
import concurrent.futures
import json
import os
import re
import threading
from typing import Any, Mapping, Sequence
from urllib.parse import urlsplit

from agent.adapters.ports import ModelMessage, ModelTurn, ToolCall
from agent.adapters.redact import Redactor

WIRE_APIS = ("chat", "responses")
_ENV_API_KEY = "OPENAI_API_KEY"
_ENV_BASE_URL = "OPENAI_BASE_URL"
_ENV_MODEL = "OPENAI_MODEL_NAME"
_ENV_WIRE_API = "KSADK_MODEL_WIRE_API"
_CREDENTIAL_REF = "env://OPENAI_API_KEY"
_PROVIDER = "openai-compatible"
_BRIDGE_GRACE_S = 5.0
_ERROR_CODE_RE = re.compile(r"[A-Z0-9_]{1,64}\Z")


class ModelBindingError(RuntimeError):
    """模型绑定失败（Fail-Closed）；文本只含稳定错误标识，不含上游响应正文。"""


class ModelBindingUnavailable(ModelBindingError):
    """绑定无法建立（``ksadk`` 未安装或平台变量缺失）。"""


class ModelGatewayUnavailable(ModelBindingError):
    """模型网关调用失败（传输、超时或上游拒绝）。"""


class ModelProtocolError(ModelBindingError):
    """网关响应不符合单回合契约（恰好一个工具调用或最终文本）。"""


def model_endpoint(base_url: str, wire_api: str) -> str:
    """``OPENAI_BASE_URL`` → 完整端点（与 ksadk 模型网关的端点推导一致）。"""
    base = base_url.strip().rstrip("/")
    parsed = urlsplit(base)
    if (parsed.scheme not in ("http", "https") or not parsed.hostname
            or parsed.username is not None or parsed.password is not None
            or parsed.query or parsed.fragment):
        raise ModelBindingUnavailable(
            f"{_ENV_BASE_URL} must be an http(s) URL without userinfo, query or fragment")
    if base.endswith(("/chat/completions", "/responses")):
        return base
    return base + ("/responses" if wire_api == "responses" else "/chat/completions")


def _failure_text(exc: BaseException) -> str:
    code = getattr(exc, "code", None)
    suffix = f" {code}" if isinstance(code, str) and _ERROR_CODE_RE.fullmatch(code) else ""
    return f"model gateway call failed: {type(exc).__name__}{suffix}"


def _usage_tokens(usage: Any) -> int:
    if usage is None:
        return 0
    total = getattr(usage, "total_tokens", None)
    if total is None:
        total = getattr(usage, "input_tokens", 0) + getattr(usage, "output_tokens", 0)
    if not isinstance(total, int) or isinstance(total, bool) or total < 0:
        raise ModelProtocolError("usage tokens must be a non-negative integer")
    return total


def _turn(response: Any) -> ModelTurn:
    calls = list(getattr(response, "tool_calls", None) or [])
    tokens = _usage_tokens(getattr(response, "usage", None))
    if len(calls) > 1:
        raise ModelProtocolError("model returned multiple tool calls in one turn")
    if calls:
        name = getattr(calls[0], "name", None)
        raw = getattr(calls[0], "arguments", None)
        if not isinstance(name, str) or not name:
            raise ModelProtocolError("tool call has no name")
        try:
            arguments = json.loads(raw) if raw else {}
        except (TypeError, ValueError):
            raise ModelProtocolError("model emitted invalid JSON tool arguments") from None
        if not isinstance(arguments, dict):
            raise ModelProtocolError("model emitted non-object tool arguments")
        return ModelTurn(tool_call=ToolCall(name=name, arguments=arguments), usage_tokens=tokens)
    text = getattr(response, "content", None)
    if text is not None and not isinstance(text, str):
        raise ModelProtocolError("model content must be text")
    return ModelTurn(text=text if text and text.strip() else None, usage_tokens=tokens)


class _GatewayLoop:
    """适配器私有的事件循环线程：网关协程始终在同一循环上执行（连接池可跨回合复用），
    调用方线程是否已有事件循环与之无关。"""

    def __init__(self) -> None:
        self._loop = asyncio.new_event_loop()
        self._thread = threading.Thread(target=self._loop.run_forever,
                                       name="ksadk-model-gateway", daemon=True)
        self._thread.start()

    def run(self, coroutine, *, timeout_s: float, label: str) -> Any:
        future = asyncio.run_coroutine_threadsafe(coroutine, self._loop)
        try:
            return future.result(timeout=timeout_s)
        except concurrent.futures.TimeoutError:
            future.cancel()
            raise ModelGatewayUnavailable(f"model gateway {label} timed out after {timeout_s:.0f}s") from None
        except asyncio.CancelledError:
            raise ModelGatewayUnavailable(f"model gateway {label} was canceled") from None

    def close(self, closer) -> None:
        if closer is not None:
            asyncio.run_coroutine_threadsafe(closer(), self._loop).result(timeout=_BRIDGE_GRACE_S)
        self._loop.call_soon_threadsafe(self._loop.stop)
        self._thread.join(timeout=_BRIDGE_GRACE_S)
        self._loop.close()


class KsadkModelAdapter:
    """``ModelClient`` 绑定：一回合一次网关调用，返回恰好一个工具调用或最终文本。"""

    def __init__(self, gateway: Any, model: Any, *, network_policy: Any,
                 timeout_s: float = 120.0, max_output_tokens: int | None = None,
                 canary_samples: tuple[str, ...] = ()) -> None:
        if not isinstance(timeout_s, (int, float)) or timeout_s <= 0:
            raise ValueError("timeout_s must be positive")
        if max_output_tokens is not None and (not isinstance(max_output_tokens, int)
                                              or max_output_tokens <= 0):
            raise ValueError("max_output_tokens must be a positive integer")
        self._gateway = gateway
        self._model = model
        self._policy = network_policy
        self._timeout_s = float(timeout_s)
        self._max_output_tokens = max_output_tokens
        self._redactor = Redactor(canary_samples)
        self._loop = _GatewayLoop()

    @classmethod
    def from_env(cls, *, environ: Mapping[str, str] | None = None,
                 allow_private_network: bool = False, **options: Any) -> "KsadkModelAdapter":
        """按平台注入的 ``.env`` 契约装配；任一变量缺失即拒绝，不猜默认值。"""
        env = os.environ if environ is None else environ
        try:
            from ksadk import model_gateway as gateway_module
        except ImportError as exc:
            raise ModelBindingUnavailable(
                f"ksadk model gateway is not importable ({exc}); install ksadk==0.8.9") from None
        values = {name: env.get(name, "").strip()
                  for name in (_ENV_API_KEY, _ENV_BASE_URL, _ENV_MODEL)}
        missing = [name for name, value in values.items() if not value]
        if missing:
            raise ModelBindingUnavailable("model binding requires " + ", ".join(missing))
        wire_api = env.get(_ENV_WIRE_API, "chat").strip().lower() or "chat"
        if wire_api not in WIRE_APIS:
            raise ModelBindingUnavailable(
                f"{_ENV_WIRE_API} must be one of: {', '.join(WIRE_APIS)}")
        endpoint = model_endpoint(values[_ENV_BASE_URL], wire_api)
        resolver = gateway_module.CredentialResolver()
        resolver.put_session(_ENV_API_KEY, values[_ENV_API_KEY])
        client = gateway_module.ModelGatewayClient(credential_resolver=resolver)
        policy = gateway_module.NetworkPolicy(
            mode="restricted", allowed_hosts=[urlsplit(endpoint).hostname],
            allow_private_network=allow_private_network)
        model = gateway_module.ResolvedModel(
            provider=_PROVIDER, model=values[_ENV_MODEL], endpoint_url=endpoint,
            credential_ref=_CREDENTIAL_REF, parameters=gateway_module.ModelParameters(),
            wire_api=wire_api)
        return cls(client, model, network_policy=policy, **options)

    def complete(self, messages: Sequence[ModelMessage],
                 tools: Sequence[dict[str, Any]]) -> ModelTurn:
        wire: list[dict[str, Any]] = []
        for message in messages:
            item = {"role": message.role, "content": message.content}
            if message.tool_name:
                item["name"] = message.tool_name
            wire.append(item)
        kwargs = {
            "messages": self._redactor.scrub_value(wire),
            "network_policy": self._policy,
            "timeout_seconds": self._timeout_s,
            "max_attempts": 1,
            "backoff_seconds": 0.0,
            "tools": [dict(tool) for tool in tools],
            "parallel_tool_calls": False,
            "max_output_tokens": self._max_output_tokens,
        }
        gateway, model = self._gateway, self._model

        async def call() -> Any:
            return await gateway.complete(model, **kwargs)

        try:
            response = self._loop.run(call(), timeout_s=self._timeout_s + _BRIDGE_GRACE_S,
                                      label="call")
        except ModelBindingError:
            raise
        except Exception as exc:
            raise ModelGatewayUnavailable(_failure_text(exc)) from None
        return _turn(response)

    def close(self) -> None:
        closer = getattr(self._gateway, "aclose", None)
        self._loop.close(closer)


__all__ = [
    "WIRE_APIS", "ModelBindingError", "ModelBindingUnavailable",
    "ModelGatewayUnavailable", "ModelProtocolError", "KsadkModelAdapter", "model_endpoint",
]
