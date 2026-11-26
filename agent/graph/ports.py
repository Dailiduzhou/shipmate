"""运行时端口容器：所有外部能力经 ``agent/adapters/ports.py`` 的 Protocol 注入。

端口面：ModelClient（模型）、SandboxProvider（远程无凭据沙箱）、BuildExecutor
（独立无特权构建）、BrokerClient（四动作白名单）、TraceSink（脱敏事件出口）。
测试注入确定性假件；生产由平台绑定层注入 KSADK 实现。
"""

from __future__ import annotations

from dataclasses import dataclass

from agent.adapters.ports import (
    BrokerClient,
    BuildExecutor,
    ModelClient,
    SandboxProvider,
    TraceSink,
)


@dataclass(frozen=True)
class Ports:
    model: ModelClient
    sandbox: SandboxProvider
    builder: BuildExecutor
    broker: BrokerClient
    trace: TraceSink


__all__ = ["Ports"]
