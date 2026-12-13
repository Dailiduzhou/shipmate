"""OPS02 — 容器 OOM 限额、备份失败告警、证书 <14 天探针告警。

通过判据：
  * 512m/64m 限额容器超限被 cgroup OOM kill（OOMKilled=true，宿主存活）；
  * 备份失败时独立人类告警送达接收端，载荷含 err_code 与 runbook_path；
  * 证书剩余 <14 天时 `notifier probe` 派发 ERR_TLS_CERT_EXPIRING 告警。
"""

from __future__ import annotations

import json
import os
import socket
import ssl
import threading
import time
from pathlib import Path

from harness import docker_cli as dc
from harness.process import run

CASE = {
    "id": "OPS02",
    "suite": "dr",
    "title": "512m OOM / 备份失败 / 证书接近过期 → 告警准确送达",
    "needs": ["notifier", "docker", "pg", "scripts", "alerthook", "openssl"],
}


def run_case(ctx) -> None:
    ctx.stage.ensure_pg()
    ctx.stage.start_alert_receiver()
    _leg_oom(ctx)
    _leg_backup_failure_alert(ctx)
    _leg_cert_expiry_probe(ctx)


def _leg_oom(ctx) -> None:
    name = "acceptance-ops02-oom"
    dc.remove_container(name)
    launch = dc.run_detached(
        ctx.cfg, name, ctx.cfg.docker.tools_image,
        entrypoint="sh",
        cmd_extra=["-c", "x=; while :; do x=\"$x$(yes | head -c 1048576)\"; done"],
        mem_limit="64m")
    try:
        ctx.res.require("ops02.oom_probe_launched", launch.ok,
                        "OOM 探针容器启动", launch.combined()[:200])
        deadline = time.monotonic() + 60
        while time.monotonic() < deadline:
            insp = dc.inspect_json(name) or {}
            if not (insp.get("State") or {}).get("Running", True):
                break
            time.sleep(0.5)
        ctx.res.require("ops02.oom_killed", dc.oom_killed(name),
                        "OOMKilled=true（cgroup 限额生效）",
                        json.dumps((dc.inspect_json(name) or {}).get("State", {}))[:240])
    finally:
        dc.remove_container(name, anonymous_volumes=True)


def _leg_backup_failure_alert(ctx) -> None:
    info = ctx.stage.state.get("backup") or {}
    env_file = info.get("env_file")
    ctx.res.require("ops02.backup_env_provisioned", bool(env_file),
                    "stage backup.env", repr(sorted(info)))
    wrong = Path(ctx.cfg.stage_dir) / "fixtures" / "ops02-wrong-password"
    wrong.parent.mkdir(parents=True, exist_ok=True)
    wrong.unlink(missing_ok=True)
    wrong.write_text("definitely-not-the-password\n", encoding="utf-8")
    os.chmod(wrong, 0o400)

    notifier_cfg = os.environ.get("SHIPMATE_NOTIFIER_CONFIG", "")
    backup = run([str(ctx.cfg.backup_db_sh)], timeout=1800, env={
        "BACKUP_ENV_FILE": env_file,
        "DB_PASSWORD_FILE": str(wrong),
        "NOTIFIER_BIN": str(ctx.cfg.bin_dir / "notifier"),
        "NOTIFIER_CONFIG": notifier_cfg,
    })
    ctx.capture_proc("backup-failure", backup)
    ctx.res.require("ops02.backup_failed", backup.exit_code != 0,
                    "错误凭据导致备份非零退出", f"exit={backup.exit_code}",
                    "先制造真实备份失败，再验证独立告警")
    alerts = ctx.stage.drain_alerts()
    joined = " ".join(str(a.get("body") or "") for a in alerts)
    ctx.res.require("ops02.backup_failure_alert",
                    "ERR_BACKUP_FAILED" in joined,
                    "ERR_BACKUP_FAILED 告警送达", joined[:300])
    ctx.res.require("ops02.backup_alert_runbook",
                    "runbook" in joined.lower(),
                    "载荷含 runbook_path", joined[:300],
                    "独立人类告警必须指向 runbooks/<code>.md")
    ctx.capture("backup-alerts.json", alerts)


def _leg_cert_expiry_probe(ctx) -> None:
    work = Path(ctx.cfg.stage_dir) / "fixtures" / "ops02-tls"
    work.mkdir(parents=True, exist_ok=True)
    cert, key = work / "cert.pem", work / "key.pem"
    gen = run(["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes",
               "-days", "1", "-subj", "/CN=127.0.0.1",
               "-keyout", str(key), "-out", str(cert)], timeout=120)
    ctx.res.require("ops02.cert_generated", gen.ok,
                    "生成 1 天有效期证书", gen.combined()[:200])

    server, port = _start_tls_echo(cert, key)
    try:
        cfg_path = work / "notifier.json"
        receiver = ctx.stage.alerts.bound_addr if ctx.stage.alerts else \
            ctx.cfg.notifier.receiver_bind
        cfg_path.write_text(json.dumps({
            "state_dir": str(work / "state"),
            "channels": {"feishu": {"enabled": True,
                                    "webhook_url": f"http://{receiver}/hook"}},
            "probe": {"app_id": "student-app", "environment": "production",
                      "tls_endpoints": [f"127.0.0.1:{port}"],
                      "tls_cert_min_days": 14},
        }), encoding="utf-8")
        os.chmod(cfg_path, 0o600)
        probe = run([str(ctx.cfg.bin_dir / "notifier"), "--config", str(cfg_path),
                     "probe"], timeout=180)
        ctx.capture_proc("cert-probe", probe)
        ctx.res.require("ops02.probe_exit_zero", probe.exit_code == 0,
                        "probe 退出 0", f"exit={probe.exit_code} {probe.combined()[:240]}")
        alerts = ctx.stage.drain_alerts()
        joined = " ".join(str(a.get("body") or "") for a in alerts)
        ctx.res.require("ops02.cert_expiry_alert",
                        "ERR_TLS_CERT_EXPIRING" in joined,
                        "ERR_TLS_CERT_EXPIRING 告警", joined[:300])
        ctx.res.require("ops02.cert_alert_runbook",
                        "runbook" in joined.lower(),
                        "证书告警含 runbook_path", joined[:300])
        ctx.capture("cert-alerts.json", alerts)
    finally:
        server.close()


def _start_tls_echo(cert: Path, key: Path):
    ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    ctx.load_cert_chain(str(cert), str(key))
    srv = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    srv.bind(("127.0.0.1", 0))
    srv.listen(8)

    def _serve():
        while True:
            try:
                conn, _ = srv.accept()
            except OSError:
                return
            try:
                tls = ctx.wrap_socket(conn, server_side=True)
                tls.close()
            except (OSError, ssl.SSLError):
                conn.close()

    threading.Thread(target=_serve, daemon=True).start()
    return srv, srv.getsockname()[1]
