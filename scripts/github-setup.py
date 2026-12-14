#!/usr/bin/env python3
"""github-setup.py — student-app / student-ops 双仓门禁一键配置与套餐硬预检。

契约（scripts/AGENTS.md §二.2）：
  1. team（默认）前置硬预检：调用 GitHub API 实测目标账号/组织在 student-ops 仓是否支持配置
     ``Environment required reviewers`` 与 ``prevent_self_review``；套餐或权限不支持
     （如个人免费私有仓）立即显式报错非零退出，**严禁静默降级为无审批发布**。
  2. 幂等配置：
     * student-app 与 student-ops 的 main 分支 Ruleset（禁直推/禁强推/禁删除、
       强制 PR 状态检查、新提交自动使旧 Review 失效、team 强制 CODEOWNERS 审查）；
     * team 配置 student-ops 的 production Environment 独立审批人列表 + prevent_self_review。
     * solo 无第二审批人，保留双仓 PR、CI、应用仓 Tag 禁建与运维仓清单发布。

用法：
    github-setup.py --mode solo --app-repo <o/r> --ops-repo <o/r>
    github-setup.py --self-test                                # 离线正负例回归（make self-check）
    github-setup.py --dry-run --app-repo <o/r> --ops-repo <o/r> \
        --approver <login> [--approver team:<org>/<slug>] ...   # 预检 + 打印计划，零写操作
    github-setup.py --app-repo <o/r> --ops-repo <o/r> \
        --approver <login> ...                                  # 正式幂等配置

鉴权：GITHUB_TOKEN 环境变量或 --token-file 指定文件读取（令牌不得进入 argv/日志）；
      需要 app/ops 两仓 admin 权限（fine-grained PAT：Administration + Environments 写，
      或 classic PAT repo scope）。

退出码：0 全部配置完成且通过复核；1 套餐/权限能力不支持或配置复核失败；
        2 用法/环境错误（令牌缺失、仓库不存在等）。
"""

from __future__ import annotations

import argparse
import json
import re
import sys
import time
import urllib.error
import urllib.request
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any, Dict, List, Optional, Tuple

API_BASE_DEFAULT = "https://api.github.com"
API_VERSION = "2022-11-28"
RULESET_NAME = "shipmate-main-protection"
TAG_RULESET_NAME = "shipmate-tag-protection"
PRODUCTION_ENV = "production"
CODEOWNER_CANDIDATES = ("CODEOWNERS", ".github/CODEOWNERS", "docs/CODEOWNERS")
REQUEST_TIMEOUT_S = 15


# ---------------------------------------------------------------------------
# 错误类型：一切网络与响应归类必须显式，绝不吞
# ---------------------------------------------------------------------------


class UsageError(Exception):
    """用法/环境错误（退出码 2）。"""


class CapabilityError(Exception):
    """套餐/权限能力不支持（退出码 1）：严禁降级为无审批发布。"""


class ApiError(Exception):
    """GitHub API 请求失败。"""

    def __init__(self, status: int, message: str, path: str):
        super().__init__(f"HTTP {status} {path}: {message}")
        self.status = status
        self.message = message
        self.path = path


# ---------------------------------------------------------------------------
# HTTP 客户端（纯标准库；令牌绝不进入日志/错误文本）。
# ---------------------------------------------------------------------------


class GitHubAPI:
    def __init__(self, token: str, api_base: str = API_BASE_DEFAULT):
        if not token or token.strip() != token or "\n" in token:
            raise UsageError("GITHUB_TOKEN 缺失或非法（不得含首尾空白/换行）")
        self.token = token.strip()
        self.base = api_base.rstrip("/")

    def request(self, method: str, path: str, body: Optional[Dict[str, Any]] = None) -> Any:
        url = f"{self.base}{path}"
        data = json.dumps(body).encode() if body is not None else None
        req = urllib.request.Request(url, data=data, method=method)
        req.add_header("Accept", "application/vnd.github+json")
        req.add_header("X-GitHub-Api-Version", API_VERSION)
        req.add_header("User-Agent", "shipmate-github-setup/1.0")
        req.add_header("Authorization", f"Bearer {self.token}")
        try:
            with urllib.request.urlopen(req, timeout=REQUEST_TIMEOUT_S) as resp:
                raw = resp.read().decode()
        except urllib.error.HTTPError as exc:
            raw = exc.read().decode(errors="replace")
            try:
                message = json.loads(raw).get("message", "")
            except ValueError:
                message = raw[:200]
            raise ApiError(exc.code, message, path) from exc
        except (urllib.error.URLError, TimeoutError) as exc:
            raise ApiError(0, f"网络不可达: {exc}", path) from exc
        if not raw:
            return None
        return json.loads(raw)

    def paginate(self, path: str) -> List[Dict[str, Any]]:
        out: List[Dict[str, Any]] = []
        page = 1
        while True:
            chunk = self.request("GET", f"{path}{'&' if '?' in path else '?'}per_page=100&page={page}")
            if not isinstance(chunk, list):
                raise ApiError(0, f"分页响应非列表: {path}", path)
            out.extend(chunk)
            if len(chunk) < 100:
                return out
            page += 1


# ---------------------------------------------------------------------------
# 纯逻辑层（--self-test 全量覆盖）
# ---------------------------------------------------------------------------


def build_ruleset_payload(status_checks: List[str], required_approvals: int) -> Dict[str, Any]:
    """构造 main 分支保护 Ruleset：
    - deletion：禁删除
    - non_fast_forward：禁强推
    - pull_request：禁直推（经 PR 才能合入）+ 新提交自动使旧 Review 失效 +
      team 强制 CODEOWNERS 与最后推送者以外的人批准，solo 固定 0 票
    - required_status_checks（可选）：强制 PR 状态检查通过（strict：落后须更新）
    字段名遵循 Repository Ruleset API，而非旧 Branch Protection API。
    """
    team = required_approvals > 0
    rules: List[Dict[str, Any]] = [
        {"type": "deletion"},
        {"type": "non_fast_forward"},
        {
            "type": "pull_request",
            "parameters": {
                "required_approving_review_count": required_approvals,
                "dismiss_stale_reviews_on_push": True,
                "require_code_owner_review": team,
                "require_last_push_approval": team,
                "required_review_thread_resolution": False,
            },
        },
    ]
    if status_checks:
        rules.append({
            "type": "required_status_checks",
            "parameters": {
                "strict_required_status_checks_policy": True,
                "required_status_checks": [{"context": check} for check in status_checks],
            },
        })
    return {
        "name": RULESET_NAME,
        "target": "branch",
        "enforcement": "active",
        "conditions": {"ref_name": {"include": ["refs/heads/main"], "exclude": []}},
        "rules": rules,
    }


def build_tag_ruleset_payload() -> Dict[str, Any]:
    """student-app 禁止创建 Tag；ops 的 Release Tag 不受影响。"""
    return {
        "name": TAG_RULESET_NAME,
        "target": "tag",
        "enforcement": "active",
        "conditions": {"ref_name": {"include": ["~ALL"], "exclude": []}},
        "rules": [{"type": "creation"}],
    }


def verify_tag_ruleset_response(payload: Dict[str, Any]) -> List[str]:
    problems: List[str] = []
    if payload.get("target") != "tag" or payload.get("enforcement") != "active":
        problems.append("Tag Ruleset target/enforcement 不符")
    ref_name = payload.get("conditions", {}).get("ref_name", {})
    if "~ALL" not in (ref_name.get("include") or []):
        problems.append("Tag Ruleset 未覆盖全部 Tag")
    if ref_name.get("exclude"):
        problems.append("Tag Ruleset exclude 必须为空，禁止留下建 Tag 通道")
    if "creation" not in {r.get("type") for r in payload.get("rules") or []}:
        problems.append("Tag Ruleset 缺少 creation 禁建规则")
    if payload.get("bypass_actors"):
        problems.append("Tag Ruleset 不得配置 bypass_actors")
    return problems


def verify_ruleset_response(
    payload: Dict[str, Any], expect_checks: List[str], expect_approvals: int = 1
) -> List[str]:
    """复核 GitHub 回传的 Ruleset；返回不一致清单（空即通过）。"""
    problems: List[str] = []
    if payload.get("enforcement") != "active":
        problems.append(f"enforcement={payload.get('enforcement')!r}（应为 active）")
    rules = payload.get("rules") or []
    types = {r.get("type") for r in rules}
    for need in ("deletion", "non_fast_forward", "pull_request"):
        if need not in types:
            problems.append(f"缺少规则 {need}")
    for r in rules:
        if r.get("type") != "pull_request":
            continue
        p = r.get("parameters") or {}
        if p.get("dismiss_stale_reviews_on_push") is not True:
            problems.append("dismiss_stale_reviews_on_push 未生效")
        team = expect_approvals > 0
        for key in ("require_code_owner_review", "require_last_push_approval"):
            if p.get(key) is not team:
                problems.append(f"{key} 未生效" if team else f"{key} 应为 False")
        approvals = p.get("required_approving_review_count")
        if type(approvals) is not int or approvals != expect_approvals:
            problems.append(
                f"required_approving_review_count={approvals!r}（应为 {expect_approvals}）")
        if p.get("required_review_thread_resolution") is not False:
            problems.append("required_review_thread_resolution 未保持 False")
    if expect_checks:
        for r in rules:
            if r.get("type") == "required_status_checks":
                parameters = r.get("parameters") or {}
                if parameters.get("strict_required_status_checks_policy") is not True:
                    problems.append("strict_required_status_checks_policy 未生效")
                got = {c.get("context") for c in
                       parameters.get("required_status_checks") or []}
                missing = set(expect_checks) - got
                if missing:
                    problems.append(f"状态检查缺失: {sorted(missing)}")
                break
        else:
            problems.append("缺少 required_status_checks 规则")
    return problems


def build_environment_payload(
    reviewers: List[Dict[str, Any]], wait_timer_s: int
) -> Dict[str, Any]:
    """production Environment：required reviewers（Users 或 Teams）+ prevent_self_review。"""
    payload: Dict[str, Any] = {"prevent_self_review": True, "can_admins_bypass": False}
    if reviewers:
        payload["reviewers"] = [
            {"type": r["type"], "id": r["id"]} for r in reviewers
        ]
    if wait_timer_s > 0:
        payload["wait_timer"] = int(wait_timer_s)
    return payload


def verify_environment_response(
    payload: Dict[str, Any], expect_ids: Optional[List[int]] = None
) -> List[str]:
    """复核 Environment：required_reviewers 存在且覆盖期望审批人；prevent_self_review 生效。"""
    problems: List[str] = []
    rules = payload.get("protection_rules") or []
    reviewer_rules = [r for r in rules if r.get("type") in ("required_reviewers", "required_reviewer")]
    got_ids: set = set()
    for r in reviewer_rules:
        for reviewer in r.get("reviewers") or []:
            m = reviewer.get("reviewer") or {}
            if isinstance(m, dict) and m.get("id") is not None:
                got_ids.add(m["id"])
    if expect_ids and set(expect_ids) - got_ids:
        problems.append(f"审批人未生效: 期望 {expect_ids} 实测 {sorted(got_ids)}")
    if expect_ids and not got_ids and expect_ids:
        problems.append("protection_rules 无任何 required_reviewer 条目")
    if reviewer_rules:
        if any(r.get("prevent_self_review") is not True for r in reviewer_rules):
            problems.append("prevent_self_review 未在 required_reviewers 规则中生效")
    elif payload.get("prevent_self_review") is not True:
        problems.append("prevent_self_review 未生效（响应未回传 True）")
    if payload.get("can_admins_bypass") is not False:
        problems.append("can_admins_bypass 未禁用（管理员不得绕过 production 审批）")
    return problems


def classify_environment_failure(status: int, message: str) -> str:
    """环境能力失败 → 明确的中文判定（不得静默降级）。"""
    m = (message or "").lower()
    if status in (402, 403) or "not available" in m or "upgrade" in m or "billing" in m:
        return (
            "当前仓库/套餐不支持 Environment required reviewers 或 prevent_self_review"
            "（个人免费私有仓典型形态）。禁止静默降级为无审批发布；"
            "请将 student-ops 置为 public，或升级至支持部署保护规则的套餐/组织。"
        )
    if status == 404:
        return "Environment API 不可达（仓库不存在或令牌无访问权）"
    if status == 422:
        return "Environment 配置负载被拒绝（审批人 ID 无效或字段不受支持）"
    return f"Environment 配置失败：HTTP {status} {message[:160]}"


def resolve_reviewer_spec(spec: str) -> Tuple[str, str]:
    """解析审批人规格：'login' → 用户；'team:<org>/<slug>' → 团队。返回 (kind, value)。"""
    if spec.startswith("team:"):
        rest = spec[len("team:"):]
        org, sep, slug = rest.partition("/")
        if not org or not sep or not slug:
            raise UsageError(f"团队规格非法（须为 team:<org>/<slug>）: {spec!r}")
        return "Team", f"{org}/{slug}"
    if not re.fullmatch(r"[A-Za-z0-9](?:[A-Za-z0-9]|-(?=[A-Za-z0-9])){0,38}", spec):
        raise UsageError(f"用户登录名非法: {spec!r}")
    return "User", spec


def upsert_decision(
    existing_rulesets: List[Dict[str, Any]], name: str = RULESET_NAME
) -> Optional[int]:
    """按名称定位既有 Ruleset：返回应更新的 id（None 表示需要新建）。"""
    for rs in existing_rulesets:
        if rs.get("name") == name:
            rid = rs.get("id")
            if rid is None:
                raise UsageError("Ruleset 缺失 id（GitHub 响应异常）")
            return int(rid)
    return None


def redact(text: str) -> str:
    """错误文本脱敏：绝不透出 Bearer 令牌形态内容。"""
    return re.sub(r"gh[pousr]_[A-Za-z0-9]{16,}", "gh***REDACTED***", text)


# ---------------------------------------------------------------------------
# 配置流程
# ---------------------------------------------------------------------------


@dataclass
class SetupResult:
    ok: bool
    steps: List[str] = field(default_factory=list)
    env_checked: bool = False
    app_ruleset_id: Optional[int] = None
    ops_ruleset_id: Optional[int] = None
    env_verified: bool = False
    app_ruleset_verified: bool = False
    ops_ruleset_verified: bool = False


def fetch_repo(api: GitHubAPI, full_name: str) -> Dict[str, Any]:
    repo = api.request("GET", f"/repos/{full_name}")
    if not isinstance(repo, dict) or repo.get("full_name", "").lower() != full_name.lower():
        raise UsageError(f"仓库不存在或不可访问（需 admin）：{full_name}")
    if not (repo.get("permissions") or {}).get("admin"):
        raise CapabilityError(f"令牌对 {full_name} 缺少 admin 权限（Ruleset/Environment 配置必需）")
    return repo


def check_codeowners_exists(api: GitHubAPI, full_name: str) -> Optional[str]:
    repo = api.request("GET", f"/repos/{full_name}")
    branch = repo.get("default_branch") or "main"
    tree_full = api.request("GET", f"/repos/{full_name}/git/trees/{branch}?recursive=1")  # 仓库规模可控，直接全量
    blobs = {t.get("path") for t in (tree_full or {}).get("tree") or []}
    for candidate in CODEOWNER_CANDIDATES:
        if candidate in blobs:
            return candidate
    return None


def configure_ruleset(
    api: GitHubAPI, full_name: str, status_checks: List[str], dry_run: bool, required_approvals: int
) -> Tuple[Optional[int], bool]:
    payload = build_ruleset_payload(status_checks, required_approvals)
    existing = api.paginate(f"/repos/{full_name}/rulesets")
    ruleset_id = upsert_decision(existing)
    if dry_run:
        if ruleset_id is None:
            print(f"PLAN[{full_name}]: 新建 Ruleset {RULESET_NAME}（main：禁直推/强推/删除 + PR 门禁）")
        else:
            print(f"PLAN[{full_name}]: 更新 Ruleset #{ruleset_id} 至目标形态")
        for rule in payload["rules"]:
            print(f"PLAN[{full_name}]:   rule {rule['type']}")
        return None, True
    if ruleset_id is None:
        resp = api.request("POST", f"/repos/{full_name}/rulesets", payload)
    else:
        resp = api.request("PUT", f"/repos/{full_name}/rulesets/{ruleset_id}", payload)
    rid = int(resp["id"])
    problems = verify_ruleset_response(resp, status_checks, required_approvals)
    if problems:
        raise CapabilityError(f"{full_name} Ruleset 配置复核失败: {'; '.join(problems)}")
    print(f"OK[{full_name}]: Ruleset #{rid} 已配置并复核通过")
    return rid, True


def configure_tag_ruleset(
    api: GitHubAPI, app_repo: str, dry_run: bool
) -> Tuple[Optional[int], bool]:
    payload = build_tag_ruleset_payload()
    existing = api.paginate(f"/repos/{app_repo}/rulesets")
    ruleset_id = upsert_decision(existing, TAG_RULESET_NAME)
    if dry_run:
        action = "更新" if ruleset_id is not None else "新建"
        print(f"PLAN[{app_repo}]: {action} Tag Ruleset {TAG_RULESET_NAME}（全部 Tag 禁建）")
        return None, True
    if ruleset_id is None:
        resp = api.request("POST", f"/repos/{app_repo}/rulesets", payload)
    else:
        resp = api.request("PUT", f"/repos/{app_repo}/rulesets/{ruleset_id}", payload)
    rid = int(resp["id"])
    problems = verify_tag_ruleset_response(resp)
    if problems:
        raise CapabilityError(f"{app_repo} Tag Ruleset 配置复核失败: {'; '.join(problems)}")
    print(f"OK[{app_repo}]: Tag Ruleset #{rid} 已配置并复核通过")
    return rid, True


def resolve_reviewers(api: GitHubAPI, specs: List[str]) -> List[Dict[str, Any]]:
    reviewers: List[Dict[str, Any]] = []
    seen: set = set()
    for spec in specs:
        kind, value = resolve_reviewer_spec(spec)
        if (kind, value) in seen:
            continue
        seen.add((kind, value))
        if kind == "User":
            user = api.request("GET", f"/users/{value}")
            if not isinstance(user, dict) or "id" not in user:
                raise UsageError(f"用户不存在: {value}")
            reviewers.append({"type": "User", "id": int(user["id"]), "login": value})
        else:
            org, slug = value.split("/")
            team = api.request("GET", f"/orgs/{org}/teams/{slug}")
            if not isinstance(team, dict) or "id" not in team:
                raise UsageError(f"团队不存在: {value}")
            reviewers.append({"type": "Team", "id": int(team["id"]), "slug": value})
    return reviewers


def configure_production_environment(
    api: GitHubAPI,
    ops_repo: str,
    reviewers: List[Dict[str, Any]],
    wait_timer_s: int,
    dry_run: bool,
) -> bool:
    """前置硬预检 + 幂等配置 production Environment。
    任何“套餐/权限不支持”信号立即 CapabilityError 非零退出（绝不无审批降级）。"""
    payload = build_environment_payload(reviewers, wait_timer_s)
    expect_ids = [r["id"] for r in reviewers]
    if dry_run:
        # 预检仍实测一次 GET：环境 API 至少可达；写能力留待正式执行判定
        api.request("GET", f"/repos/{ops_repo}/environments")
        print(f"PLAN[{ops_repo}]: production Environment reviewers={[r.get('login', r.get('slug')) for r in reviewers]}"
              f" prevent_self_review=True wait_timer={wait_timer_s}s")
        return True
    try:
        resp = api.request("PUT", f"/repos/{ops_repo}/environments/{PRODUCTION_ENV}", payload)
    except ApiError as exc:
        raise CapabilityError(classify_environment_failure(exc.status, exc.message)) from exc
    if not isinstance(resp, dict):
        raise CapabilityError(f"{ops_repo} Environment 响应异常（非 JSON 对象）")
    resp = api.request("GET", f"/repos/{ops_repo}/environments/{PRODUCTION_ENV}")
    problems = verify_environment_response(resp, expect_ids=expect_ids)
    if problems:
        raise CapabilityError(
            f"{ops_repo} #{PRODUCTION_ENV} Environment 复核失败: {'; '.join(problems)}"
            "（详见错误说明；严禁降级为无审批发布）"
        )
    print(f"OK[{ops_repo}]: #{PRODUCTION_ENV} required reviewers + prevent_self_review 已配置并复核通过")
    return True


def main(argv: Optional[List[str]] = None) -> int:
    parser = argparse.ArgumentParser(
        prog="github-setup.py",
        description="双仓 Ruleset 幂等配置 + production Environment 审批预检",
    )
    parser.add_argument("--app-repo", help="student-app 仓库（owner/name）")
    parser.add_argument("--ops-repo", help="student-ops 仓库（owner/name）")
    parser.add_argument("--mode", choices=["team", "solo"], default="team",
                        help="team 需要独立审批人（默认），solo 保留 PR 和 CI，无第二审批人")
    parser.add_argument("--approver", action="append", default=[],
                        help="独立审批人（用户 login，可重复；或 team:<org>/<slug>）")
    parser.add_argument("--app-status-check", action="append", default=[],
                        help="student-app 必过状态检查（可重复；默认 pr-checks）")
    parser.add_argument("--ops-status-check", action="append", default=[],
                        help="student-ops 必过状态检查（可重复；默认无）")
    parser.add_argument("--wait-timer", type=int, default=0,
                        help="production 部署等待计时器（秒，默认 0）")
    parser.add_argument("--required-approvals", type=int, default=1,
                        help="team 的 main 分支 PR 必需批准人数（默认 1，solo 固定 0）")
    parser.add_argument("--token-file", type=Path, help="GitHub 令牌文件（或环境变量 GITHUB_TOKEN）")
    parser.add_argument("--api-base", default=API_BASE_DEFAULT, help="GitHub API base（GHE 自定义）")
    parser.add_argument("--dry-run", action="store_true", help="预检 + 打印计划（零写操作）")
    parser.add_argument("--self-test", action="store_true", help="离线正负例回归（不需要网络/令牌）")
    args = parser.parse_args(argv)

    if args.self_test:
        return self_test()

    if not args.app_repo or not args.ops_repo:
        parser.print_usage(sys.stderr)
        print("github-setup.py: 需要 --app-repo 与 --ops-repo（或 --self-test）", file=sys.stderr)
        return 2
    for name in (args.app_repo, args.ops_repo):
        if "/" not in name or len(name.split("/")) != 2:
            print(f"github-setup.py: 仓库参数须为 owner/name: {name!r}", file=sys.stderr)
            return 2
    team = args.mode == "team"
    if not team and args.approver:
        print("github-setup.py: --approver 仅适用于 --mode team，不能与 --mode solo 同用", file=sys.stderr)
        return 2
    if team and not args.approver:
        print("github-setup.py: 至少一名独立审批人（--approver，可重复）", file=sys.stderr)
        return 2
    if team and args.required_approvals < 1:
        print("github-setup.py: --required-approvals 至少为 1", file=sys.stderr)
        return 2

    approvals = args.required_approvals if team else 0
    if not team:
        print("MODE[solo]: 无第二审批人门禁，仍强制 PR 工作流、CI 检查、应用仓 Tag 禁建及运维仓 manifest 发布。")

    token = None
    if args.token_file is not None:
        if not args.token_file.is_file():
            print(f"github-setup.py: 令牌文件不存在: {args.token_file}", file=sys.stderr)
            return 2
        token = args.token_file.read_text(encoding="utf-8").strip()
    else:
        import os
        token = os.environ.get("GITHUB_TOKEN", "").strip() or None
    if not token:
        print("github-setup.py: 缺少 GITHUB_TOKEN（或 --token-file）", file=sys.stderr)
        return 2

    api = GitHubAPI(token, args.api_base)
    app_checks = args.app_status_check or ["pr-checks"]
    ops_checks = list(args.ops_status_check)

    try:
        app_repo = fetch_repo(api, args.app_repo)
        ops_repo = fetch_repo(api, args.ops_repo)
        print(f"connected: {app_repo['full_name']} / {ops_repo['full_name']} "
              f"(owner type: {ops_repo['owner']['type']})")

        reviewers = []
        if team:
            # —— CODEOWNERS 必备预检（require_code_owner_review 需其真实存在才非空转）——
            for repo_name in (args.app_repo, args.ops_repo):
                path = check_codeowners_exists(api, repo_name)
                if path is None:
                    raise CapabilityError(
                        f"{repo_name} 缺少 CODEOWNERS 文件（{list(CODEOWNER_CANDIDATES)} 均未发现）："
                        "require_code_owner_review 将空转，须先提交 CODEOWNERS 再配置门禁"
                    )
                print(f"preflight[{repo_name}]: CODEOWNERS @ {path}")

            # —— 前置硬预检 + production Environment 配置（先于一切 Ruleset 写操作）——
            reviewers = resolve_reviewers(api, args.approver)
            if len(reviewers) < 2:
                print("WARN: 独立审批人少于 2 人：单点不可用，建议至少配置两名", file=sys.stderr)
            configure_production_environment(api, args.ops_repo, reviewers, args.wait_timer, args.dry_run)

        # —— Rulesets（幂等 upsert + 回读复核）——
        configure_ruleset(api, args.app_repo, app_checks, args.dry_run, approvals)
        configure_tag_ruleset(api, args.app_repo, args.dry_run)
        configure_ruleset(api, args.ops_repo, ops_checks, args.dry_run, approvals)

    except CapabilityError as exc:
        print(f"github-setup.py: FATAL {redact(str(exc))}", file=sys.stderr)
        return 1
    except ApiError as exc:
        print(f"github-setup.py: FATAL {redact(str(exc))}", file=sys.stderr)
        return 1
    except UsageError as exc:
        print(f"github-setup.py: USAGE {redact(str(exc))}", file=sys.stderr)
        return 2

    summary = {
        "ok": True,
        "dry_run": args.dry_run,
        "ruleset": RULESET_NAME,
        "tag_ruleset": TAG_RULESET_NAME,
        "mode": args.mode,
        "environment": PRODUCTION_ENV if team else None,
        "app_repo": args.app_repo,
        "ops_repo": args.ops_repo,
        "approvers": [r.get("login", r.get("slug")) for r in (reviewers or [])],
        "app_status_checks": app_checks,
        "ops_status_checks": ops_checks,
        "prevent_self_review": team,
        "timestamp_utc": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
    }
    print(json.dumps(summary, ensure_ascii=False, sort_keys=True))
    return 0


# ---------------------------------------------------------------------------
# --self-test：离线正负例回归
# ---------------------------------------------------------------------------


def self_test() -> int:
    import tempfile

    cases_passed = 0
    cases_total = 0

    def check(name: str, fn) -> None:
        nonlocal cases_passed, cases_total
        cases_total += 1
        try:
            ok, detail = fn()
        except Exception as exc:  # 任何夹具异常都算用例失败
            ok, detail = False, f"raised {exc!r}"
        cases_passed += 1 if ok else 0
        print(f"  {'PASS' if ok else 'FAIL'} {name}" + (f" — {detail}" if detail and not ok else ""))

    # 1) Ruleset 载荷构形
    def payload_with_checks():
        p = build_ruleset_payload(["ci-a"], 1)
        types = [r["type"] for r in p["rules"]]
        ok = (
            types == ["deletion", "non_fast_forward", "pull_request", "required_status_checks"]
            and p["conditions"]["ref_name"]["include"] == ["refs/heads/main"]
            and p["enforcement"] == "active"
            and p["rules"][2]["parameters"]["dismiss_stale_reviews_on_push"] is True
            and p["rules"][2]["parameters"]["required_review_thread_resolution"] is False
            and p["rules"][3]["parameters"]["strict_required_status_checks_policy"] is True
            and p["rules"][3]["parameters"]["required_status_checks"] == [{"context": "ci-a"}]
        )
        return ok, json.dumps(p)

    def payload_without_checks():
        p = build_ruleset_payload([], 2)
        ok = all(r["type"] != "required_status_checks" for r in p["rules"]) \
            and p["rules"][2]["parameters"]["required_approving_review_count"] == 2
        return ok, json.dumps(p)

    def tag_payload():
        p = build_tag_ruleset_payload()
        return (p["target"] == "tag" and p["conditions"]["ref_name"]["include"] == ["~ALL"]
                and p["rules"] == [{"type": "creation"}]
                and verify_tag_ruleset_response(p) == []), json.dumps(p)

    def tag_verify_drift():
        p = build_tag_ruleset_payload()
        p["rules"] = []
        p["bypass_actors"] = [{"actor_id": 5961595}]
        p["conditions"]["ref_name"]["exclude"] = ["refs/tags/allowed-*"]
        problems = verify_tag_ruleset_response(p)
        return (any("creation" in x for x in problems)
                and any("bypass" in x for x in problems)
                and any("exclude" in x for x in problems)), str(problems)

    check("ruleset payload with checks", payload_with_checks)
    check("ruleset payload without checks", payload_without_checks)
    check("tag ruleset payload", tag_payload)
    check("tag ruleset verify drift", tag_verify_drift)

    # 2) Ruleset 回读复核
    def verify_ok():
        p = build_ruleset_payload(["ci-a"], 1)
        return verify_ruleset_response(p, ["ci-a"]) == [], ""

    def verify_missing_rules():
        p = build_ruleset_payload(["ci-a"], 1)
        p["rules"] = [r for r in p["rules"] if r["type"] != "deletion"]
        problems = verify_ruleset_response(p, ["ci-a"])
        return len(problems) == 1 and "deletion" in problems[0], str(problems)

    def verify_enforcement_not_active():
        p = build_ruleset_payload([], 1)
        p["enforcement"] = "disabled"
        problems = verify_ruleset_response(p, [])
        return problems and "enforcement" in problems[0], str(problems)

    def verify_checks_rule_missing():
        p = build_ruleset_payload(["x"], 1)
        p["rules"] = [r for r in p["rules"] if r["type"] != "required_status_checks"]
        problems = verify_ruleset_response(p, ["x"])
        return any("required_status_checks" in x for x in problems), str(problems)

    def verify_checks_context_missing():
        p = build_ruleset_payload(["x", "y"], 1)
        for r in p["rules"]:
            if r["type"] == "required_status_checks":
                r["parameters"]["required_status_checks"] = [{"context": "x"}]
        problems = verify_ruleset_response(p, ["x", "y"])
        return any("状态检查缺失" in x for x in problems), str(problems)

    def verify_approval_count_drift():
        for value in (None, 0, 2):
            p = build_ruleset_payload([], 1)
            p["rules"][2]["parameters"]["required_approving_review_count"] = value
            if not any("required_approving_review_count" in x
                       for x in verify_ruleset_response(p, [])):
                return False, f"approval drift accepted: {value!r}"
        return True, ""

    def verify_strict_policy_drift():
        for value in (False, None):
            p = build_ruleset_payload(["x"], 1)
            p["rules"][3]["parameters"]["strict_required_status_checks_policy"] = value
            if not any("strict_required_status_checks_policy" in x
                       for x in verify_ruleset_response(p, ["x"])):
                return False, f"strict drift accepted: {value!r}"
        return True, ""

    def verify_thread_resolution_drift():
        for value in (True, None):
            p = build_ruleset_payload([], 1)
            p["rules"][2]["parameters"]["required_review_thread_resolution"] = value
            if not any("required_review_thread_resolution" in x
                       for x in verify_ruleset_response(p, [])):
                return False, f"thread resolution drift accepted: {value!r}"
        return True, ""

    check("ruleset verify ok", verify_ok)
    check("ruleset verify missing rule", verify_missing_rules)
    check("ruleset verify enforcement", verify_enforcement_not_active)
    check("ruleset verify checks rule missing", verify_checks_rule_missing)
    check("ruleset verify checks context missing", verify_checks_context_missing)
    check("ruleset verify approval count drift", verify_approval_count_drift)
    check("ruleset verify strict policy drift", verify_strict_policy_drift)
    check("ruleset verify thread resolution drift", verify_thread_resolution_drift)

    # 3) Environment 载荷与复核
    def env_payload():
        p = build_environment_payload([{"type": "User", "id": 7, "login": "a"},
                                       {"type": "Team", "id": 9, "slug": "t"}], 30)
        return (p["reviewers"] == [{"type": "User", "id": 7}, {"type": "Team", "id": 9}]
                and p["prevent_self_review"] is True and p["can_admins_bypass"] is False
                and p["wait_timer"] == 30), json.dumps(p)

    def env_payload_no_timer():
        p = build_environment_payload([], 0)
        return ("wait_timer" not in p and "reviewers" not in p
                and p["can_admins_bypass"] is False), json.dumps(p)

    def env_verify_ok():
        resp = {"can_admins_bypass": False,
                "protection_rules": [
                    {"type": "required_reviewers", "prevent_self_review": True,
                     "reviewers": [{"type": "User", "reviewer": {"id": 7, "login": "a"}}]}]}
        return verify_environment_response(resp, expect_ids=[7]) == [], ""

    def env_verify_self_review_off():
        resp = {"prevent_self_review": True, "can_admins_bypass": True,
                "protection_rules": [
                    {"type": "required_reviewers", "prevent_self_review": False,
                     "reviewers": [{"type": "User", "reviewer": {"id": 7, "login": "a"}}]}]}
        problems = verify_environment_response(resp, expect_ids=[7])
        return any("prevent_self_review" in x for x in problems) \
            and any("can_admins_bypass" in x for x in problems), str(problems)

    check("env payload", env_payload)
    check("env payload no timer", env_payload_no_timer)
    check("env verify ok", env_verify_ok)
    check("env verify self-review off + missing reviewer", env_verify_self_review_off)

    # 4) 能力失败分类（套餐不支持 → 明确语义；绝不静默降级）
    def classify_free_plan():
        msg = classify_environment_failure(403, "Deployment protection rules are not available for this repository")
        ok = "不支持" in msg and "静默降级" in msg
        return ok, msg

    def classify_404():
        msg = classify_environment_failure(404, "Not Found")
        return "不可达" in msg, msg

    def classify_422():
        msg = classify_environment_failure(422, "Reviewers invalid")
        return "负载被拒绝" in msg, msg

    check("classify free-plan 403", classify_free_plan)
    check("classify 404", classify_404)
    check("classify 422", classify_422)

    # 5) 审批人规格解析
    def resolve_user():
        return resolve_reviewer_spec("alice") == ("User", "alice"), ""

    def resolve_team():
        return resolve_reviewer_spec("team:acme/devs") == ("Team", "acme/devs"), ""

    def resolve_bad_team():
        try:
            resolve_reviewer_spec("team:acme")
        except UsageError:
            return True, ""
        return False, "team:acme 未被拒绝"

    def resolve_bad_login():
        try:
            resolve_reviewer_spec("bad user!")
        except UsageError:
            return True, ""
        return False, "非法 login 未被拒绝"

    check("resolve user", resolve_user)
    check("resolve team", resolve_team)
    check("resolve bad team rejected", resolve_bad_team)
    check("resolve bad login rejected", resolve_bad_login)

    # 6) Ruleset upsert 决策
    def upsert_found():
        rs = [{"name": RULESET_NAME, "id": 42}, {"name": "other", "id": 1}]
        return upsert_decision(rs) == 42, ""

    def upsert_create():
        return upsert_decision([]) is None, ""

    check("upsert found existing", upsert_found)
    check("upsert create new", upsert_create)

    # 7) 令牌脱敏（错误文本绝不透出令牌）
    def redact_token():
        secret = "ghp_abcdefghijklmnopqrstuvwx"
        out = redact(f"boom {secret} tail")
        return secret not in out and "REDACTED" in out, out

    check("token redaction", redact_token)

    # 8) 令牌校验与 API 客户端安全头
    def token_validation():
        try:
            GitHubAPI("  spaced  \n")
        except UsageError:
            return True, ""
        return False, "合法拒绝缺失"

    def api_requires_token():
        try:
            GitHubAPI("")
        except UsageError:
            return True, ""
        return False, "空令牌未被拒绝"

    check("GitHubAPI rejects whitespace token", token_validation)
    check("GitHubAPI rejects empty token", api_requires_token)

    # 9) 完整 dry-run 调用路径：模拟 API，覆盖仓库、Tree、审批人、Environment 与分页 GET。
    def dry_run_api_methods(mode="team"):
        import contextlib
        import io
        import urllib.parse

        calls = []
        original_urlopen = urllib.request.urlopen

        class FakeResponse:
            def __init__(self, payload):
                self.payload = json.dumps(payload).encode()

            def __enter__(self):
                return self

            def __exit__(self, *args):
                return False

            def read(self):
                return self.payload

        def fake_urlopen(req, timeout):
            parsed = urllib.parse.urlsplit(req.full_url)
            path = parsed.path + (("?" + parsed.query) if parsed.query else "")
            calls.append((req.get_method(), path))
            if path in ("/repos/acme/app", "/repos/acme/ops"):
                name = path.rsplit("/", 1)[-1]
                return FakeResponse({"full_name": f"acme/{name}", "default_branch": "main",
                                     "permissions": {"admin": True}, "owner": {"type": "Organization"}})
            if path in ("/repos/acme/app/git/trees/main?recursive=1",
                        "/repos/acme/ops/git/trees/main?recursive=1"):
                return FakeResponse({"tree": [{"path": ".github/CODEOWNERS"}]})
            if path == "/users/alice":
                return FakeResponse({"id": 7, "login": "alice"})
            if path == "/orgs/acme/teams/devs":
                return FakeResponse({"id": 9, "slug": "devs"})
            if path == "/repos/acme/ops/environments":
                return FakeResponse({"environments": []})
            if path in ("/repos/acme/app/rulesets?per_page=100&page=1",
                        "/repos/acme/ops/rulesets?per_page=100&page=1"):
                return FakeResponse([])
            raise AssertionError(f"unexpected API path: {path}")

        try:
            urllib.request.urlopen = fake_urlopen
            with tempfile.TemporaryDirectory() as tmp:
                token_file = Path(tmp) / "token"
                token_file.write_text("offline-test-token", encoding="utf-8")
                options = (["--mode", "solo", "--ops-status-check", "ops-ci"] if mode == "solo" else
                           ["--approver", "alice", "--approver", "team:acme/devs"])
                with contextlib.redirect_stdout(io.StringIO()) as output:
                    rc = main(["--dry-run", "--app-repo", "acme/app", "--ops-repo", "acme/ops",
                               *options, "--token-file", str(token_file)])
        finally:
            urllib.request.urlopen = original_urlopen
        if mode == "solo":
            lines = output.getvalue().splitlines()
            summary = json.loads(lines[-1])
            expected_calls = [
                ("GET", "/repos/acme/app"),
                ("GET", "/repos/acme/ops"),
                ("GET", "/repos/acme/app/rulesets?per_page=100&page=1"),
                ("GET", "/repos/acme/app/rulesets?per_page=100&page=1"),
                ("GET", "/repos/acme/ops/rulesets?per_page=100&page=1"),
            ]
            ok = (rc == 0 and calls == expected_calls and lines[0].startswith("MODE[solo]:")
                  and summary["mode"] == "solo" and summary["environment"] is None
                  and summary["prevent_self_review"] is False and summary["approvers"] == []
                  and summary["app_status_checks"] == ["pr-checks"]
                  and summary["ops_status_checks"] == ["ops-ci"]
                  and summary["tag_ruleset"] == TAG_RULESET_NAME)
            return ok, repr((calls, summary))
        expected = {
            "/repos/acme/app/git/trees/main?recursive=1",
            "/repos/acme/ops/git/trees/main?recursive=1",
            "/users/alice",
            "/orgs/acme/teams/devs",
            "/repos/acme/ops/environments",
            "/repos/acme/app/rulesets?per_page=100&page=1",
            "/repos/acme/ops/rulesets?per_page=100&page=1",
        }
        got_paths = {path for method, path in calls}
        ok = rc == 0 and expected <= got_paths and all(method == "GET" for method, path in calls)
        return ok, repr(calls)

    check("dry-run API call paths use explicit GET", dry_run_api_methods)

    def solo_payload():
        payload = build_ruleset_payload(["ci-a"], 0)
        rules = {r["type"]: r.get("parameters") for r in payload["rules"]}
        ok = (set(rules) == {"deletion", "non_fast_forward", "pull_request", "required_status_checks"}
              and rules["pull_request"] == {
                  "required_approving_review_count": 0,
                  "dismiss_stale_reviews_on_push": True,
                  "require_code_owner_review": False,
                  "require_last_push_approval": False,
                  "required_review_thread_resolution": False,
              } and rules["required_status_checks"] == {
                  "strict_required_status_checks_policy": True,
                  "required_status_checks": [{"context": "ci-a"}],
              })
        return ok, repr(payload)

    def solo_verify():
        payload = build_ruleset_payload(["ci-a"], 0)
        if verify_ruleset_response(payload, ["ci-a"], 0) or not verify_ruleset_response(payload, ["ci-a"]):
            return False, "solo/team response mismatch"
        for key, value in (("required_approving_review_count", 1), ("require_code_owner_review", True),
                           ("require_last_push_approval", True), ("dismiss_stale_reviews_on_push", False)):
            payload = build_ruleset_payload(["ci-a"], 0)
            payload["rules"][2]["parameters"][key] = value
            if not verify_ruleset_response(payload, ["ci-a"], 0):
                return False, f"accepted drift: {key}"
        return True, ""

    def solo_rejects_approver():
        import contextlib
        import io
        with contextlib.redirect_stderr(io.StringIO()) as err:
            rc = main(["--app-repo", "acme/app", "--ops-repo", "acme/ops", "--mode", "solo",
                       "--approver", "x", "--dry-run"])
        return rc == 2 and "--mode team" in err.getvalue(), err.getvalue()

    check("solo ruleset payload", solo_payload)
    check("solo ruleset verification and drift", solo_verify)
    check("solo rejects --approver", solo_rejects_approver)
    check("solo dry-run API call sequence", lambda: dry_run_api_methods("solo"))

    print(f"github-setup self-test: {cases_passed}/{cases_total} passed")
    return 0 if cases_passed == cases_total else 1


if __name__ == "__main__":
    try:
        sys.exit(main())
    except KeyboardInterrupt:
        print("github-setup.py: 中断", file=sys.stderr)
        sys.exit(130)
