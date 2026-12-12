"""Agent 运行时的单元与环境文件模板必须彼此一致。

这两份模板由 bootstrap.sh 分别渲染和安装，中间没有编译期检查；路径对不上时只会在容器启动
后以退出码 2 暴露。本测试固定三条约束：环境文件引用的每个输入路径都在单元声明的挂载之内，
输入目录在容器内按同一路径挂载（Broker 绑定清单写的是主机路径），单元可被 systemctl enable。
"""

from __future__ import annotations

import re
import unittest
from pathlib import Path

TEMPLATES = Path(__file__).resolve().parents[2] / "student-ops" / "templates"
_UNIT = TEMPLATES / "student-agent-runtime.service.tmpl"
_ENV = TEMPLATES / "agent-runtime.env.tmpl"
_MOUNTS = ("/state", "/sockets", "/run/secrets/", "/etc/student-app/agent-runtime/")


class AgentRuntimeTemplateTest(unittest.TestCase):
    def test_env_paths_are_mounted_in_the_container(self):
        env = dict(line.split("=", 1) for line in _ENV.read_text(encoding="utf-8").splitlines()
                   if line and not line.startswith("#"))
        for name in ("SHIPMATE_BUILDEXECD_SESSIONS", "SHIPMATE_BROKER_CA_FILE",
                     "SHIPMATE_BROKER_CLIENT_CERT", "SHIPMATE_BROKER_CLIENT_KEY",
                     "SHIPMATE_BROKER_ADMIN_TOKEN_FILE", "SHIPMATE_RUNTIME_API_KEY_FILE",
                     "SHIPMATE_MODEL_API_KEY_FILE"):
            with self.subTest(variable=name):
                self.assertTrue(env[name].startswith(_MOUNTS), env[name])
        self.assertEqual(env["SHIPMATE_LISTEN"], "127.0.0.1:9100")
        self.assertEqual((env["SHIPMATE_STATE_DIR"], env["SHIPMATE_AGENT_SERVICES"]),
                         ("/state", "unix"))
        self.assertEqual(env["SHIPMATE_BROKER_ORIGIN"], "https://127.0.0.1:8443")
        self.assertTrue(env["SHIPMATE_BROKER_ADMIN_URL"].startswith("http://127.0.0.1:"), env["SHIPMATE_BROKER_ADMIN_URL"])
        self.assertTrue(env["SHIPMATE_BROKER_SNAPSHOT_DIR"].startswith("/"), env["SHIPMATE_BROKER_SNAPSHOT_DIR"])

    def test_the_input_directory_is_mounted_at_the_same_path_and_the_unit_is_enableable(self):
        unit = _UNIT.read_text(encoding="utf-8")
        self.assertIn("--volume @AGENT_DIR@:@AGENT_DIR@:ro", unit)
        self.assertIn("WantedBy=multi-user.target", unit)
        self.assertNotIn("/run/agent", unit, "a renamed mount silently breaks host paths in bindings")
        for required in ("--user 10001:10001", "--read-only", "--init", "--cap-drop ALL",
                         "--security-opt no-new-privileges:true",
                         "--tmpfs /tmp:size=64m,mode=1777,noexec,nosuid,nodev"):
            self.assertIn(required, unit)
        self.assertEqual(sorted(set(re.findall(r"@([A-Z_]+)@", unit))),
                         ["AGENT_DIR", "ENV_FILE", "IMAGE_FILE", "SECRETS_DIR", "SOCKET_DIR", "STATE_DIR"])


if __name__ == "__main__":
    unittest.main()
