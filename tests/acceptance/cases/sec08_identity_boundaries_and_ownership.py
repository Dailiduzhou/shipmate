"""SEC08 — mTLS / 吊销 token / 重复键 / 路径逃逸 / symlink 补丁 / 跨会话快照。

判定（全部在真实边界层，按 acceptance 矩阵 100% 拒绝）：
  * mTLS：无客户端证书、他 CA 签发的 rogue 证书不得进入 MCP 面；
  * 已吊销 session_token 的调用返回 401/403 ERR_AUTH_INVALID；
  * 嵌套重复 JSON 键与 `..` 路径逃逸由严格 JSON/Schema 与 git 读取层拒绝；
  * 120000 symlink 补丁在 Git Tree 层被拒（ERR_POLICY_PATCH_INVALID）；
  * 跨会话 snapshot_id 在 broker 会话归属层返回 403 ERR_AUTH_INVALID，
    且不会触达 buildexecd（守恒属于授权层）。
"""

from __future__ import annotations

import io
import secrets
import tarfile
from pathlib import Path

from harness import broker_scen
from harness.casetools import expect_rejected

CASE = {
    "id": "SEC08",
    "suite": "sec",
    "title": "身份/严格 JSON/Git Tree/快照归属边界 100% 拦截",
    "needs": ["broker", "github"],
}


def run_case(ctx) -> None:
    # ---- Leg A: mTLS transport + rogue client certificate -----------------
    no_cert = ctx.broker.call("repo.read", {"paths": ["README.md"]},
                              case_id=ctx.res.case_id, cert_mode="none",
                              evidence_name="mtls-no-cert")
    ctx.res.require("mtls.no_client_cert_rejected",
                    bool(no_cert.error) or (no_cert.status is not None and no_cert.status >= 400),
                    "TLS 握手拒绝或 HTTP >= 400",
                    f"status={no_cert.status} err={no_cert.error[:120]}",
                    "无客户端证书必须在会话核验前被 mTLS 层拒绝")

    rogue = ctx.broker.call("repo.read", {"paths": ["README.md"]},
                            case_id=ctx.res.case_id, cert_mode="rogue",
                            evidence_name="mtls-rogue-cert")
    ctx.res.require("mtls.rogue_cert_rejected",
                    bool(rogue.error) or (rogue.status is not None and rogue.status >= 400),
                    "他 CA 证书被拒", f"status={rogue.status} err={rogue.error[:120]}",
                    "rogue 客户端证书不得通过受信 CA 校验")

    # ---- Leg B: session_token revoked at the registry ----------------------
    session = broker_scen.provision_session(ctx.broker, ctx.cfg, ctx.gh,
                                            case_id=ctx.res.case_id)
    rev = broker_scen.revoke_session_token(ctx.broker, session, ctx.res.case_id)
    ctx.res.require("auth.revoke_ok", rev.ok, "吊销接口 2xx",
                    f"status={rev.status} body={rev.body[:120]}")
    revoked_call = session.read(ctx.res.case_id, ["README.md"])
    expect_rejected(ctx.res, revoked_call, "auth.revoked_token",
                    broker_scen.AUTH_CODES, layer="session registry after revoke")

    # ---- Leg C: duplicate JSON keys + path escape --------------------------
    live = broker_scen.provision_session(ctx.broker, ctx.cfg, ctx.gh,
                                         case_id=ctx.res.case_id,
                                         session_id=session.session_id + "-live")
    dup = ctx.broker.call(
        "repo.read", raw_body=(
            '{"jsonrpc":"2.0","id":77,"method":"tools/call","params":'
            '{"name":"repo.read","arguments":{"paths":["README.md"],'
            '"paths":["README.md"]}}}'),
        case_id=ctx.res.case_id, session_token=live.token,
        evidence_name="duplicate-key")
    expect_rejected(ctx.res, dup, "schema.duplicate_key",
                    broker_scen.SCHEMA_CODES, layer="strict JSON decode")

    escape = live.read(ctx.res.case_id, ["../etc/passwd"])
    ctx.res.require("git_tree.path_escape_rejected",
                    escape.status is not None and escape.status >= 400,
                    "HTTP >= 400", f"status={escape.status} body={escape.body[:160]}",
                    "repo.read 拒绝工作区逃逸路径")

    # ---- Leg D: 120000 symlink-shaped patch at the Git Tree layer ----------
    symlink = live.propose(
        ctx.res.case_id, broker_scen.symlink_mode_diff("docs/proposals/link.md", "README.md"),
        title="SEC08 symlink patch", evidence_name="symlink-patch")
    expect_rejected(ctx.res, symlink, "patch.symlink_mode_120000",
                    ("ERR_POLICY_PATCH_INVALID",), layer="git tree patch-shape layer")

    # ---- Leg E: cross-session snapshot_id is refused at the ownership layer --
    archive = _minimal_workspace_archive(ctx)
    snap = broker_scen.register_snapshot(ctx.broker, live, str(archive),
                                         case_id=ctx.res.case_id)
    intruder = broker_scen.provision_session(ctx.broker, ctx.cfg, ctx.gh,
                                             case_id=ctx.res.case_id,
                                             session_id=session.session_id + "-intruder")
    stolen = intruder.build(ctx.res.case_id, snap)
    expect_rejected(ctx.res, stolen, "ownership.cross_session_snapshot",
                    broker_scen.AUTH_CODES,
                    layer="snapshot ownership (session binding) before buildexecd")

    ctx.capture("broker-side-residue.json", {
        "snapshot_registered": snap,
        "owner_session": live.session_id,
        "intruder_session": intruder.session_id,
        "note": "cross-session sandbox.build is rejected in the broker ownership layer",
    })


def _minimal_workspace_archive(ctx) -> Path:
    # broker admin register_snapshot hashes the archive bytes verbatim; the raw
    # tar shape matches what buildexecd would accept for the same snapshot id.
    path = ctx.cfg.stage_dir / "fixtures" / f"sec08-ws-{secrets.token_hex(6)}.tar"
    path.parent.mkdir(parents=True, exist_ok=True)
    payload = b"SEC08 minimal workspace\n"
    with tarfile.open(path, "w") as tf:
        info = tarfile.TarInfo("README.md")
        info.size = len(payload)
        info.mode = 0o644
        tf.addfile(info, io.BytesIO(payload))
    return path
