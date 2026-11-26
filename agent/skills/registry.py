"""只读 Skill 注册表（agent/AGENTS.md §三.3）。

注册即校验：名称/说明/JSON Schema 入参/只读标记在登记时严格校验；
任何写入型 Skill（``read_only=False``）注册一律拒绝（``SkillSecurityError``）。
仓库脚本与自定义 Skill 视为不可信代码隔离在沙箱内，绝不挂载至 AgentEngine。
"""

from __future__ import annotations

import json
import re
from dataclasses import dataclass


class SkillSecurityError(ValueError):
    """写入型 Skill 注册被拒绝。"""


@dataclass(frozen=True)
class Skill:
    """只读流程规程：纯文本内容 + JSON Schema 入参 + 只读标记。"""

    name: str
    description: str
    parameters: dict
    content: str = ""
    read_only: bool = True


_NAME_RE = re.compile(r"^[a-z][a-z0-9-]{0,63}$")
_TOP_LEVEL_KEYS = frozenset({
    "type", "properties", "required", "additionalProperties",
    "description", "title", "$schema",
})
_PROPERTY_KEYS = frozenset({
    "type", "description", "enum", "default", "items",
    "minItems", "maxItems", "format", "pattern",
})
_JSON_TYPES = frozenset({"object", "string", "integer", "number", "boolean", "array", "null"})


def _validate_property_schema(value, path: str) -> None:
    if not isinstance(value, dict):
        raise ValueError(f"{path} 必须是 JSON Schema 对象")
    unknown = set(value) - _PROPERTY_KEYS
    if unknown:
        raise ValueError(f"{path} 含未知键：{', '.join(sorted(unknown))}")
    if "type" in value and value["type"] not in _JSON_TYPES:
        raise ValueError(f"{path}.type 非法：{value['type']!r}")
    if "enum" in value and (not isinstance(value["enum"], list) or not value["enum"]):
        raise ValueError(f"{path}.enum 必须是非空列表")
    if "items" in value:
        _validate_property_schema(value["items"], f"{path}.items")


def validate_skill_parameters(parameters: dict) -> None:
    """严格校验 JSON Schema 入参（draft-07 子集）；非法即抛 ValueError。"""
    if not isinstance(parameters, dict):
        raise ValueError("parameters 必须是 JSON Schema 对象")
    unknown = set(parameters) - _TOP_LEVEL_KEYS
    if unknown:
        raise ValueError(f"parameters 含未知顶层键：{', '.join(sorted(unknown))}")
    if parameters.get("type") != "object":
        raise ValueError("parameters.type 必须为 \"object\"")
    properties = parameters.get("properties", {})
    if not isinstance(properties, dict):
        raise ValueError("parameters.properties 必须是对象")
    for key, schema in properties.items():
        _validate_property_schema(schema, f"parameters.properties.{key}")
    required = parameters.get("required", [])
    if not isinstance(required, list):
        raise ValueError("parameters.required 必须是数组")
    if len(set(required)) != len(required):
        raise ValueError("parameters.required 不能包含重复项")
    missing = [name for name in required if name not in properties]
    if missing:
        raise ValueError(f"parameters.required 引用不存在的属性：{', '.join(missing)}")
    if "additionalProperties" in parameters and not isinstance(parameters["additionalProperties"], bool):
        raise ValueError("parameters.additionalProperties 必须是布尔值")
    try:
        json.dumps(parameters)
    except (TypeError, ValueError) as exc:
        raise ValueError(f"parameters 必须可 JSON 序列化：{exc}") from exc


def validate_skill(skill: Skill) -> Skill:
    """注册即校验；任何写入型 Skill 一律拒绝。"""
    if not skill.read_only:
        raise SkillSecurityError(
            f"写入型 Skill 注册被拒绝：{skill.name!r}（仅允许只读流程规程，"
            "仓库脚本/自定义 Skill 一律按不可信代码隔离在沙箱内）"
        )
    if not _NAME_RE.fullmatch(skill.name):
        raise ValueError(f"Skill 名称非法（须 ^[a-z][a-z0-9-]{{0,63}}$）：{skill.name!r}")
    if not isinstance(skill.description, str) or not skill.description.strip():
        raise ValueError(f"Skill 说明不能为空：{skill.name!r}")
    if not isinstance(skill.content, str):
        raise ValueError(f"Skill 内容必须是纯文本：{skill.name!r}")
    validate_skill_parameters(skill.parameters)
    return skill


class SkillRegistry:
    """只读 Skill 注册表：注册即校验；名单按名称确定性排序。"""

    def __init__(self) -> None:
        self._skills: dict[str, Skill] = {}

    def register(self, skill: Skill) -> Skill:
        """登记单个 Skill；非法或写入型注册立即抛错。"""
        validate_skill(skill)
        if skill.name in self._skills:
            raise ValueError(f"Skill 重复注册：{skill.name!r}")
        self._skills[skill.name] = skill
        return skill

    def register_readonly(self, name: str, description: str, parameters: dict,
                          content: str = "") -> Skill:
        """便捷登记只读 Skill（read_only 恒为 True）。"""
        return self.register(Skill(name=name, description=description,
                                   parameters=parameters, content=content, read_only=True))

    def register_write_skill(self, *args, **kwargs) -> None:
        """写入型 Skill 注册通道：恒拒绝（fail-closed，不做任何登记）。"""
        raise SkillSecurityError(
            "写入型 Skill 注册被拒绝：AgentEngine 仅挂载经审查的只读流程规程"
        )

    def get(self, name: str) -> Skill:
        return self._skills[name]

    def list(self) -> tuple[Skill, ...]:
        """按名称确定性排序的全量名单（同一注册集合 → 同一顺序）。"""
        return tuple(self._skills[name] for name in sorted(self._skills))

    def names(self) -> tuple[str, ...]:
        return tuple(skill.name for skill in self.list())


__all__ = ["Skill", "SkillRegistry", "SkillSecurityError",
           "validate_skill", "validate_skill_parameters"]
