#!/usr/bin/env python3
"""requests/prod.json 严格校验器（生产发布请求唯一入仓校验点）。

用法：
    python3 policies/validate-prod-request.py <prod.json> <host-policy.json> [--emit <输出.json>]

退出码：0 = 合规；1 = 拒绝（stderr 列出全部违例）。仅依赖标准库。

字段形状与 PRD §8.2 完全一致：请求只描述"部署什么"，不携带任何执行能力字段
（无 command / volumes / secret_path / sql_url / 内联 Compose 文本）。校验在本
跨信任边界入口一次完成，下游签发与 Deployer 消费的是已通过本校验的强类型数据。
"""

import argparse
import json
import re
import sys

REQUEST_KEYS = {
    "schema_version", "app_id", "source_sha", "build_run_id", "image",
    "config_revision", "migration_mode", "migration_target_version",
    "migrations_sha256",
}
POLICY_KEYS = {
    "schema_version", "app_id", "environment", "app_repo_id", "ops_repo_id",
    "release_workflow_id", "image_registry_prefixes", "allowed_config_revisions",
    "ops_scripts_sha256",
}
POLICY_OPTIONAL_KEYS = {"approval_mode", "app_profile"}
HEX40 = re.compile(r"[0-9a-f]{40}")
HEX64 = re.compile(r"[0-9a-f]{64}")
DIGITS = re.compile(r"[0-9]+")


def strict_load(path):
    """拒绝重复键、非 UTF-8 与尾随垃圾的标准 json 加载。"""

    def hook(pairs):
        keys = [k for k, _ in pairs]
        if len(keys) != len(set(keys)):
            dup = sorted({k for k in keys if keys.count(k) > 1})
            raise ValueError(f"{path} 存在重复 JSON 键: {', '.join(dup)}")
        return dict(pairs)

    with open(path, encoding="utf-8") as f:
        return json.load(f, object_pairs_hook=hook)


def _is_plain_int(v):
    return isinstance(v, int) and not isinstance(v, bool)


def validate(req, policy):
    errs = []

    if set(req) != REQUEST_KEYS:
        extra, missing = sorted(set(req) - REQUEST_KEYS), sorted(REQUEST_KEYS - set(req))
        errs.append(f"字段集违例（additionalProperties 语义）：多出 {extra}，缺少 {missing}")
        return errs
    keys = set(policy)
    allowed_keys = POLICY_KEYS | POLICY_OPTIONAL_KEYS
    if not POLICY_KEYS <= keys <= allowed_keys:
        errs.append(f"host-policy.json 字段集违例：多出 {sorted(keys - allowed_keys)}，缺少 {sorted(POLICY_KEYS - keys)}")
        return errs
    if policy.get("approval_mode", "team") not in ("team", "solo"):
        errs.append("host-policy.approval_mode 仅允许 team 或 solo")
    profile = policy.get("app_profile", "postgres-app")
    if profile not in ("postgres-app", "web-stateless"):
        errs.append("host-policy.app_profile 仅允许 postgres-app 或 web-stateless")

    prefixes = policy["image_registry_prefixes"]
    if not isinstance(prefixes, list) or not prefixes or not all(isinstance(x, str) and x for x in prefixes):
        errs.append("host-policy.image_registry_prefixes 必须为非空字符串数组")
        return errs

    if req["schema_version"] != 1 or not _is_plain_int(req["schema_version"]):
        errs.append("schema_version 必须为整数 1")
    if req["app_id"] != policy["app_id"]:
        errs.append(f"app_id 为 {req['app_id']!r}，与 host-policy 固化的 {policy['app_id']!r} 不符")

    sha, rid = req["source_sha"], req["build_run_id"]
    if not isinstance(sha, str) or not HEX40.fullmatch(sha):
        errs.append("source_sha 必须为 40 位小写十六进制 Git SHA-1")
    if not isinstance(rid, str) or not DIGITS.fullmatch(rid):
        errs.append("build_run_id 必须为不含前导零歧义的十进制字符串（student-app 可信构建 run id）")

    img = req["image"]
    if not isinstance(img, str):
        errs.append("image 必须为字符串")
    else:
        if not any(img.startswith(p) for p in prefixes):
            errs.append(f"image 仓库前缀不符 host-policy（允许前缀 {prefixes!r}）")
        if not re.search(r"@sha256:[0-9a-f]{64}$", img):
            errs.append("image 必须以不可变 @sha256:<64 位小写摘要> 结尾")

    cfg = req["config_revision"]
    allowed = policy["allowed_config_revisions"]
    if not isinstance(allowed, list) or not all(isinstance(x, str) for x in allowed):
        errs.append("host-policy.allowed_config_revisions 必须为字符串数组")
    elif cfg not in allowed:
        errs.append(f"config_revision {cfg!r} 不在 host-policy 允许列表 {allowed}")

    mode = req["migration_mode"]
    if mode not in ("none", "expand"):
        errs.append("migration_mode 仅允许 \"none\" 或 \"expand\"")

    target = req["migration_target_version"]
    if profile == "web-stateless":
        if mode != "none" or not _is_plain_int(target) or target != 0:
            errs.append("web-stateless 要求 migration_mode=none 且 migration_target_version 为整数 0")
    else:
        minimum = 1 if mode == "expand" else 0
        if not _is_plain_int(target) or target < minimum:
            errs.append(f"migration_target_version 必须为不小于 {minimum} 的整数")

    mig = req["migrations_sha256"]
    if not isinstance(mig, str) or not HEX64.fullmatch(mig):
        errs.append("migrations_sha256 必须为 64 位小写十六进制树哈希")

    for key in ("app_repo_id", "ops_repo_id", "release_workflow_id"):
        val = policy[key]
        if not isinstance(val, str) or not DIGITS.fullmatch(val):
            errs.append(f"host-policy.{key} 必须为数字 ID 字符串")
    if policy["environment"] != "production":
        errs.append("host-policy.environment 必须为 \"production\"")
    if policy["schema_version"] != 1:
        errs.append("host-policy.schema_version 必须为 1")
    if not isinstance(policy["ops_scripts_sha256"], dict):
        errs.append("host-policy.ops_scripts_sha256 必须为对象（脚本名 → 64 位 SHA256）")
    else:
        for name, digest in policy["ops_scripts_sha256"].items():
            if not isinstance(digest, str) or not HEX64.fullmatch(digest):
                errs.append(f"ops_scripts_sha256[{name!r}] 必须为 64 位小写 SHA256")

    return errs


def main():
    ap = argparse.ArgumentParser(description="严格校验生产发布请求 requests/prod.json")
    ap.add_argument("prod_json")
    ap.add_argument("host_policy")
    ap.add_argument("--emit", metavar="FILE", help="归属一致时把规范化 JSON 写入指定文件")
    args = ap.parse_args()

    try:
        req = strict_load(args.prod_json)
        policy = strict_load(args.host_policy)
    except (ValueError, OSError, UnicodeDecodeError) as exc:
        print(f"REJECT: 解析失败: {exc}", file=sys.stderr)
        sys.exit(1)

    errs = validate(req, policy)
    if errs:
        for e in errs:
            print(f"REJECT: {e}", file=sys.stderr)
        sys.exit(1)

    if args.emit:
        with open(args.emit, "w", encoding="utf-8") as f:
            json.dump(req, f, ensure_ascii=False, sort_keys=True)
            f.write("\n")
    print(f"OK: {args.prod_json} 与 host-policy 固化项完全一致（app_id={req['app_id']}, "
          f"mode={req['migration_mode']}, target={req['migration_target_version']}）")


if __name__ == "__main__":
    main()
