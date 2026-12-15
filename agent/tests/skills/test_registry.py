"""agent.skillruntime 只读 Skill 注册表离线单元测试（注册即校验、写入型拒绝、确定性）。"""

from __future__ import annotations

import itertools
import json
import unittest

from agent.skillruntime import (
    Skill,
    SkillRegistry,
    SkillSecurityError,
    build_default_registry,
    builtin_skills,
)
from agent.skillruntime.registry import validate_skill, validate_skill_parameters

SCHEMA = {
    "type": "object",
    "properties": {
        "analysis_json": {"type": "string", "description": "确定性静态分析结果"},
        "targets": {"type": "array", "items": {"type": "string"}, "minItems": 1},
    },
    "required": ["analysis_json"],
    "additionalProperties": False,
}


def skill(**overrides) -> Skill:
    base = dict(name="containerize-demo", description="demo procedure",
                parameters=SCHEMA, content="规程正文", read_only=True)
    base.update(overrides)
    return Skill(**base)


class BuiltinSkillsTest(unittest.TestCase):
    def test_default_registry_is_sorted_and_readonly(self):
        registry = build_default_registry()
        self.assertEqual(registry.names(), (
            "containerize-go-http", "containerize-node-web", "containerize-python-web", "fix-ci-failure",
        ))
        for item in registry.list():
            self.assertTrue(item.read_only, f"{item.name} must be read-only")
            self.assertTrue(item.content.strip())
            self.assertTrue(item.description.strip())
            json.dumps(item.parameters)  # 必须可确定性序列化（工具面载荷）

    def test_builtin_parameters_are_valid_json_schema(self):
        for item in builtin_skills():
            with self.subTest(skill=item.name):
                validate_skill(item)
                validate_skill_parameters(item.parameters)

    def test_web_skills_pin_images_and_require_the_http_contract(self):
        registry = build_default_registry()
        for name, image in (("containerize-python-web", "ARG PYTHON_IMAGE=python:3.12-slim"),
                            ("containerize-node-web", "ARG NODE_IMAGE=node:22-alpine")):
            content = registry.get(name).content
            with self.subTest(skill=name):
                self.assertIn(image + "@sha256:", content)
                self.assertNotIn("# syntax=", content)
                for term in ("USER 10001:10001", "read_only", "/tmp tmpfs", "cap_drop ALL",
                             "no-new-privileges", "init", "0.0.0.0:8080", "GET /livez", "GET /readyz",
                             "GET /version", "app_id", "source_sha", "build_id", "SIGTERM", "503"):
                    self.assertIn(term, content)

    def test_web_skills_use_readonly_offline_dependencies(self):
        registry = build_default_registry()
        for name, arg, install in (
            ("containerize-python-web", "PIP_FIND_LINKS",
             'pip install --no-cache-dir --no-index --find-links="${PIP_FIND_LINKS}" -r requirements.txt'),
            ("containerize-node-web", "NPM_TARBALL_DIR",
             'npm install --offline --no-audit --no-fund --omit=dev "${NPM_TARBALL_DIR}"/*.tgz'),
        ):
            with self.subTest(skill=name):
                content = registry.get(name).content
                self.assertIn(f'ARG {arg}=""', content)
                self.assertIn("RUN --mount=type=bind,target=/workspace,ro", content)
                self.assertIn(install, content)
                self.assertIn("仅在 CI 且参数为空时可联网", content)


class RegistrationTest(unittest.TestCase):
    def test_register_and_get(self):
        registry = SkillRegistry()
        registry.register(skill())
        self.assertEqual(registry.get("containerize-demo").name, "containerize-demo")
        self.assertEqual(registry.names(), ("containerize-demo",))

    def test_register_readonly_helper(self):
        registry = SkillRegistry()
        item = registry.register_readonly("lint-repair", "desc", SCHEMA)
        self.assertTrue(item.read_only)
        self.assertEqual(registry.names(), ("lint-repair",))

    def test_write_skill_registration_is_rejected(self):
        registry = SkillRegistry()
        with self.assertRaises(SkillSecurityError):
            registry.register(skill(read_only=False))
        with self.assertRaises(SkillSecurityError):
            registry.register_write_skill("x", "y", SCHEMA)
        self.assertEqual(registry.names(), (), "拒绝后不得留下任何登记")

    def test_duplicate_name_rejected(self):
        registry = SkillRegistry()
        registry.register(skill())
        with self.assertRaises(ValueError):
            registry.register(skill(description="second"))

    def test_missing_skill_raises_key_error(self):
        with self.assertRaises(KeyError):
            SkillRegistry().get("nope")


class ValidationTest(unittest.TestCase):
    def test_invalid_names(self):
        for bad in ["", "BadName", "9abc", "-lead", "a" * 65, "a b", "a/b"]:
            with self.subTest(name=bad):
                with self.assertRaises(ValueError):
                    validate_skill(skill(name=bad))

    def test_empty_description(self):
        with self.assertRaises(ValueError):
            validate_skill(skill(description="   "))

    def test_non_text_content(self):
        with self.assertRaises(ValueError):
            validate_skill(skill(content=b"bytes"))

    def test_parameter_schema_negatives(self):
        cases = {
            "not_object": ["not", "a", "dict"],
            "wrong_type": {"type": "array", "properties": {}},
            "missing_type": {"properties": {}},
            "unknown_top_key": {"type": "object", "properties": {}, "patternProperties": {}},
            "properties_not_dict": {"type": "object", "properties": []},
            "unknown_property_key": {"type": "object", "properties": {"a": {"type": "string", "minLength": 1}}},
            "bad_property_type": {"type": "object", "properties": {"a": {"type": "blob"}}},
            "empty_enum": {"type": "object", "properties": {"a": {"type": "string", "enum": []}}},
            "required_not_list": {"type": "object", "properties": {}, "required": "a"},
            "required_duplicate": {"type": "object", "properties": {"a": {"type": "string"}},
                                   "required": ["a", "a"]},
            "required_unknown": {"type": "object", "properties": {"a": {"type": "string"}},
                                 "required": ["b"]},
            "additional_properties_not_bool": {"type": "object", "properties": {}, "additionalProperties": {}},
            "not_serialisable": {"type": "object", "properties": {"a": {"type": "string", "default": {1, 2}}}},
            "nested_items_invalid": {"type": "object", "properties": {"a": {"type": "array", "items": {"type": "bogus"}}}},
        }
        for name, parameters in cases.items():
            with self.subTest(case=name):
                with self.assertRaises(ValueError):
                    validate_skill_parameters(parameters)

    def test_valid_schema_variants_accepted(self):
        for parameters in [SCHEMA, {"type": "object", "properties": {}}, {
            "type": "object",
            "properties": {"a": {"type": "array", "items": {"type": "integer"}, "maxItems": 3}},
            "required": [],
            "additionalProperties": True,
        }]:
            with self.subTest(parameters=parameters):
                validate_skill_parameters(parameters)


class DeterminismTest(unittest.TestCase):
    def test_order_independent_listing(self):
        names = ["alpha-skill", "beta-skill", "gamma-skill"]
        registries = []
        for perm in itertools.permutations(names):
            registry = SkillRegistry()
            for name in perm:
                registry.register(skill(name=name))
            registries.append(registry.names())
        self.assertEqual(len(set(registries)), 1)
        self.assertEqual(registries[0], tuple(sorted(names)))


if __name__ == "__main__":
    unittest.main()
