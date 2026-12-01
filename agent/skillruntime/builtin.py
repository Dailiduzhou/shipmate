"""首版固化只读 Skill（agent/AGENTS.md §三.3）：纯文本规程，注册即校验。"""

from __future__ import annotations

from agent.skillruntime.registry import Skill, SkillRegistry


_CONTAINERIZE_PARAMS = {
    "type": "object",
    "properties": {
        "analysis_json": {
            "type": "string",
            "description": "确定性静态分析结果（analysis.json，仅键名与结构）",
        },
        "target_diff": {
            "type": "string",
            "description": "相对 base_sha 的容器化改造 Unified Diff",
        },
    },
    "required": ["analysis_json"],
    "additionalProperties": False,
}

_CONTAINERIZE_CONTENT = (
    "规程：containerize-go-http（只读）\n"
    "1. 按 student-app 契约输出容器化改造补丁：多阶段构建、运行阶段剔除编译器/"
    "构建缓存/.git；运行容器 user 10001:10001、read_only rootfs、/tmp tmpfs、"
    "cap_drop ALL、no-new-privileges、init。\n"
    "2. 固定监听 0.0.0.0:8080；实现 GET /livez（仅进程存活）、GET /readyz"
    "（单次 DB 探活 ≤1s + 短周期缓存，未就绪/退出信号返回 503）、GET /version"
    "（app_id/source_sha/build_id，不暴露环境变量）。\n"
    "3. SIGTERM 优雅退出：先置 /readyz 503，排空在途请求后关闭 DB 连接池，"
    "容器宽限期 30s。\n"
    "4. 数据库迁移仅允许新增序号递增的 *.up.sql（expand-only），严禁修改/删除"
    "历史迁移或写入破坏性 SQL。\n"
    "5. 已有 Dockerfile 视为保留并做合规加固审查，不因存在包管理文件而覆盖重写。\n"
    "6. 环境变量只使用键名；不得在补丁、日志或注释中出现任何真实秘密值。\n"
)


_FIX_CI_PARAMS = {
    "type": "object",
    "properties": {
        "diagnosis": {
            "type": "string",
            "description": "ci.read 返回的脱敏诊断（失败步骤/日志切片）",
        },
        "proposed_diff": {
            "type": "string",
            "description": "待校验的修复 Unified Diff",
        },
    },
    "required": ["diagnosis"],
    "additionalProperties": False,
}

_FIX_CI_CONTENT = (
    "规程：fix-ci-failure（只读）\n"
    "1. 消费 ci.read 的脱敏诊断，在无凭据沙箱内修复编译/Lint/单测/迁移兼容报错。\n"
    "2. 严禁删除或弱化 tests/smoke/** 断言以骗取 CI 假绿；受保护控制路径的修改"
    "仅写为 docs/proposals/*.md 建议。\n"
    "3. 每次修复必须经过 sandbox.build 验证后才允许再次提交提案；超预算立即止损。\n"
    "4. 不输出、不持久化任何认证材料或真实环境变量值。\n"
)


def builtin_skills() -> tuple[Skill, ...]:
    """首版两个只读 Skill（注册即校验，任一非法即抛错）。"""
    return (
        Skill(
            name="containerize-go-http",
            description="Go HTTP 应用容器化与生产契约改造（多阶段加固、三探针、SIGTERM、expand 迁移）",
            parameters=_CONTAINERIZE_PARAMS,
            content=_CONTAINERIZE_CONTENT,
            read_only=True,
        ),
        Skill(
            name="fix-ci-failure",
            description="有界 CI 自修：消费 ci.read 诊断并在沙箱修复编译/Lint/单测/迁移兼容错误",
            parameters=_FIX_CI_PARAMS,
            content=_FIX_CI_CONTENT,
            read_only=True,
        ),
    )


def build_default_registry() -> SkillRegistry:
    registry = SkillRegistry()
    for skill in builtin_skills():
        registry.register(skill)
    return registry


__all__ = ["builtin_skills", "build_default_registry"]
