"""内置只读 Skill（agent/AGENTS.md §三.3）：纯文本规程，注册即校验。"""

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


_WEB_CONTRACT = (
    "1. 保留并加固已有 Dockerfile。采用多阶段构建，禁止外部 Dockerfile 前端，"
    "在首个 FROM 前声明 {image_arg}@sha256:<64位十六进制摘要>，"
    "各阶段通过该参数引用已核验的镜像，禁止使用占位摘要。{build}\n"
    "2. 运行阶段设置 USER 10001:10001，运行容器启用 read_only rootfs、"
    "/tmp tmpfs（noexec,nosuid,nodev）、cap_drop ALL、no-new-privileges 和 init。\n"
    "3. 监听 0.0.0.0:8080。GET /livez 存活返回 200，GET /readyz 就绪返回 200，"
    "未就绪返回 503。GET /version 仅返回由构建或环境元数据提供的 JSON 字段 "
    "app_id、source_sha、build_id。\n"
    "4. 收到 SIGTERM 立即将 /readyz 切为 503，排空在途请求后以退出码 0 结束。\n"
    "5. 环境变量只列键名，禁止在响应、补丁、日志或注释中泄露真实秘密值。\n"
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
    """内置只读 Skill（注册即校验，任一非法即抛错）。"""
    return (
        Skill(
            name="containerize-go-http",
            description="Go HTTP 应用容器化与生产契约改造（多阶段加固、三探针、SIGTERM、expand 迁移）",
            parameters=_CONTAINERIZE_PARAMS,
            content=_CONTAINERIZE_CONTENT,
            read_only=True,
        ),
        Skill(
            name="containerize-python-web",
            description="Python HTTP 应用容器化与生产契约加固（FastAPI、Flask、标准库）",
            parameters=_CONTAINERIZE_PARAMS,
            content="规程：containerize-python-web（只读，FastAPI / Flask / stdlib）\n"
                    + _WEB_CONTRACT.format(
                        image_arg="ARG PYTHON_IMAGE=python:3.12-slim",
                        build=(
                            '构建阶段声明 ARG PIP_FIND_LINKS=""。有依赖时将 requirements.txt 复制到工作目录，'
                            "用 RUN --mount=type=bind,target=/workspace,ro 只读挂载构建上下文。"
                            'PIP_FIND_LINKS 非空时执行 pip install --no-cache-dir --no-index '
                            '--find-links="${PIP_FIND_LINKS}" -r requirements.txt，缺包即失败。'
                            "仅在 CI 且参数为空时可联网执行 pip install --no-cache-dir -r requirements.txt。"
                            "运行阶段只复制应用和运行依赖，禁写字节码缓存。"
                        )),
            read_only=True,
        ),
        Skill(
            name="containerize-node-web",
            description="Node.js / TypeScript HTTP 应用容器化与生产契约加固（Express、Nest、Next、http）",
            parameters=_CONTAINERIZE_PARAMS,
            content="规程：containerize-node-web（只读，Node.js / TypeScript，Express / Nest / Next / http）\n"
                    + _WEB_CONTRACT.format(
                        image_arg="ARG NODE_IMAGE=node:22-alpine",
                        build=(
                            '构建阶段声明 ARG NPM_TARBALL_DIR=""。有依赖时将 package.json 和锁文件复制到工作目录，'
                            "用 RUN --mount=type=bind,target=/workspace,ro 只读挂载构建上下文。"
                            "NPM_TARBALL_DIR 非空时执行 npm install --offline --no-audit --no-fund "
                            '--omit=dev "${NPM_TARBALL_DIR}"/*.tgz，缺包即失败。'
                            "仅在 CI 且参数为空时可联网按锁文件安装依赖。"
                            "编译后，运行阶段只复制运行产物和生产依赖。"
                        )),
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
