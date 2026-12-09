"""宿主策略与 fixture repo id 不一致时必须提前点名 SHIPMATE_HOST_POLICY。

不一致的症状在 deployer 里表现为 `resolve repository ...: 404` +
`ERR_MANIFEST_FETCH_FAILED`，离根因很远；这里在 fixture 启动前拦下。
"""
import json
import sys
import tempfile
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))


def _cfg(tmp: Path, app: str, ops: str, wf: str, policy: dict | None):
    """构造最小 Config，只填校验用到的字段。"""
    from harness.config import Config

    cfg = Config()
    policy_path = tmp / "host-policy.json"
    if policy is not None:
        policy_path.write_text(json.dumps(policy), encoding="utf-8")
    cfg.deployer.policy_file = policy_path
    cfg.github.app_repo_id = app
    cfg.github.ops_repo_id = ops
    cfg.github.release_workflow_id = wf
    return cfg


class PolicyFixtureIdsTest(unittest.TestCase):
    def test_matching_ids_pass(self):
        from harness import hostpolicy

        with tempfile.TemporaryDirectory() as d:
            cfg = _cfg(Path(d), "12345678", "424242", "7",
                       {"app_repo_id": "12345678", "ops_repo_id": "424242",
                        "release_workflow_id": "7"})
            hostpolicy.assert_policy_matches(cfg)  # 不抛即通过

    def test_ops_id_mismatch_names_knob(self):
        from harness import hostpolicy
        from harness.report import EnvNotProvisioned

        with tempfile.TemporaryDirectory() as d:
            cfg = _cfg(Path(d), "12345678", "424242", "7",
                       {"app_repo_id": "12345678", "ops_repo_id": "1475104729",
                        "release_workflow_id": "7"})
            with self.assertRaises(EnvNotProvisioned) as ctx:
                hostpolicy.assert_policy_matches(cfg)
            msg = str(ctx.exception)
            self.assertIn("SHIPMATE_HOST_POLICY", msg)
            self.assertIn("ops_repo_id", msg)
            self.assertIn("1475104729", msg)
            self.assertIn("424242", msg)

    def test_missing_policy_file_stays_silent(self):
        from harness import hostpolicy

        with tempfile.TemporaryDirectory() as d:
            cfg = _cfg(Path(d), "12345678", "424242", "7", None)
            hostpolicy.assert_policy_matches(cfg)  # 交给 deployer 自己 fail-closed

    def test_non_object_json_stays_silent(self):
        """合法 JSON 但不是对象（null/数组/字符串）交给 deployer 严格解码，不在这里抛。"""
        from harness import hostpolicy

        for body in ("null", "[]", '"x"'):
            with self.subTest(body=body), tempfile.TemporaryDirectory() as d:
                cfg = _cfg(Path(d), "12345678", "424242", "7", None)
                cfg.deployer.policy_file.write_text(body, encoding="utf-8")
                hostpolicy.assert_policy_matches(cfg)  # 不抛即通过

    def test_broken_json_stays_silent(self):
        """坏 JSON 同样静默，避免把环境问题伪装成 harness 异常。"""
        from harness import hostpolicy

        with tempfile.TemporaryDirectory() as d:
            cfg = _cfg(Path(d), "12345678", "424242", "7", None)
            cfg.deployer.policy_file.write_text("{bad json", encoding="utf-8")
            hostpolicy.assert_policy_matches(cfg)

    def test_real_ids_agree_with_real_policy(self):
        """生产 id（1475104513/1475104729/433465012）配上对应策略时也应通过。"""
        from harness import hostpolicy

        with tempfile.TemporaryDirectory() as d:
            cfg = _cfg(Path(d), "1475104513", "1475104729", "433465012",
                       {"app_repo_id": "1475104513", "ops_repo_id": "1475104729",
                        "release_workflow_id": "433465012"})
            hostpolicy.assert_policy_matches(cfg)


if __name__ == "__main__":
    unittest.main()
