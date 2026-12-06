"""受信运行时静态门禁：``agent/`` 下进程创建与动态求值原语命中数恒为 0。

agent/AGENTS.md §二.1：编排进程持模型 API Key 与 Broker mTLS/session_token，严禁在任何
运行时代码里创建外部进程或动态求值/加载目标仓代码。此前只靠人读；本测试把同一条正则
固化为门禁，扫描 ``agent/`` 下全部 ``.py``（含测试与夹具，含本文件自身）。
"""

from __future__ import annotations

import re
import unittest
from pathlib import Path

# 关键字按片段拼接，使门禁文件自身不构成命中。
_FORBIDDEN = re.compile("|".join((
    "sub" + "process",
    r"os\." + "system",
    "ev" + r"al\(",
    "ex" + r"ec\(",
)))


class TrustedRuntimeStaticGateTest(unittest.TestCase):
    def test_agent_tree_has_no_process_or_dynamic_execution_primitive(self):
        root = Path(__file__).resolve().parents[2]   # agent/
        hits = []
        for path in sorted(root.rglob("*.py")):
            if "__pycache__" in path.parts:
                continue
            text = path.read_text(encoding="utf-8")
            for lineno, line in enumerate(text.splitlines(), 1):
                if _FORBIDDEN.search(line):
                    hits.append(f"{path.relative_to(root)}:{lineno}: {line.strip()[:80]}")
        self.assertEqual(hits, [], "\n".join(hits))

    def test_the_gate_pattern_still_matches_the_primitives_it_targets(self):
        for source in ('import ' + "sub" + "process as sp",
                       "os." + "system(" + '"ls")',
                       "ev" + "al(" + "payload)",
                       "ex" + "ec(" + "code)"):
            with self.subTest(source=source):
                self.assertIsNotNone(_FORBIDDEN.search(source))
        for benign in ("self.exec_command(argv, 5, 64)", "cursor.execute(sql)",
                       "subsequence_match", "re.compile(r'x')"):
            with self.subTest(benign=benign):
                self.assertIsNone(_FORBIDDEN.search(benign))


if __name__ == "__main__":
    unittest.main()
