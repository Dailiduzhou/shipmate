"""编排节点（纯 Python，仅标准库；LangGraph 拓扑 B 的可测试骨架）。

节点流转（agent/AGENTS.md §三.2 映射）：

    analyze（fetch_and_analyze） → propose（implement_changes） →
    sandbox_build（verify_in_build_executor） → proposal_submit（submit_proposal） →
    ci_read（ci_self_heal）→ 成功 finalize / 预算内回 propose / 止损升级。

铁律：本模块零外部进程创建、零动态求值/动态加载目标仓代码；模型仅暴露
``shell`` 与 ``broker_call`` 两个固定工具；上下文与 Trace 经 Redactor 脱敏。
"""

from __future__ import annotations

from typing import Callable

from agent.adapters.ports import (
    ModelMessage,
    PolicyProtectedPath,
)
from agent.analyzer import analyze_files, render
from agent.graph.human_todo import escalate
from agent.graph.sanitize import sanitize
from agent.graph.state import (
    ANALYSIS_FAILED,
    BUDGET_EXHAUSTED,
    CI_INVALID,
    CI_PENDING,
    PLATFORM_UNAVAILABLE,
    PROPOSAL_ABORTED,
    PROTECTED_PATH,
    SUCCESS,
    TOOL_VIOLATION,
    WORKFLOW_PERMISSION,
    BudgetConfig,
    State,
)


PHASE_ANALYZE = "analyze"
PHASE_PROPOSE = "propose"
PHASE_SANDBOX_BUILD = "sandbox_build"
PHASE_PROPOSAL_SUBMIT = "proposal_submit"
PHASE_CI_READ = "ci_read"

# repo.read 的候选文件：Broker 不提供目录列举，请求的每个路径都必须是会话基准树里存在的
# 普通文件，所以逐个请求并跳过不存在的路径。取值为分析器识别语言栈、框架、构建命令、
# 容器资产与 ENV 模板所依赖的根目录文件。
READ_PATHS = (
    "go.mod", "package.json", "requirements.txt", "pyproject.toml", "Pipfile", "setup.py",
    "pom.xml", "build.gradle", "build.gradle.kts", "settings.gradle", "settings.gradle.kts",
    "Cargo.toml", "main.go", "manage.py", "server.js", "app.py",
    "Dockerfile", ".dockerignore", ".env.example",
    "compose.yaml", "compose.yml", "compose.dev.yaml",
    "docker-compose.yml", "docker-compose.yaml",
)
BUILD_PRESET = "go-http"       # 固定构建预设（服务端登记，拒绝模型参数覆盖）
BUILD_TIMEOUT_S = 15 * 60


# 固定双工具面（与 agent/AGENTS.md §二.2 一致；模型上下文不可见任何认证头）
FIXED_TOOLS: list[dict] = [
    {
        "type": "function",
        "name": "shell",
        "description": "在远程无凭据 KCI 工作区沙箱执行命令与读写相对路径文件",
        "parameters": {
            "type": "object",
            "properties": {
                "unified_diff": {"type": "string", "description": "相对 base_sha 的纯文本 Unified Diff"},
            },
            "required": ["unified_diff"],
        },
    },
    {
        "type": "function",
        "name": "broker_call",
        "description": "调用 devops-broker 四动作白名单（repo.read/sandbox.build/proposal.submit/ci.read）",
        "parameters": {
            "type": "object",
            "properties": {"action": {"type": "string"}},
            "required": ["action"],
        },
    },
]


def _context_text(state: State) -> str:
    parts = ["# 静态分析（确定性输出，仅键名与结构）", str(state.context.get("analysis", ""))]
    diagnostics = state.context.get("ci_diagnostics", [])
    if diagnostics:
        parts.append("# CI 诊断（已脱敏）")
        parts.extend(str(item) for item in diagnostics)
    return "\n".join(parts)


def node_analyze(state: State, ports, config: BudgetConfig) -> State:
    """fetch_and_analyze：repo.read 内存映射 → 确定性静态分析。"""
    files = {}
    for path in READ_PATHS:
        # Broker 对「基准树里没有该文件」与读取失败返回同一个错误码，只能逐个请求后跳过。
        try:
            files.update(ports.broker.repo_read([path]))
        except Exception:
            continue
    if not files:
        return escalate(state, PLATFORM_UNAVAILABLE,
                        detail="repo.read 未读到任何候选文件，Fail-Closed 终止")
    try:
        state.analysis = analyze_files(files)
    except Exception as exc:
        return escalate(state, ANALYSIS_FAILED,
                        detail=f"确定性静态分析失败（输入越界/非 UTF-8）：{exc}")
    state.context["analysis"] = render(state.analysis)
    state.context["repo_files_count"] = len(files)
    state.append_trace({
        "node": "analyze",
        "files": len(files),
        "language_stack": state.analysis["language_stack"],
        "framework": state.analysis["framework"],
        "contract_gaps": state.analysis["contract_gaps"],
        "required_env_keys": state.analysis["required_env_keys"],
    })
    state.phase = PHASE_PROPOSE
    return state


def node_propose(state: State, ports, config: BudgetConfig) -> State:
    """implement_changes：模型产出 Unified Diff，写入沙箱并冻结不可变快照。"""
    skills = ", ".join(str(name) for name in state.context.get("skills", ())) or "无"
    messages = [
        ModelMessage("system",
                     "你是同舟容器化交付 Agent。仅调用固定工具 shell / broker_call；"
                     "一回合只发起一个工具调用：需要新增或修改多个文件时，把全部改动合并为"
                     "一个 unified_diff，放在同一次 shell 调用的 unified_diff 参数里；"
                     f"只读 Skill 规程：{skills}"),
        ModelMessage("user", _context_text(state)),
    ]
    turn = ports.model.complete(messages, FIXED_TOOLS)
    state.tokens_used += turn.usage_tokens
    if turn.tool_call is None:
        return escalate(state, PROPOSAL_ABORTED, detail="模型未产出可执行提案（text-only）")
    if turn.tool_call.name != "shell":
        return escalate(state, TOOL_VIOLATION,
                        detail=f"模型调用固定工具面之外的工具：{turn.tool_call.name!r}")
    diff = turn.tool_call.arguments.get("unified_diff")
    if not isinstance(diff, str) or not diff.strip():
        return escalate(state, PROPOSAL_ABORTED, detail="shell 工具未返回 unified_diff")
    state.proposed_diff = diff
    ports.sandbox.write_file("proposal.diff", diff)
    state.snapshot_id = ports.sandbox.export_snapshot()
    state.append_trace({
        "node": "propose",
        "diff_bytes": len(diff.encode("utf-8")),
        "snapshot_id": state.snapshot_id,
        "tokens_used": state.tokens_used,
    })
    state.phase = PHASE_SANDBOX_BUILD
    return state


def node_sandbox_build(state: State, ports, config: BudgetConfig) -> State:
    """verify_in_build_executor：消费不可变 snapshot_id 的独立无特权构建。"""
    state.builds_used += 1
    outcome = ports.builder.build(state.snapshot_id, BUILD_PRESET, BUILD_TIMEOUT_S)
    state.build_results.append({
        "ok": outcome.ok,
        "error_kind": outcome.error_kind,
        "summary": sanitize(outcome.summary),
    })
    state.append_trace({
        "node": "sandbox_build",
        "build_index": state.builds_used,
        "ok": outcome.ok,
        "error_kind": outcome.error_kind,
        "summary": outcome.summary,
    })
    if outcome.ok:
        state.phase = PHASE_PROPOSAL_SUBMIT
        return state
    if outcome.error_kind == "workflow_permission":
        return escalate(state, WORKFLOW_PERMISSION,
                        detail="GitHub Workflow 权限报错：停止自修，由人工在受保护路径调整")
    if outcome.error_kind == "platform_unavailable":
        return escalate(state, PLATFORM_UNAVAILABLE, detail="构建底座不可达，Fail-Closed 终止")
    if state.builds_used >= config.max_builds:
        return escalate(state, BUDGET_EXHAUSTED,
                        detail=f"sandbox.build 次数达上限 {config.max_builds}")
    state.phase = PHASE_PROPOSE
    return state


def node_proposal_submit(state: State, ports, config: BudgetConfig) -> State:
    """submit_proposal：Broker 前置拦截（受保护路径/迁移破坏/补丁形态）错误透传。"""
    try:
        result = ports.broker.proposal_submit(
            base_sha=state.base_sha,
            expected_head_sha=state.expected_head_sha,
            title=state.title,
            diff=state.proposed_diff,
        )
    except PolicyProtectedPath as exc:
        return escalate(
            state, PROTECTED_PATH,
            detail=f"{exc}；受保护路径修改建议仅写入 docs/proposals/*.md",
            protected_paths=list(exc.protected_paths),
        )
    except Exception as exc:
        return escalate(state, PLATFORM_UNAVAILABLE,
                        detail=f"proposal.submit 失败，Fail-Closed 终止：{exc}")
    state.proposal = result
    state.append_trace({
        "node": "proposal_submit",
        "pr_number": result.pr_number,
        "head_sha": result.head_sha,
    })
    state.phase = PHASE_CI_READ
    return state


def node_ci_read(state: State, ports, config: BudgetConfig) -> State:
    """ci_self_heal：读受管 PR 最新 head_sha 的 CI；失败在预算内回到 propose。"""
    try:
        ci = ports.broker.ci_read()
    except Exception as exc:
        return escalate(state, PLATFORM_UNAVAILABLE,
                        detail=f"ci.read 失败，Fail-Closed 终止：{exc}")
    if ci.state not in ("success", "failure", "pending"):
        return escalate(state, CI_INVALID, detail=f"ci.read 返回未知状态：{ci.state!r}")
    state.ci_results.append({
        "state": ci.state,
        "head_sha": ci.head_sha,
        "workflow_permission_error": ci.workflow_permission_error,
    })
    state.append_trace({
        "node": "ci_read",
        "state": ci.state,
        "head_sha": ci.head_sha,
        "workflow_permission_error": ci.workflow_permission_error,
        "rounds_used": state.rounds_used,
    })
    if ci.state == "success":
        return escalate(state, SUCCESS, detail="提案通过 CI，无人工介入")
    if ci.state == "pending":
        return escalate(state, CI_PENDING,
                        detail="CI pending：等待 notifier 验签后经同 session_id ksadk_resume 续跑")
    if ci.workflow_permission_error:
        return escalate(state, WORKFLOW_PERMISSION,
                        detail="GitHub Workflow 权限报错：停止自修，由人工在受保护路径调整")
    state.context.setdefault("ci_diagnostics", []).append(sanitize(ci.diagnostics))
    if state.rounds_used >= config.max_rounds:
        return escalate(state, BUDGET_EXHAUSTED,
                        detail=f"CI 自修轮数达上限 {config.max_rounds}")
    state.rounds_used += 1
    state.phase = PHASE_PROPOSE
    return state


NODES: dict[str, Callable[[State, object, BudgetConfig], State]] = {
    PHASE_ANALYZE: node_analyze,
    PHASE_PROPOSE: node_propose,
    PHASE_SANDBOX_BUILD: node_sandbox_build,
    PHASE_PROPOSAL_SUBMIT: node_proposal_submit,
    PHASE_CI_READ: node_ci_read,
}


__all__ = [
    "PHASE_ANALYZE", "PHASE_PROPOSE", "PHASE_SANDBOX_BUILD",
    "PHASE_PROPOSAL_SUBMIT", "PHASE_CI_READ", "READ_PATHS",
    "BUILD_PRESET", "BUILD_TIMEOUT_S", "FIXED_TOOLS", "NODES",
]
