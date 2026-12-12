"""``scripts/*.sh`` 内嵌的 Python 片段必须能通过编译。

``bootstrap.sh --dry-run`` 只打印计划、不执行这些片段，所以一个未闭合的字符串只会在
全新主机的正式自举中暴露。本测试把每个 ``<<'PY'`` / ``<<'PYEOF'`` 片段取出来编译。
"""

from __future__ import annotations

import re
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
_HEREDOC = re.compile(r"<<'(?P<tag>PY|PYEOF)'[^\n]*\n(?P<body>.*?)\n(?P=tag)\n", re.S)


class EmbeddedPythonTest(unittest.TestCase):
    def test_every_embedded_python_heredoc_compiles(self):
        found = 0
        for path in sorted((ROOT / "scripts").rglob("*.sh")):
            text = path.read_text(encoding="utf-8")
            for match in _HEREDOC.finditer(text):
                found += 1
                line = text.count("\n", 0, match.start()) + 1
                with self.subTest(script=f"{path.relative_to(ROOT)}:{line}"):
                    compile(match["body"], f"{path.name}:{line}", "exec")
        self.assertGreaterEqual(found, 3, "the heredoc pattern no longer finds the embedded scripts")


if __name__ == "__main__":
    unittest.main()
