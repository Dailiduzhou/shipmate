"""确定性仓库静态分析器（FR-01）。

零模型调用、零网络、零目标仓代码执行：仅对输入文件做纯规则/正则/文本扫描，
输出严格符合契约的 ``analysis.json``（顶级键固定八个）：

    language_stack | framework | build_command | start_command
    detected_port  | existing_containers | required_env_keys | contract_gaps

recorded 信任约束（与 agent/AGENTS.md 对齐）：
    * 环境变量只输出 **键名**；绝不读取进程环境变量，绝不解析/存储任何真实值
      （裸 ``.env`` 一律不读取，仅接受 ``*.example/sample/template`` 模板键名）。
    * 已有 ``Dockerfile`` 标记为保留（``keep=true``）并做合规加固审查，不覆盖重写。
"""

from .analyzer import AnalysisError, analyze, analyze_directory, analyze_files, render

__all__ = ["analyze", "analyze_directory", "analyze_files", "render", "AnalysisError"]
