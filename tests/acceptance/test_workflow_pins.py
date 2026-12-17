"""工作流里的第三方 Action 必须固定到 40 位提交摘要。

引用写错一位就不会指向预期的提交，而工作流只在线上触发时才暴露问题；这里离线扫描三个仓库目录下
的全部工作流文件，任何 ``uses:`` 的版本不是 40 位十六进制都直接失败。
"""

from __future__ import annotations

import re
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
WORKFLOW_DIRS = (ROOT / ".github" / "workflows", ROOT / "student-app" / ".github" / "workflows",
                 ROOT / "student-ops" / ".github" / "workflows")
_PIN = re.compile(r"^\s*-?\s*uses:\s*(?P<action>\S+?)@(?P<sha>[0-9a-f]{40})\s*(#.*)?$")


class WorkflowPinTest(unittest.TestCase):
    def test_every_action_is_pinned_to_a_full_commit(self):
        checked = 0
        for directory in WORKFLOW_DIRS:
            for path in sorted(directory.glob("*.y*ml")):
                for number, line in enumerate(path.read_text(encoding="utf-8").splitlines(), 1):
                    uses = re.match(r"^\s*-?\s*uses:\s*(\S+)", line)
                    if not uses or uses.group(1).startswith("."):
                        continue
                    checked += 1
                    with self.subTest(file=str(path.relative_to(ROOT)), line=number):
                        self.assertIsNotNone(_PIN.match(line), f"{line.strip()} 不是 40 位提交摘要")
        self.assertGreater(checked, 0)


if __name__ == "__main__":
    unittest.main()
