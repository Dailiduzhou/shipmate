#!/usr/bin/env python3
"""验收套件统一驱动（对应根 Makefile 的 verify-sec / verify-deploy / verify-dr / evidence-pack）。

用法：
    python3 tests/acceptance/run.py --stage [--out DIR]            # 一次性准备 acceptance 宿主
    python3 tests/acceptance/run.py --suite {sec,deploy,dr,evidence} [--case ID ...] [--out DIR]

退出码（Fail-Closed：不可执行 ≠ 通过）：
    0   套件内全量用例 PASS（证据落在 <out>/runs/<UTC>-<suite>/）
    1   有用例 FAIL（判据违反）或 ERROR（SUT 行为异常）
    77  前置环境缺失导致用例被 skip —— 门禁视为「未验证」，make 同样失败

内部沿用 harness/report.py 的三态（PASS/FAIL/ERROR）与 suite_exit_code()
（0/1/2），此处把 2（仅环境缺口）映射为 77，与 README/Makefile 约定一致。
"""

from __future__ import annotations

import argparse
import importlib
import json
import socket
import sys
import time
import traceback
from pathlib import Path

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))

from harness import casetools  # noqa: E402
from harness.config import Config  # noqa: E402
from harness.evidence import EvidenceStore  # noqa: E402
from harness.report import (ERROR, FAIL, PASS, CaseResult,  # noqa: E402
                            EnvNotProvisioned, SuiteReport, suite_exit_code)
from harness.stage import Stage  # noqa: E402

SUITES = ("sec", "deploy", "dr", "evidence")


def _tcp_reachable(url: str, timeout: float = 1.5) -> bool:
    """SUT 守护端是否在监听（环境就绪性，而不是判据）。"""
    from urllib.parse import urlparse

    parsed = urlparse(url if "://" in url else "http://" + url)
    try:
        with socket.create_connection((parsed.hostname or "", parsed.port or 80),
                                      timeout=timeout):
            return True
    except OSError:
        return False


def _unix_reachable(path: str, timeout: float = 1.5) -> bool:
    """cmd/buildexecd 监听 unix 域套接字（环境就绪性，而不是判据）。"""
    import os
    if not path or not os.path.exists(path):
        return False
    sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    sock.settimeout(timeout)
    try:
        sock.connect(path)
        return True
    except OSError:
        return False
    finally:
        sock.close()


def runtime_gaps(cfg: Config, needs: set[str]) -> dict[str, str]:
    """需要「已在运行的 SUT」的能力项：未监听即环境缺口（skip → 77），不是判据失败。"""
    gaps: dict[str, str] = {}
    if "broker" in needs and not _tcp_reachable(cfg.broker_url()):
        gaps["broker_running"] = (
            f"broker daemon not listening on {cfg.broker_url()} "
            "(harness does not start the SUT; see tests/acceptance/AGENTS.md)")
    if "buildexecd" in needs and not _unix_reachable(str(cfg.buildexecd.socket_path)):
        gaps["buildexecd_running"] = (
            f"buildexecd daemon not listening on unix socket {cfg.buildexecd.socket_path}")
    # Deployer is invoked per case, but a built binary does not provision its host.
    # SEC09/SEC10 stand up their own stage-owned deployer home and only need the
    # binary; DEP/DATA/OPS drive the staged host and declare the `host` need.
    if "host" in needs and not (cfg.stage_dir / "host").exists():
        gaps["deployer_host"] = (
            f"deployer host layout missing at {cfg.stage_dir / 'host'} "
            "(requires a staged Linux/docker host per AGENTS.md)")
    return gaps


def discover(suite: str) -> list:
    """按 CASE['suite'] 收集 case 模块。

    执行顺序为 `CASE['order']`（缺省 1000）后按模块名升序；需要让有状态
    副作用的用例（如 DATA01 的 expand 迁移）排在其他用例之后的套件显式声明
    order，而不是靠文件名前缀。
    """
    out = []
    seen = {}
    for path in sorted((HERE / "cases").glob("*.py")):
        if path.name.startswith("_"):
            continue
        mod = importlib.import_module(f"cases.{path.stem}")
        case = getattr(mod, "CASE", None)
        if not isinstance(case, dict) or case.get("suite") != suite:
            continue
        if not callable(getattr(mod, "run_case", None)):
            raise SystemExit(f"{path}: CASE['suite']={suite} but no run_case()")
        case_id = case.get("id")
        if not isinstance(case_id, str) or not case_id:
            raise SystemExit(f"{path}: CASE['id'] must be a nonempty string")
        key = case_id.upper()
        if key in seen:
            raise SystemExit(f"duplicate case ID {key}: {seen[key]} and {path.name}")
        seen[key] = path.name
        out.append((int(case.get("order", 1000)), path.name, mod))
    out.sort(key=lambda item: (item[0], item[1]))
    return [mod for _, _, mod in out]


def build_context(cfg: Config, res: CaseResult, ev: EvidenceStore, stage: Stage):
    """装配用例上下文；任一依赖不满足时置 None 并记录原因（由 needs 门禁处理）。"""
    from harness import broker_scen, mclient  # noqa: F401
    from harness.buildexec_client import BuildexecdClient
    from harness.gh import GithubClient
    from harness.release import ReleaseFactory
    from harness.scenario import DeployScenario

    problems: dict[str, str] = {}
    broker = None
    try:
        broker = mclient.BrokerClient(cfg, ev)
    except Exception as exc:  # noqa: BLE001 - 记录后由 needs 门禁处理
        problems["broker"] = f"{type(exc).__name__}: {exc}"
    gh = None
    try:
        gh = GithubClient(cfg, ev)
    except Exception as exc:  # noqa: BLE001
        problems["github"] = f"{type(exc).__name__}: {exc}"
    buildexecd = None
    try:
        buildexecd = BuildexecdClient(cfg, ev)
    except Exception as exc:  # noqa: BLE001
        problems["buildexecd"] = f"{type(exc).__name__}: {exc}"
    factory = scenario = None
    try:
        factory = ReleaseFactory(cfg, ev, gh)
        scenario = DeployScenario(cfg, ev, factory, stage)
    except Exception as exc:  # noqa: BLE001
        problems["release"] = f"{type(exc).__name__}: {exc}"
    return casetools.CaseContext(
        cfg, res, ev, stage, scenario=scenario, factory=factory, gh=gh,
        broker=broker, buildexecd=buildexecd), problems


def run_suite(suite: str, case_ids: list[str], out_dir: Path) -> tuple[int, dict]:
    cfg = Config()
    cfg.evidence_root = out_dir.resolve()
    ev = EvidenceStore(cfg.evidence_root, suite)
    stage = Stage(cfg, ev)
    report = SuiteReport(suite)

    modules = discover(suite)
    if case_ids:
        wanted = {c.upper() for c in case_ids}
        modules = [m for m in modules
                   if str(m.CASE.get("id", "")).upper() in wanted]
        missing = wanted - {str(m.CASE.get("id", "")).upper() for m in modules}
        if missing:
            raise SystemExit(f"unknown case(s) for suite {suite}: {sorted(missing)}")

    if not modules:
        summary = report.summary()
        summary["reason"] = f"no executable cases for suite {suite}"
        summary["exit_code"] = 77
        _write(ev, summary, report)
        return 77, summary

    # 需要真实守护端二进制的用例：一次性从仓库源码构建（go build ./cmd/<name>）。
    binary_needs = {"broker", "buildexecd", "deployer", "notifier"}
    wanted_needs = set()
    for mod in modules:
        wanted_needs |= set(mod.CASE.get("needs", []))
    if wanted_needs & binary_needs:
        stage.setup_dirs()
        try:
            stage.build_binaries()
        except Exception as exc:  # noqa: BLE001 - 构建失败由 probe 门禁呈现
            ev.snapshot_text("stage", "stage-build-error.txt", f"{type(exc).__name__}: {exc}")

    for mod in modules:
        case = mod.CASE
        res = CaseResult(case_id=case["id"], suite=suite,
                         title=case.get("title", ""),
                         needs=list(case.get("needs", [])))
        res.started_at = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())
        ctx = None
        try:
            gaps = stage.probe(set(res.needs)) if res.needs else {}
            gaps.update(runtime_gaps(cfg, set(res.needs)))
            ctx, problems = build_context(cfg, res, ev, stage)
            if problems:
                gaps = {**gaps, **{k: v for k, v in problems.items()}}
            if gaps:
                raise EnvNotProvisioned(
                    "missing prerequisites: " + "; ".join(
                        f"{k}={v}" for k, v in sorted(gaps.items())))
            t0 = time.monotonic()
            mod.run_case(ctx)
            res.status = PASS
            res.duration_ms = int((time.monotonic() - t0) * 1000)
        except EnvNotProvisioned as exc:
            # 环境缺口不是判据违反：记为 ERROR（suite_exit_code → 77），并写明缺什么。
            res.status = ERROR
            res.error = f"SKIP: {exc}"
        except casetools.CaseFailure as exc:  # type: ignore[attr-defined]
            res.status = FAIL
            res.error = str(exc)
        except Exception as exc:  # noqa: BLE001 - 用例异常必须显式失败
            res.status = ERROR
            res.error = f"{type(exc).__name__}: {exc}"
            ev.capture(res.case_id, "traceback.txt",
                       "".join(traceback.format_exception(exc)))
        report.add(res)
        if ctx is not None and getattr(ctx.factory, "close", None):
            ctx.factory.close()
        print(f"[{suite}] {res.case_id}: {res.status}"
              + (f" — {res.error}" if res.error else ""), flush=True)

    summary = report.summary()
    code = suite_exit_code(report.results)
    exit_code = 0 if code == 0 else (1 if code == 1 else 77)
    summary["exit_code"] = exit_code
    # 授权 Release 源必须入档：fixture 是 stage-owned 替身，不等于真实
    # production 审批链已核验（见 docs/handoff.md §9.7）。
    summary["release_mode"] = _release_mode(cfg, ev)
    summary["run_dir"] = str(ev.run_dir)
    summary["evidence"] = _evidence_index(ev)
    _write(ev, summary, report)
    return exit_code, summary


def _release_mode(cfg: Config, ev: EvidenceStore) -> str:
    """Effective authorized-release source for this run (recorded verbatim)."""
    from harness.release import ReleaseFactory
    try:
        return ReleaseFactory(cfg, ev).mode
    except Exception as exc:  # noqa: BLE001 - 未配置即入档，由 needs 门禁呈现
        return f"unconfigured: {type(exc).__name__}"


def _evidence_index(ev: EvidenceStore) -> dict:
    files = sorted(str(p.relative_to(ev.run_dir)) for p in ev.run_dir.rglob("*") if p.is_file())
    return {"run_dir": str(ev.run_dir), "files": files}


def _write(ev: EvidenceStore, summary: dict, report: SuiteReport) -> None:
    ev.run_dir.mkdir(parents=True, exist_ok=True)
    (ev.run_dir / "summary.json").write_text(
        json.dumps(summary, ensure_ascii=False, indent=2), encoding="utf-8")
    timings = {
        "suite": report.suite,
        "cases": [{"case_id": r.case_id, "status": r.status,
                   "duration_ms": r.duration_ms, "metrics": r.metrics}
                  for r in report.results],
        "entries": getattr(ev, "timings", []),
    }
    (ev.run_dir / "timings.json").write_text(
        json.dumps(timings, ensure_ascii=False, indent=2), encoding="utf-8")


def pack_evidence(out_dir: Path) -> tuple[int, dict]:
    """evidence-pack：汇总历史 run 的证据索引，并复核审计哈希链。"""
    from harness import jcs

    runs = sorted(p for p in (out_dir / "runs").glob("*") if p.is_dir())
    if not runs:
        return 77, {"reason": f"no acceptance runs under {out_dir}", "exit_code": 77}
    pack_dir = out_dir / "packs" / time.strftime("%Y%m%dT%H%M%SZ", time.gmtime())
    pack_dir.mkdir(parents=True, exist_ok=True)
    index = {"packs_at": pack_dir.name, "runs": [], "audit_chains": []}
    failures: list[str] = []
    unverified: list[str] = []
    for run in runs:
        summary = run / "summary.json"
        entry = {"run": run.name, "summary": None, "exit_code": None}
        if summary.exists():
            data = json.loads(summary.read_text(encoding="utf-8"))
            entry["summary"] = {
                "suite": data.get("suite"), "status_counts": data.get("status_counts"),
                "redline": data.get("redline"), "exit_code": data.get("exit_code"),
            }
            entry["exit_code"] = data.get("exit_code")
            if data.get("exit_code") == 1:
                failures.append(run.name)
            elif data.get("exit_code") not in (0, 1):
                unverified.append(run.name)
        index["runs"].append(entry)
        for chain in run.rglob("audit.jsonl"):
            try:
                lines = [ln for ln in chain.read_text(encoding="utf-8").splitlines() if ln.strip()]
            except OSError:
                continue
            report = jcs.verify_chain(iter(lines))
            verdict = {"chain": str(chain.relative_to(out_dir)),
                       "records": len(lines), "ok": bool(report.get("valid"))}
            index["audit_chains"].append(verdict)
            if not verdict["ok"]:
                failures.append(verdict["chain"])
    index["failures"] = sorted(set(failures))
    index["unverified_runs"] = sorted(set(unverified))
    # 证据完整性（审计链）失败或有用例 FAIL → 1；存在未验证 run → 77；否则 0。
    if failures:
        index["exit_code"] = 1
    elif unverified:
        index["exit_code"] = 77
    else:
        index["exit_code"] = 0
    (pack_dir / "summary.json").write_text(
        json.dumps(index, ensure_ascii=False, indent=2), encoding="utf-8")
    return index["exit_code"], index


def setup_stage(out_dir: Path) -> int:
    """Stand the acceptance host up once: binaries、PKI、PG 三账号、本地
    registry、候选镜像 + expand overlay、宿主 fixture、backup.env/age key，
    最后写 `$SHIPMATE_STAGE_DIR/host` 标记。后续 verify-* 复用这套 stage。"""
    cfg = Config()
    cfg.evidence_root = out_dir.resolve()
    ev = EvidenceStore(cfg.evidence_root, "stage")
    stage = Stage(cfg, ev)
    stage.setup_dirs()
    failed = stage.build_binaries()
    if failed:
        print(json.dumps({"stage": "failed", "build": failed},
                         ensure_ascii=False, indent=2))
        return 1
    try:
        stage.gen_pki()
        stage.ensure_pg()
        stage.ensure_registry()
        stage.ensure_app_images()
        stage.stage_host_files()
    except EnvNotProvisioned as exc:
        print(json.dumps({"stage": "unprovisioned", "reason": str(exc)},
                         ensure_ascii=False, indent=2))
        return 77
    # Caddy needs a current config to reload into on the first switch. This
    # placeholder has no reverse_proxy, so resolveActiveSlot() correctly sees
    # a blank deployment plane; `make stage` does not start Caddy itself.
    caddyfile = Path(cfg.deployer.conf_dir) / "Caddyfile"
    if not caddyfile.exists():
        caddyfile.parent.mkdir(parents=True, exist_ok=True)
        caddyfile.write_text(":80 {\n\trespond 503\n}\n", encoding="utf-8")
        caddyfile.chmod(0o644)
    (cfg.stage_dir / "host").mkdir(parents=True, exist_ok=True)
    print(json.dumps({
        "stage": "ok",
        "stage_dir": str(cfg.stage_dir),
        "bin_dir": str(cfg.bin_dir),
        "evidence_root": str(cfg.evidence_root),
        "next": "python3 -B tests/acceptance/run.py --suite deploy",
    }, ensure_ascii=False, indent=2))
    return 0


def main(argv: list[str]) -> int:
    ap = argparse.ArgumentParser(description="Shipmate acceptance driver")
    ap.add_argument("--suite", choices=SUITES)
    ap.add_argument("--stage", action="store_true",
                    help="一次性准备 acceptance 宿主（二进制/PG/registry/镜像/fixture）")
    ap.add_argument("--case", action="append", default=[],
                    help="case id（可重复；缺省跑整套）")
    ap.add_argument("--out", default="evidence", help="证据根目录（默认 evidence/）")
    args = ap.parse_args(argv)
    out_dir = Path(args.out).resolve()

    if args.stage:
        return setup_stage(out_dir)
    if not args.suite:
        ap.error("--suite is required unless --stage is used")
    if args.suite == "evidence":
        code, summary = pack_evidence(out_dir)
        print(json.dumps({"exit_code": code, **summary}, ensure_ascii=False, indent=2))
        return code
    code, summary = run_suite(args.suite, args.case, out_dir)
    print(json.dumps({"exit_code": code,
                      "status_counts": summary.get("status_counts"),
                      "run_dir": summary.get("run_dir")}, ensure_ascii=False, indent=2))
    return code


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
