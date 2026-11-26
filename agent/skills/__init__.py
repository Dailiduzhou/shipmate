"""只读 Skill 注册表（拓扑 B，agent/AGENTS.md §三.3）。"""

from .builtin import build_default_registry, builtin_skills
from .registry import Skill, SkillRegistry, SkillSecurityError

__all__ = [
    "Skill", "SkillRegistry", "SkillSecurityError",
    "builtin_skills", "build_default_registry",
]
