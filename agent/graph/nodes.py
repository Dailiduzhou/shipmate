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
    ToolSchemaError,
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
# implement_changes 内「读文件 → 写补丁」的模型调用上限与单次读取的输出上限
MAX_PROPOSE_STEPS = 8
MAX_READ_PATHS = 16
MAX_READ_FILE_CHARS = 16 * 1024
MAX_READ_STEP_CHARS = 64 * 1024
# 模型经 broker_call 可发起的动作；构建、提交与读 CI 由编排图自己推进，不开放给模型
MODEL_BROKER_ACTIONS = ("repo.read",)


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
        "description": "读取基准树的仓库文件（action 固定为 repo.read）；paths 为仓库相对路径，"
                       "省略时读取分析阶段已读到的文件",
        "parameters": {
            "type": "object",
            "properties": {
                "action": {"type": "string", "enum": ["repo.read"]},
                "paths": {"type": "array", "items": {"type": "string"}},
            },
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
    readable = state.context.get("repo_files", [])
    if readable:
        parts.append("# 可读取的仓库文件（用 broker_call 的 repo.read 按路径读取内容）")
        parts.extend(readable)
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
    state.context["repo_files"] = sorted(files)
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


def _read_files_for_model(state: State, ports, arguments: dict) -> str:
    """执行模型发起的一次 repo.read，返回给模型的文本；单文件与单次总量都有上限。"""
    paths = arguments.get("paths", state.context.get("repo_files", [])[:MAX_READ_PATHS])
    if (not isinstance(paths, list) or not paths or len(paths) > MAX_READ_PATHS
            or any(not isinstance(path, str) or not path or len(path.encode("utf-8")) > 4096
                   or path.startswith("/") or ".." in path.split("/") for path in paths)):
        raise ToolSchemaError(f"repo.read 的 paths 必须是不超过 {MAX_READ_PATHS} 条的仓库相对路径")
    parts, remaining = [], MAX_READ_STEP_CHARS
    for path in paths:
        try:
            content = ports.broker.repo_read([path]).get(path)
        except Exception:
            content = None          # 基准树里没有该文件时 Broker 同样以读取失败应答
        if content is None:
            parts.append(f"--- {path}\n（基准树中不存在该文件）")
            continue
        text = content.decode("utf-8", "replace")
        limit = min(MAX_READ_FILE_CHARS, remaining)
        if len(text) > limit:
            text = text[:limit] + "\n…（内容已截断）"
        remaining -= len(text)
        parts.append(f"--- {path}\n{text}")
        if remaining <= 0:
            parts.append("…（本次读取达到上限，其余文件未读取）")
            break
    return "\n\n".join(parts)


def node_propose(state: State, ports, config: BudgetConfig) -> State:
    """implement_changes：模型先按需读取仓库文件，再产出 Unified Diff，写入沙箱并冻结不可变快照。

    每一步模型调用要么给出 shell 补丁（本节点到此为止），要么只发起 repo.read
    （执行后把文件内容回传给模型，继续下一步）。模型调用次数与 Token 都计入预算。
    """
    skills = ", ".join(str(name) for name in state.context.get("skills", ())) or "无"
    messages = [
        ModelMessage("system",
                     "你是同舟容器化交付 Agent。仅调用固定工具 shell / broker_call。"
                     "需要先了解文件内容时，先用 broker_call（action 为 repo.read）读取，"
                     "读完再调用 shell：unified_diff 参数是相对基准版本的完整补丁，"
                     "多个文件的改动合并写在同一个补丁里；提交补丁后不再有读取机会。"
                     f"只读 Skill 规程：{skills}"),
        ModelMessage("user", _context_text(state)),
    ]
    diffs, steps = [], 0
    while True:
        steps += 1
        if steps > MAX_PROPOSE_STEPS:
            return escalate(state, BUDGET_EXHAUSTED,
                            detail=f"编写改动阶段的模型调用次数超过上限 {MAX_PROPOSE_STEPS}")
        turn = ports.model.complete(messages, FIXED_TOOLS)
        state.tokens_used += turn.usage_tokens
        if state.tokens_used > config.max_tokens:
            return escalate(state, BUDGET_EXHAUSTED,
                            detail=f"模型 Token {state.tokens_used} 超过上限 {config.max_tokens}")
        calls = turn.tool_calls
        if not calls:
            return escalate(state, PROPOSAL_ABORTED, detail="模型未产出可执行提案（text-only）")
        shell = [call for call in calls if call.name == "shell"]
        if shell:
            for call in shell:
                diff = call.arguments.get("unified_diff")
                if not isinstance(diff, str) or not diff.strip():
                    return escalate(state, PROPOSAL_ABORTED, detail="shell 工具未返回 unified_diff")
                diffs.append(diff)
            break
        try:
            results = []
            for call in calls:
                if call.name != "broker_call" or call.arguments.get("action") not in MODEL_BROKER_ACTIONS:
                    raise ToolSchemaError(
                        f"模型发起了固定工具面之外或不可用的动作：{call.name!r} "
                        f"{call.arguments.get('action')!r}")
                results.append(_read_files_for_model(state, ports, call.arguments))
        except ToolSchemaError as exc:
            return escalate(state, TOOL_VIOLATION, detail=str(exc))
        messages.append(ModelMessage("assistant", "调用 broker_call 读取仓库文件"))
        messages.append(ModelMessage("user", "# 工具返回（repo.read）\n" + "\n\n".join(results)))
    diff = diffs[0] if len(diffs) == 1 else "\n".join(diffs)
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
    "BUILD_PRESET", "BUILD_TIMEOUT_S", "FIXED_TOOLS", "MAX_PROPOSE_STEPS", "MODEL_BROKER_ACTIONS",
    "NODES",
]
