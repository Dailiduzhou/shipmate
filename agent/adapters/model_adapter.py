"""``ModelClient`` → 模型端点绑定：``direct``（标准库 HTTP 直连）与 ``ksadk``（模型网关）。

``KsadkModelAdapter`` 绑定 ``ksadk.model_gateway`` 这一公开传输边界（对齐 ``ksadk==0.8.9``）：
``ModelGatewayClient``、``ResolvedModel``、``NetworkPolicy`` 与 ``CredentialResolver``。
``DirectModelAdapter`` 用标准库 HTTP 直连 OpenAI 兼容端点（``chat`` 或 ``responses`` 线协议）。
两者由 ``model_client_from_env`` 按 ``SHIPMATE_MODEL_BACKEND`` 二选一，共用平台注入的 ``.env``
契约：``OPENAI_API_KEY`` / ``OPENAI_BASE_URL`` / ``OPENAI_MODEL_NAME`` 与可选的
``KSADK_MODEL_WIRE_API``（``chat`` | ``responses``）。

模型 API Key 只存在于适配器与网关的会话级凭据表：不写入进程环境，不进入请求以外的
任何位置、异常文本或 Trace。发往模型的上下文在出口再打码一次凭据形态与已登记 Canary。
``ksadk`` 只在 :meth:`KsadkModelAdapter.from_env` 内导入：离线测试注入网关假件。
"""

from __future__ import annotations

import asyncio
import concurrent.futures
import http.client
import json
import os
import re
import threading
import urllib.error
import urllib.request
from dataclasses import dataclass
from typing import Any, Mapping, Sequence
from urllib.parse import urlsplit

from agent.adapters.ports import ModelClient, ModelMessage, ModelTurn, ToolCall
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
    if calls:
        decoded = []
        for call in calls:
            name = getattr(call, "name", None)
            raw = getattr(call, "arguments", None)
            if not isinstance(name, str) or not name:
                raise ModelProtocolError("tool call has no name")
            try:
                arguments = json.loads(raw) if raw else {}
            except (TypeError, ValueError):
                raise ModelProtocolError("model emitted invalid JSON tool arguments") from None
            if not isinstance(arguments, dict):
                raise ModelProtocolError("model emitted non-object tool arguments")
            decoded.append(ToolCall(name=name, arguments=arguments))
        return ModelTurn(tool_calls=tuple(decoded), usage_tokens=tokens)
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


@dataclass(frozen=True)
class _DirectUsage:
    total_tokens: int


@dataclass(frozen=True)
class _DirectCall:
    id: str
    name: str
    arguments: str


@dataclass(frozen=True)
class _DirectResponse:
    content: str | None
    tool_calls: tuple
    usage: _DirectUsage


_MAX_MODEL_REPLY = 16 << 20


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    """重定向一律不跟随：跟随会把 ``Authorization`` 头带到另一个源。"""

    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


_DIRECT_OPENER = urllib.request.build_opener(_NoRedirect)
_LOOPBACK_HOSTS = frozenset({"127.0.0.1", "localhost", "::1"})


class DirectModelAdapter:
    """``ModelClient`` 直连绑定：标准库 HTTP 调用 OpenAI 兼容端点，不经 ``ksadk``。

    与 ``KsadkModelAdapter`` 同一契约（一回合恰好一个工具调用或最终文本、出口脱敏、
    失败只报稳定错误码）。API Key 只出现在请求的 ``Authorization`` 头；明文 ``http``
    只允许回环主机。
    """

    def __init__(self, endpoint: str, api_key: str, model: str, *, wire_api: str = "chat",
                 timeout_s: float = 120.0, max_output_tokens: int | None = None,
                 canary_samples: tuple[str, ...] = (),
                 extra_body: Mapping[str, Any] | None = None) -> None:
        if not isinstance(api_key, str) or not api_key:
            raise ValueError("a model API key is required")
        if extra_body is None:
            extra_body = {}
        if not isinstance(extra_body, Mapping) or set(extra_body) & {
                "model", "messages", "tools", "max_tokens", "stream"}:
            raise ValueError("extra_body must hold provider options only")
        if not isinstance(model, str) or not model:
            raise ValueError("a model name is required")
        if wire_api not in WIRE_APIS:
            raise ValueError(f"wire_api must be one of: {', '.join(WIRE_APIS)}")
        if not isinstance(timeout_s, (int, float)) or timeout_s <= 0:
            raise ValueError("timeout_s must be positive")
        if max_output_tokens is not None and (not isinstance(max_output_tokens, int)
                                              or max_output_tokens <= 0):
            raise ValueError("max_output_tokens must be a positive integer")
        self._endpoint = model_endpoint(endpoint, wire_api)
        if urlsplit(self._endpoint).scheme == "http" and (
                urlsplit(self._endpoint).hostname not in _LOOPBACK_HOSTS):
            raise ModelBindingUnavailable(
                "plain http model endpoints are allowed on loopback hosts only")
        self._wire_api = wire_api
        self._model = model
        self._api_key = api_key
        self._timeout_s = float(timeout_s)
        self._max_output_tokens = max_output_tokens
        self._redactor = Redactor(canary_samples)
        self._extra_body = dict(extra_body)

    @classmethod
    def from_env(cls, *, environ: Mapping[str, str] | None = None,
                 **options: Any) -> "DirectModelAdapter":
        values_env = os.environ if environ is None else environ
        values = {name: values_env.get(name, "").strip()
                  for name in (_ENV_API_KEY, _ENV_BASE_URL, _ENV_MODEL)}
        missing = [name for name, value in values.items() if not value]
        if missing:
            raise ModelBindingUnavailable("model binding requires " + ", ".join(missing))
        wire_api = values_env.get(_ENV_WIRE_API, "chat").strip().lower() or "chat"
        if wire_api not in WIRE_APIS:
            raise ModelBindingUnavailable(
                f"{_ENV_WIRE_API} must be one of: {', '.join(WIRE_APIS)}")
        raw = values_env.get(_ENV_EXTRA_BODY, "").strip()
        if raw:
            try:
                extra = json.loads(raw)
            except ValueError:
                extra = None
            if not isinstance(extra, dict):
                raise ModelBindingUnavailable(f"{_ENV_EXTRA_BODY} must be a JSON object")
            options.setdefault("extra_body", extra)
        return cls(values[_ENV_BASE_URL], values[_ENV_API_KEY], values[_ENV_MODEL],
                   wire_api=wire_api, **options)

    def _wire_request(self, messages: Sequence[ModelMessage],
                      tools: Sequence[dict[str, Any]]) -> dict[str, Any]:
        wire: list[dict[str, Any]] = []
        for message in messages:
            item = {"role": message.role, "content": message.content}
            if message.tool_name:
                item["name"] = message.tool_name
            wire.append(item)
        body: dict[str, Any] = {
            **self._extra_body,
            "model": self._model,
            "messages": self._redactor.scrub_value(wire),
        }
        if self._max_output_tokens is not None:
            body["max_tokens"] = self._max_output_tokens
        if tools and self._wire_api == "chat":
            body["parallel_tool_calls"] = False
        if tools:
            # chat/completions 的工具是 {"type": "function", "function": {...}}；
            # responses 的工具保持编排图给出的扁平形状。
            body["tools"] = [
                {"type": "function", "function": {k: v for k, v in tool.items() if k != "type"}}
                if self._wire_api == "chat" else dict(tool)
                for tool in tools]
        return body

    def complete(self, messages: Sequence[ModelMessage],
                 tools: Sequence[dict[str, Any]]) -> ModelTurn:
        body = json.dumps(self._wire_request(messages, tools)).encode("utf-8")
        request = urllib.request.Request(
            self._endpoint, data=body, method="POST", headers={
                "Authorization": "Bearer " + self._api_key,
                "Content-Type": "application/json",
                "Accept": "application/json",
            })
        try:
            with _DIRECT_OPENER.open(request, timeout=self._timeout_s) as reply:
                raw = reply.read(_MAX_MODEL_REPLY + 1)
        except urllib.error.HTTPError as exc:
            status = exc.code
            exc.close()
            raise ModelGatewayUnavailable(
                f"model gateway call failed: HTTP {status}") from None
        except (urllib.error.URLError, OSError, http.client.HTTPException) as exc:
            raise ModelGatewayUnavailable(
                _failure_text(exc) if isinstance(exc, urllib.error.URLError)
                else f"model gateway call failed: {type(exc).__name__}") from None
        if len(raw) > _MAX_MODEL_REPLY:
            raise ModelProtocolError("model response exceeds the reply size limit")
        try:
            payload = json.loads(raw)
        except ValueError:
            raise ModelProtocolError("model response is not JSON") from None
        return _turn(self._decode(payload))

    def _decode(self, payload: Any) -> _DirectResponse:
        def usage_of(source: Any) -> _DirectUsage:
            if not isinstance(source, dict):
                raise ModelProtocolError("model response has no usage object")
            total = source.get("total_tokens")
            if total is None:
                total = source.get("input_tokens", 0) + source.get("output_tokens", 0)
            if not isinstance(total, int) or isinstance(total, bool) or total < 0:
                raise ModelProtocolError("usage tokens must be a non-negative integer")
            return _DirectUsage(total)

        if not isinstance(payload, dict):
            raise ModelProtocolError("model response is not a JSON object")
        if self._wire_api == "chat":
            choices = payload.get("choices")
            if not isinstance(choices, list) or len(choices) != 1 or not isinstance(choices[0], dict):
                raise ModelProtocolError("model response must hold exactly one choice")
            message = choices[0].get("message")
            if not isinstance(message, dict):
                raise ModelProtocolError("model response choice has no message")
            calls = []
            for call in message.get("tool_calls") or []:
                function = call.get("function") if isinstance(call, dict) else None
                if not isinstance(function, dict):
                    raise ModelProtocolError("model tool call has no function")
                calls.append(_DirectCall(str(call.get("id", "")), function.get("name"),
                                         function.get("arguments")))
            content = message.get("content")
            if content is not None and not isinstance(content, str):
                raise ModelProtocolError("model content must be text")
            return _DirectResponse(
                content if content and content.strip() else None,
                tuple(calls), usage_of(payload.get("usage")))
        output = payload.get("output")
        if not isinstance(output, list):
            raise ModelProtocolError("model response has no output array")
        calls, text = [], None
        for item in output:
            if not isinstance(item, dict):
                raise ModelProtocolError("model output item is not an object")
            if item.get("type") == "function_call":
                calls.append(_DirectCall(str(item.get("call_id", "")), item.get("name"),
                                         item.get("arguments")))
            elif item.get("type") == "message":
                for part in item.get("content") or []:
                    if isinstance(part, dict) and part.get("type") == "output_text":
                        text = part.get("text")
                        if not isinstance(text, str):
                            raise ModelProtocolError("model content must be text")
        return _DirectResponse(
            text if text and text.strip() else None,
            tuple(calls), usage_of(payload.get("usage")))

    def close(self) -> None:
        pass


MODEL_BACKENDS = ("direct", "ksadk")
_ENV_MODEL_BACKEND = "SHIPMATE_MODEL_BACKEND"
_ENV_EXTRA_BODY = "SHIPMATE_MODEL_EXTRA_BODY"


def model_client_from_env(*, environ: Mapping[str, str] | None = None,
                          **options: Any) -> "ModelClient":
    """按 ``SHIPMATE_MODEL_BACKEND`` 返回 ``direct`` 或 ``ksadk`` 适配器；取值未知即拒绝。"""
    env = os.environ if environ is None else environ
    backend = env.get(_ENV_MODEL_BACKEND, "").strip()
    if backend == "direct":
        return DirectModelAdapter.from_env(environ=environ, **options)
    if backend == "ksadk":
        return KsadkModelAdapter.from_env(environ=environ, **options)
    raise ModelBindingUnavailable(
        f"{_ENV_MODEL_BACKEND} must be one of: {', '.join(MODEL_BACKENDS)}")


__all__ = [
    "WIRE_APIS", "MODEL_BACKENDS", "ModelBindingError", "ModelBindingUnavailable",
    "ModelGatewayUnavailable", "ModelProtocolError", "KsadkModelAdapter",
    "DirectModelAdapter", "model_client_from_env", "model_endpoint",
]
