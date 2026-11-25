"""环境变量仅曝键名单测（agent/AGENTS.md §四 必测项）。

断言三件事：
    1. 输出键名有序、去重、形态合法（只可能是键名）；
    2. 模板 / Compose 中的真实值形态（Canary 样本）在 analysis 输出字节里 0 命中；
    3. 真实 ``.env`` 文件既不被读取（键不出现）也不被解析（值不出现）；
       分析过程不读取进程环境变量（进程环境 Canary 值 0 命中）。
"""

from __future__ import annotations

import json
import os
import re
import unittest

from agent.analyzer import analyze, render
from agent.analyzer.repoview import DirRepoView

FIXTURES = os.path.join(os.path.dirname(__file__), "..", "fixtures")

# 预埋在夹具中的“秘密值形态”Canary 样本（键名允许出现，值必须 0 命中）
CANARY_VALUES = (
    "todo-supersecret",            # .env.example TODO_DB_DSN 值片段
    "canary-secret-pw",            # .env.example DSN 密码段
    "canary-dsn-password",         # node .env.example DSN 密码段
    "t0ps3cret-canary-9271",       # node .env.example SESSION_SECRET 值
    "canary-value-must-not-appear",  # 裸 .env 真实值
    "9f8e7d6c5b4a",                # 裸 .env 真实值
    "devpassword",                 # compose environment 值
)

PROCESS_ENV_CANARY = "agent-analyzer-process-env-canary-7f31d"


class EnvKeysOnlyTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        os.environ["AGENT_TEST_CANARY_SECRET"] = PROCESS_ENV_CANARY
        cls.blobs = {}
        for name in sorted(os.listdir(FIXTURES)):
            base = os.path.join(FIXTURES, name)
            if os.path.isdir(base) and os.path.isdir(os.path.join(base, "repo")):
                cls.blobs[name] = render(analyze(DirRepoView(os.path.join(base, "repo"))))

    def test_every_fixture_names_only_keys_with_canary_zero_hits(self):
        for name, blob in self.blobs.items():
            for canary in CANARY_VALUES:
                self.assertNotIn(canary, blob, f"{name}: secret value leaked into analysis output")
            self.assertNotIn(PROCESS_ENV_CANARY, blob, f"{name}: process env value leaked")

    def test_bare_env_file_is_never_read(self):
        parsed = json.loads(self.blobs["python-flask-automigrate"])
        self.assertIn("SQLALCHEMY_DATABASE_URI", parsed["required_env_keys"])
        self.assertNotIn("REALLY_REAL_SECRET", parsed["required_env_keys"])
        self.assertNotIn("ANOTHER_REAL_ONE", parsed["required_env_keys"])

    def test_env_keys_sorted_unique_and_wellformed(self):
        for name, blob in self.blobs.items():
            keys = json.loads(blob)["required_env_keys"]
            self.assertEqual(keys, sorted(keys), f"{name}: keys must be sorted")
            self.assertEqual(len(keys), len(set(keys)), f"{name}: keys must be unique")
            for key in keys:
                self.assertRegex(key, r"^[A-Za-z_][A-Za-z0-9_]*$", f"{name}: malformed key {key}")

    def test_envkeys_module_has_no_process_environ_reference(self):
        with open(__import__("agent.analyzer.envkeys", fromlist=[""]).__file__, "r",
                  encoding="utf-8") as fh:
            module_source = fh.read()
        self.assertNotIn("os.environ", module_source,
                         "envkeys 模块严禁引用进程环境变量")


if __name__ == "__main__":
    unittest.main()
