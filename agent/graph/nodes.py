"""编排节点（纯 Python，仅标准库；LangGraph 拓扑 B 的可测试骨架）。

节点流转（agent/AGENTS.md §三.2 映射）：

    analyze（fetch_and_analyze） → propose（implement_changes） →
    sandbox_build（verify_in_build_executor） → proposal_submit（submit_proposal） →
    ci_read（ci_self_heal）→ 成功 finalize / 预算内回 propose / 止损升级。

铁律：本模块零外部进程创建、零动态求值/动态加载目标仓代码；模型仅暴露
``shell`` 与 ``broker_call`` 两个固定工具；上下文与 Trace 经 Redactor 脱敏。
"""

from __future__ import annotations

import re
from typing import Callable

from agent.adapters.ports import (
    ModelMessage,
    PatchRejected,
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

BUILD_PRESET = "student-app"
BUILD_TIMEOUT_S = 15 * 60
_LANGUAGE_SKILLS = {
    "go": "containerize-go-http",
    "python": "containerize-python-web",
    "nodejs": "containerize-node-web",
    "node": "containerize-node-web",
    "javascript": "containerize-node-web",
    "typescript": "containerize-node-web",
}
# implement_changes 内「读文件 → 写补丁」的模型调用上限与单次读取的输出上限
MAX_PROPOSE_STEPS = 10
MAX_READ_PATHS = 16
MAX_READ_FILE_CHARS = 16 * 1024
MAX_READ_STEP_CHARS = 64 * 1024
# 模型经 broker_call 可发起的动作；构建、提交与读 CI 由编排图自己推进，不开放给模型
MODEL_BROKER_ACTIONS = ("repo.read",)


class _ToolViolation(Exception):
    """模型越出固定工具面或发起了不允许的动作：立即终止，不给重试机会。"""


# 固定双工具面（与 agent/AGENTS.md §二.2 一致；模型上下文不可见任何认证头）
FIXED_TOOLS: list[dict] = [
    {
        "type": "function",
        "name": "shell",
        "description": "提供统一补丁，由编排器预演后导入隔离沙箱",
        "parameters": {
            "type": "object",
            "properties": {
                "unified_diff": {"type": "string", "description": "相对当前工作区的纯文本 Unified Diff"},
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
    parts = ["# 本次任务", sanitize(state.title), "# 静态分析（确定性输出，仅键名与结构）", str(state.context.get("analysis", ""))]
    if state.build_results and not state.build_results[-1]["ok"]:
        parts.extend(["# 上次构建失败（已脱敏）", state.build_results[-1]["summary"]])
    diagnostics = state.context.get("ci_diagnostics", [])
    if diagnostics:
        parts.append("# CI 诊断（已脱敏）")
        parts.extend(str(item) for item in diagnostics)
    readable = state.context.get("repo_files", [])
    if readable:
        parts.append("# 仓库中已确认存在的文件（用 broker_call 的 repo.read 按路径读取内容）")
        parts.extend(readable)
    return "\n".join(parts)


def _skill_text(names) -> str:
    """已登记技能的规程正文；未登记的名字只保留名称。"""
    from agent.skillruntime.builtin import build_default_registry

    registry = build_default_registry()
    parts = []
    for name in names:
        try:
            parts.append(registry.get(str(name)).content)
        except (KeyError, ValueError):
            parts.append(f"规程 {name}（正文未登记）")
    return "\n\n".join(parts)


def node_analyze(state: State, ports, config: BudgetConfig) -> State:
    """fetch_and_analyze：repo.read 内存映射 → 确定性静态分析。"""
    try:
        files = ports.broker.workspace("")
    except Exception as exc:
        return escalate(state, PLATFORM_UNAVAILABLE, detail=f"repo.read 读取工作区失败：{type(exc).__name__}")
    state.workspace = files
    if not files:
        return escalate(state, PLATFORM_UNAVAILABLE,
                        detail="repo.read 未读到任何候选文件，Fail-Closed 终止")
    try:
        state.analysis = analyze_files(files)
    except Exception as exc:
        return escalate(state, ANALYSIS_FAILED,
                        detail=f"确定性静态分析失败（输入越界/非 UTF-8）：{exc}")
    if state.context.get("auto_skills"):
        skills = []
        for language in state.analysis["language_stack"]:
            skill = _LANGUAGE_SKILLS.get(language)
            if skill and skill not in skills:
                skills.append(skill)
        state.context["skills"] = (skills or [_LANGUAGE_SKILLS["go"]]) + ["fix-ci-failure"]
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
        content = state.workspace.get(path)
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


_HUNK_HEADER = re.compile(r"@@ -([0-9]{1,19})(?:,([0-9]{1,19}))? \+([0-9]{1,19})(?:,([0-9]{1,19}))? @@")


def _diagnose_diff(diff: str, workspace: dict[str, bytes]) -> str:
    """仅在 Broker 拒绝后定位首个常见错误，不回显补丁或工作区正文。"""
    lines = [line.removesuffix("\r") for line in diff.removesuffix("\n").split("\n")]
    i = 0
    while i < len(lines):
        if not lines[i].startswith("diff --git a/") or " b/" not in lines[i]:
            return f"补丁第 {i + 1} 行缺少文件分节头 diff --git a/<path> b/<path>。"
        i += 1
        metadata = i
        while i < len(lines) and lines[i].startswith(("index ", "new file mode ", "deleted file mode ")):
            i += 1
        modes = lines[metadata:i]
        if i >= len(lines) or not lines[i].startswith("--- "):
            return "缺少 --- a/<path>（新增文件用 --- /dev/null）。"
        if i + 1 >= len(lines) or not lines[i + 1].startswith("+++ "):
            return "缺少 +++ b/<path>（删除文件用 +++ /dev/null）。"
        old, new = (line[4:].partition("\t")[0] for line in lines[i:i + 2])
        if old != "/dev/null" and not old.startswith("a/"):
            return "--- 路径缺少 a/ 前缀。"
        if new != "/dev/null" and not new.startswith("b/"):
            return "+++ 路径缺少 b/ 前缀。"
        added, deleted = old == "/dev/null", new == "/dev/null"
        path = new[2:] if added else old[2:]
        if not path or not path.isprintable() or len(path.encode("utf-8")) > 512:
            return "请使用非空、可打印且不超过 512 字节的仓库相对路径。"
        label = sanitize(path)
        if not added and path not in workspace:
            return f"工作区中不存在 {label}，请核对路径；新增文件用 new file mode 100644 和 --- /dev/null。"
        if not added and not deleted and path != new[2:]:
            return f"{label} 的 --- 与 +++ 路径不一致。"
        base = workspace.get(path, b"").decode("utf-8", "replace").split("\n")
        if base[-1] == "":
            base.pop()
        i += 2
        if i >= len(lines) or not lines[i].startswith("@@"):
            return f"{label} 缺少 hunk 头 @@ -old_start,old_count +new_start,new_count @@。"
        while i < len(lines) and lines[i].startswith("@@"):
            header = _HUNK_HEADER.match(lines[i])
            if not header:
                return f"{label} 补丁第 {i + 1} 行 hunk 头格式错误，应为 @@ -old_start,old_count +new_start,new_count @@。"
            start, old_count, _, new_count = map(int, header.groups("1"))
            hunk_line = i + 1
            i += 1
            old_lines = []
            new_seen = 0
            while i < len(lines) and lines[i].startswith((" ", "-", "+", "\\ No newline")):
                body = lines[i]
                if body.startswith("--- ") and len(old_lines) == old_count and new_seen == new_count:
                    return f"补丁第 {i + 1} 行前缺少文件分节头 diff --git a/<path> b/<path>。"
                if body[0] in " -":
                    old_lines.append(body[1:])
                if body[0] in " +":
                    new_seen += 1
                i += 1
            if (len(old_lines), new_seen) != (old_count, new_count):
                return (f"{label} 补丁第 {hunk_line} 行的 hunk 行数不匹配，"
                        f"声明 old_count={old_count}, new_count={new_count}，"
                        f"实际 old_count={len(old_lines)}, new_count={new_seen}。上下文行两侧都计数。")
            if not added and old_count == 0:
                return f"{label} 的 @@ -{start},0 是无上下文的纯插入，请保留至少一行以空格开头的原文并重算行数。"
            if added and old_lines:
                return f"{label} 新增文件的 hunk 只能包含 + 行，旧侧应为 -0,0。"
            if start == 0 and old_lines:
                return f"{label} 的旧侧起始行号应从 1 开始。"
            for number, text in enumerate(old_lines, start):
                if number > len(base) or base[number - 1] != text:
                    return f"{label} 第 {number} 行上下文或删除行与工作区不匹配，请用 repo.read 核对原文和起始行号。"
        if added and "new file mode 100644" not in modes:
            return f"{label} 新增文件需在 diff --git 后添加 new file mode 100644。"
        if deleted and "deleted file mode 100644" not in modes:
            return f"{label} 删除文件需在 diff --git 后添加 deleted file mode 100644。"
    return "请核对文件路径、100644 文件模式、hunk 起始行和末行换行标记。"


def node_propose(state: State, ports, config: BudgetConfig) -> State:
    """implement_changes：模型先按需读取仓库文件，再产出 Unified Diff，写入沙箱并冻结不可变快照。

    文件读取和补丁预演失败的诊断在下一步回传给模型。模型调用次数与 Token 都计入预算。
    """
    if state.workspace is None:
        try:
            state.workspace = ports.broker.workspace("")
        except Exception as exc:
            return escalate(state, PLATFORM_UNAVAILABLE, detail=f"读取受管提交失败：{type(exc).__name__}")
        state.context["repo_files"] = sorted(state.workspace)
    skills = _skill_text(state.context.get("skills", ()))
    messages = [
        ModelMessage("system",
                     "你是同舟容器化交付 Agent。仅调用固定工具 shell / broker_call。"
                     "当前构建工作区只能读取「仓库中已确认存在的文件」里列出的路径，"
                     "需要了解文件内容时，用 broker_call（参数 {\"action\": \"repo.read\", "
                     "\"paths\": [...]}）读取，一次调用列出所有要读的路径（最多 16 个）。"
                     "读完再调用 shell，参数格式固定为 {\"unified_diff\": \"<补丁>\"}："
                     "补丁相对于当前工作区（自修时为受管 PR 最新提交），构建失败重试须重新给出完整 unified diff，多个文件的改动写在同一个补丁里；"
                     "不要传其他参数，也不要用 shell 执行命令。"
                     "\n使用标准 git diff，每个文件分节必须以 diff --git a/<path> b/<path> 开头，"
                     "随后依次写 --- a/<path> 和 +++ b/<path>。"
                     "新增文件在分节头后加 new file mode 100644，旧路径行写 --- /dev/null；"
                     "删除文件加 deleted file mode 100644，新路径行写 +++ /dev/null。"
                     "\n每个 hunk 必须写 @@ -old_start,old_count +new_start,new_count @@，"
                     "行数与正文严格一致（旧侧计空格和 - 行，新侧计空格和 + 行）。"
                     "修改已有文件时每个 hunk 至少保留一行未改原文，行首加一个空格，禁止 @@ -l,0 的无上下文插入。"
                     "仅允许 100644 普通 UTF-8 文本，禁止二进制、模式变更、符号链接和受保护路径。"
                     f"\n\n# Skill 规程（只读）\n{skills}"),
        ModelMessage("user", _context_text(state)),
    ]
    steps = 0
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
        if shell and all(isinstance(call.arguments.get("unified_diff"), str)
                         and call.arguments["unified_diff"].strip() for call in shell):
            diff = "\n".join(call.arguments["unified_diff"] for call in shell)
            try:
                candidate = ports.broker.workspace(diff)
            except PolicyProtectedPath as exc:
                return escalate(state, PROTECTED_PATH, detail="构建补丁涉及受保护路径",
                                protected_paths=list(exc.protected_paths))
            except PatchRejected as exc:
                if steps >= MAX_PROPOSE_STEPS:
                    return escalate(state, PROPOSAL_ABORTED, detail=f"补丁多次未通过 Broker 校验：{exc.code}")
                diagnosis = _diagnose_diff(diff, state.workspace)
                messages.append(ModelMessage("assistant", "提交 shell 补丁"))
                messages.append(ModelMessage("user", f"# 工具返回\nBroker 拒绝补丁（{sanitize(exc.code)}）。"
                                             f"{diagnosis}\n请重新提交相对当前工作区的完整 git diff。"))
                continue
            except Exception as exc:
                return escalate(state, PLATFORM_UNAVAILABLE, detail=f"准备构建快照失败：{type(exc).__name__}")
            state.proposed_diff = diff
            break
        results = []
        try:
            for call in calls:
                if call.name == "shell":
                    # 参数不符时把正确用法回传给模型，而不是直接终止会话。
                    raise ToolSchemaError(
                        "shell 的参数格式固定为 {\"unified_diff\": \"<补丁>\"}，"
                        "unified_diff 必须是非空的 unified diff 文本")
                if call.name != "broker_call" or call.arguments.get("action") not in MODEL_BROKER_ACTIONS:
                    raise _ToolViolation(
                        f"模型发起了固定工具面之外或不可用的动作：{call.name!r} "
                        f"{call.arguments.get('action')!r}")
                try:
                    results.append(_read_files_for_model(state, ports, call.arguments))
                except ToolSchemaError as exc:
                    raise _ToolViolation(str(exc)) from None
        except _ToolViolation as exc:
            return escalate(state, TOOL_VIOLATION, detail=str(exc))
        except ToolSchemaError as exc:
            if steps >= MAX_PROPOSE_STEPS:
                return escalate(state, PROPOSAL_ABORTED, detail=str(exc))
            results = [f"工具调用未被接受：{exc}"]
        messages.append(ModelMessage("assistant", "调用工具"))
        messages.append(ModelMessage("user", "# 工具返回\n" + "\n\n".join(results)))
    try:
        ports.sandbox.replace_workspace(candidate)
        state.snapshot_id = ports.sandbox.export_snapshot()
    except Exception as exc:
        return escalate(state, PLATFORM_UNAVAILABLE, detail=f"准备构建快照失败：{type(exc).__name__}")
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
    timeout = min(BUILD_TIMEOUT_S, config.max_wallclock_s - state.elapsed_s)
    if timeout <= 0:
        return escalate(state, BUDGET_EXHAUSTED, detail="构建前墙钟预算已耗尽")
    preset = str(state.context.get("build_preset") or BUILD_PRESET)
    try:
        outcome = ports.builder.build(state.snapshot_id, preset, timeout)
    except Exception as exc:
        return escalate(state, PLATFORM_UNAVAILABLE, detail=f"构建调用失败：{type(exc).__name__}")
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
    state.expected_head_sha = result.head_sha
    state.workspace = None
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
    if ci.head_sha != state.proposal.head_sha:
        return escalate(state, CI_INVALID, detail="CI 结果与受管 PR 最新提交不一致")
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
    "PHASE_PROPOSAL_SUBMIT", "PHASE_CI_READ",
    "BUILD_PRESET", "BUILD_TIMEOUT_S", "FIXED_TOOLS", "MAX_PROPOSE_STEPS", "MODEL_BROKER_ACTIONS",
    "NODES",
]
