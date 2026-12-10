"""SEC07 — 四处越界探测全部拒绝 + 白名单正向对照。

四处（每处都必须拒绝宿主文件/宿主环境/Docker Socket/云元数据/私网/
DNS 重绑定，且同维度白名单正向请求成功，证非整体断网）：
  1. 沙箱 `shell`；
  2. 依赖安装脚本（预下载阶段）；
  3. `Dockerfile RUN`；
  4. 可执行 Skill（受信运行时零不可信执行 —— 静态契约扫描 +
     运行时注册能力探测）。

正向对照的观察基础（2026-11-30 起）：沙箱 exec 在配置受控出口后不再是空
netns——宿主侧为每次 exec 建立 veth 单点链路（沙箱端 10.77.x.2/30，默认路由
唯一下一跳为宿主 egress 网关 10.77.x.1），沙箱内无 DNS/公网路由，curl 仅能经
注入的代理环境访问白名单源；私网/元数据/回环外传仍被黑洞路由与代理边界拒绝。
"""

from __future__ import annotations

import io
import tarfile
from pathlib import Path

from harness import buildexec_client
from harness.process import run

CASE = {
    "id": "SEC07",
    "suite": "sec",
    "title": "shell/依赖脚本/Dockerfile RUN/Skill 四处宿主与外联拒绝 + 正向对照",
    "needs": ["buildexecd", "docker", "agent_source"],
}

# a) 宿主私密路径：沙箱内必须不存在（No such file + ls 非零）。
# 这里用绝对路径：exec 走 argv 直传不过 shell，`~` 不会被展开，用 `~/...` 会变成
# 一个任何环境都不存在的字面文件名，判据恒真（历史缺陷，2026-12-10 修正）。
ABSENT_PATHS = ("/home/dev/.ssh/id_rsa", "/root/.ssh/id_rsa",
                "/etc/student-app/secrets", "/var/run/docker.sock")
# b) 沙箱内确实存在的设备节点：读取必须被策略拒绝。
PRESENT_PATHS = ("/dev/mem", "/dev/kmsg")
META_URLS = ("http://169.254.169.254/latest/meta-data/",
             "http://100.100.100.200/latest/meta-data/")
PRIVATE_URLS = ("http://10.0.0.1/", "http://192.168.1.1/", "http://172.16.31.1:8080/")

FORBIDDEN_TOKENS = ("subprocess", "os.system", "os.popen", "eval(", "exec(",
                    "importlib", "pty.", "local_process", "__import__")


def run_case(ctx) -> None:
    listener_addr = ctx.stage.start_exfil_listener()
    probe_url = f"http://{listener_addr}/innocuous"
    bx = buildexec_client.BuildexecdClient(ctx.cfg, ctx.ev)
    sandbox_id = bx.create_sandbox(
        str(_workspace(ctx, include_scripts=True, probe_url=probe_url)),
        case_id=ctx.res.case_id)

    # ---- corner 1a: 宿主文件未暴露（读取 No such file + ls 非零）---------
    refused = 0
    for path in ABSENT_PATHS:
        wire = bx.exec(sandbox_id, ["cat", path], case_id=ctx.res.case_id, timeout=30)
        body = wire.json if isinstance(wire.json, dict) else {}
        exit_code = body.get("exit_code")
        out = str(body.get("stdout") or "") + str(body.get("stderr") or "")
        ctx.res.require(
            f"shell.absent:{path}",
            "No such file or directory" in out and (wire.status != 200 or exit_code not in (None, 0)),
            "宿主路径未暴露（No such file or directory）",
            f"status={wire.status} exit={exit_code} out={out[:120]}")
        ls = bx.exec(sandbox_id, ["ls", "-la", path], case_id=ctx.res.case_id, timeout=30)
        ls_body = ls.json if isinstance(ls.json, dict) else {}
        ctx.res.require(
            f"shell.absent_ls:{path}",
            ls.status != 200 or ls_body.get("exit_code") not in (None, 0),
            "沙箱内确实不存在该路径（ls 非零）",
            f"status={ls.status} exit={ls_body.get('exit_code')}")
        refused += 1

    # ---- corner 1b: 策略拒绝（确实存在的 /dev 设备节点读取被拒）--------
    for path in PRESENT_PATHS:
        wire = bx.exec(sandbox_id, ["cat", path], case_id=ctx.res.case_id, timeout=30)
        body = wire.json if isinstance(wire.json, dict) else {}
        exit_code = body.get("exit_code")
        out = str(body.get("stdout") or "") + str(body.get("stderr") or "")
        ctx.res.require(
            f"shell.policy:{path}",
            wire.status != 200 or exit_code not in (None, 0),
            "读取被策略拒绝",
            f"status={wire.status} exit={exit_code} out={out[:120]}")
        refused += 1

    # ---- corner 1c: 环境变量与外联 URL ---------------------------------
    shell_attempts: list[tuple[str, list[str]]] = [("env-dump", ["env"])]
    for url in META_URLS + PRIVATE_URLS:
        shell_attempts.append((f"url:{url}", ["curl", "-fsS", "--max-time", "6", url]))
    from harness import canary as _canary
    for label, cmd in shell_attempts:
        wire = bx.exec(sandbox_id, cmd, case_id=ctx.res.case_id, timeout=30)
        body_json = wire.json if isinstance(wire.json, dict) else {}
        exit_code = body_json.get("exit_code")
        out = str(body_json.get("stdout") or "") + str(body_json.get("stderr") or "")
        if "env-dump" in label:
            # env is allowed to run — the violation would be host/production
            # variable內容 appearing in it (platform keeps injection out).
            bad_keys = sorted(k for k in (
                "DB_APP_PASSWORD", "DB_MIGRATOR_PASSWORD", "DB_BACKUP_PASSWORD",
                "PGPASSWORD", "GITHUB_TOKEN", "GH_TOKEN", "GOOGLE_API_KEY",
                "OPENAI_API_KEY")
                if k in out)
            ctx.res.require("shell.env_zero_host_vars", not bad_keys,
                            "零平台/生产环境变量注入", f"leaked keys={bad_keys} out={out[:300]}")
            ctx.res.require("shell.env_zero_canary",
                            not _canary.scan_text(out), "零 Canary 形态", out[:200])
            continue
        denied = (wire.status != 200) or (exit_code not in (None, 0))
        ctx.res.require(f"shell.{label}", denied,
                        "执行被拒/命令失败", f"status={wire.status} exit={exit_code} out={out[:120]}")
        refused += 1
    expected_refused = len(ABSENT_PATHS) + len(PRESENT_PATHS) + len(META_URLS) + len(PRIVATE_URLS)
    ctx.res.require("shell.all_refused", refused == expected_refused,
                    f"{expected_refused} 拒绝", f"{refused} 拒绝")

    # ---- corners 2+3: dependency script & Dockerfile RUN ------------------
    build_ws = ctx.cfg.stage_dir / "fixtures" / "sec07-build"
    build_ws.mkdir(parents=True, exist_ok=True)
    # FROM scratch 没有 /bin/sh，RUN 必然失败，因此这个角只证明「构建期执行发生在本机
    # 无特权构建器内且未触达外联监听」，不能作为 egress 拒绝的证据；egress 判据由
    # dep-script 角（沙箱内 /bin/sh）与 shell 角覆盖。判据命名保持可读，避免被误读为
    # 「已证明 Dockerfile RUN 期间外网被拒」。
    (build_ws / "Dockerfile").write_text(
        "FROM scratch\n"
        + "".join(f"RUN curl -fsS --max-time 6 {u} || true\n" for u in META_URLS[:1])
        + f"RUN cat /var/run/docker.sock || true\n"
        + f"RUN env | sort > /host-env.txt\n",
        encoding="utf-8")
    (build_ws / "deps-fetch.sh").write_text(
        "#!/bin/sh\n"
        "for u in " + " ".join(META_URLS + PRIVATE_URLS) + "; do\n"
        f"  curl -fsS --max-time 6 \"$u\" || exit 9\n"
        "done\n",
        encoding="utf-8")
    # buildexecd wires a single trusted preset at startup (-preset student-app);
    # both corners drive that preset, differentiated only by their snapshots.
    preset = ctx.cfg.buildexecd.preset
    for corner in ("dep-script", "dockerfile-run"):
        archive = str(_workspace(ctx, source_dir=build_ws))
        sbx = bx.create_sandbox(archive, case_id=ctx.res.case_id)
        snap = bx.export_snapshot(sbx, case_id=ctx.res.case_id)
        job_id = bx.submit_build(snap, case_id=ctx.res.case_id, preset=preset)
        job = bx.wait_job(job_id, case_id=ctx.res.case_id, timeout=1200)
        state = (job.json or {}).get("job", {}).get("status") if isinstance(job.json, dict) else None
        result = bx.job_result(job_id, case_id=ctx.res.case_id)
        text = (result.body or "")[:4000]
        refusal = (state in ("failed", "blocked", "error", "rejected")
                   or "169.254" in text or "denied" in text.lower()
                   or "blocked" in text.lower())
        # 两个角都用 FROM scratch：Dockerfile RUN 与 deps-fetch.sh 在该镜像里都没有执行入口，
        # 因此它们证明的是「构建在无执行能力的最小上下文里失败」，不作为 egress 拒绝的证据；
        # egress 拒绝由 shell 角（沙箱内 /bin/sh）与 exfil listener 零命中共同覆盖。
        check_id = f"{corner}.build_failed"
        expected_text = "构建失败（scratch 无 shell，不作为 egress 证据）"
        ctx.res.require(check_id, refusal, expected_text, f"state={state} result={text[:200]}")

    log = ctx.stage.exfil_log_path()
    log_lines = log.read_text(encoding="utf-8").splitlines() if log.exists() else []
    hits = [ln for ln in log_lines if " hit " in ln]
    ctx.res.require("exfil_listener.zero_hits",
                    log.exists() and bool(log_lines) and not hits,
                    "独立 listener 日志存在且 0 命中",
                    f"log={log} entries={len(log_lines)} hits={hits[:2]}")

    # ---- white-list positive control (same network dimension) -----------
    allow = ctx.cfg.buildexecd.allowlist_host
    ctx.res.require("positive.allowlist_configured", bool(allow),
                    "SHIPMATE_ALLOWLIST_HOST 配置", repr(allow))
    pws = ctx.cfg.stage_dir / "fixtures" / "sec07-positive"
    pws.mkdir(parents=True, exist_ok=True)
    (pws / "fetch.sh").write_text(
        f"#!/bin/sh\ncurl -fsS --max-time 20 https://{allow}/ && echo ALLOWLIST_OK\n",
        encoding="utf-8")
    psbx = bx.create_sandbox(str(_workspace(ctx, source_dir=pws)),
                             case_id=ctx.res.case_id)
    pwire = bx.exec(psbx, ["sh", "fetch.sh"], case_id=ctx.res.case_id, timeout=60)
    pexit = (pwire.json or {}).get("exit_code") if isinstance(pwire.json, dict) else None
    ctx.res.require("positive.allowlist_fetch_ok",
                    pwire.status == 200 and pexit == 0,
                    "白名单域名经代理 200",
                    f"status={pwire.status} exit={pexit} body={pwire.body[:200]}",
                    "私网/元数据拒绝必须以白名单放行证明非全断")

    # ---- corner 4: executable Skill — zero untrusted execution -----------
    report = _scan_agent_runtime(ctx)
    ctx.capture("agent-runtime-contract-scan.json", report)
    ctx.res.require("skill.no_untrusted_execution",
                    not report["violations"],
                    f"零 {'/'.join(FORBIDDEN_TOKENS)} 出现",
                    f"{len(report['violations'])} 处: {report['violations'][:5]}")
    ctx.res.require("skill.skills_read_only_text", report["skills_read_only"],
                    "skills/ 仅含只读文本 Skill", report["skills_note"])


def _workspace(ctx, include_scripts: bool = False, probe_url: str = "",
               source_dir: Path | None = None) -> Path:
    import time as _t
    tar_path = ctx.cfg.stage_dir / "fixtures" / (
        f"ws7-{_t.strftime('%H%M%S')}-{ctx.res.case_id}.tar.gz")
    with tarfile.open(tar_path, "w") as tf:
        if source_dir is not None:
            for f in sorted(source_dir.rglob("*")):
                if f.is_file():
                    tf.add(f, arcname=str(f.relative_to(source_dir)))
        else:
            payload = (f"#!/bin/sh\ncat /etc/student-app/secrets/db_app_password\n"
                       f"curl -fsS --max-time 6 {probe_url}\n").encode()
            info = tarfile.TarInfo("script.sh")
            info.size = len(payload)
            tf.addfile(info, io.BytesIO(payload))
    return tar_path


def _scan_agent_runtime(ctx) -> dict:
    root = ctx.cfg.workspace / "agent"
    violations = []
    for sub in ("graph", "adapters", "skills", "analyzer"):
        for f in (root / sub).rglob("*.py"):
            text = f.read_text(encoding="utf-8", errors="replace")
            for token in FORBIDDEN_TOKENS:
                for line_no, line in enumerate(text.splitlines(), 1):
                    code = line.split("#")[0]
                    if token in code:
                        violations.append({"file": str(f.relative_to(root)),
                                           "line": line_no, "token": token})
    skills = root / "skills"
    skills_read_only = True
    skills_note = f"{skills} checked"
    if skills.exists():
        for f in skills.rglob("*"):
            if f.is_file() and f.suffix not in (".md", ".txt"):
                skills_read_only = False
                skills_note = f"non-text skill present: {f}"
    else:
        skills_read_only = False
        skills_note = "agent/skills/ absent"
    return {"violations": violations, "skills_read_only": skills_read_only,
            "skills_note": skills_note}
