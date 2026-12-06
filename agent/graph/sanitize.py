"""上下文 / Trace 统一脱敏入口（复用 ``agent/adapters/redact.Redactor``）。

编排进程持有模型 API Key 与 Broker mTLS/session_token，但认证材料绝不进入
模型上下文、Trace 或 human-todo（SEC04–SEC07 零命中判据）。
"""

from __future__ import annotations

import json

from agent.adapters.redact import Redactor


_REDACTOR = Redactor()


def register_canaries(*samples: str) -> None:
    """登记 Canary 样本（``make verify-sec`` 注入样本零命中判定）：对模型上下文、
    Trace 与 human-todo 同时生效；绑定层在装配时调用一次，幂等。"""
    global _REDACTOR
    _REDACTOR = Redactor(tuple(dict.fromkeys((*_REDACTOR.canary_samples, *samples))))


def sanitize(value):
    """递归打码所有字符串后返回同构结构（同一输入 → 同一输出）。"""
    return _REDACTOR.scrub_value(value)


def scan_hits(value) -> list[str]:
    """对结构化值做确定性 JSON 序列化后扫描敏感形态，返回命中清单（空表 = 0 命中）。"""
    return _REDACTOR.scan_hits(_dumps(value))


def _dumps(value) -> str:
    if isinstance(value, (dict, list)):
        return json.dumps(value, sort_keys=True, ensure_ascii=False)
    return str(value)


__all__ = ["register_canaries", "sanitize", "scan_hits"]
