"""DEP08 — CI 唤醒闭环：notifier 验签唤醒 → 运行入口转换 → ci_self_heal 续跑。

动作：真 ``notifier serve``（HMAC 验签、delivery 去重、四元组会话匹配、WakeClient）把
``WakeRequest`` POST 到 agent 运行入口 ``ResumeEntry``；入口把它归一成平台的 ``ksadk_resume``
项并驱动 ``GraphRuntime.resume``。第二次唤醒以平台文档的 ``ksadk_resume`` 词法直接投递，
验证两种词法在入口汇合。会话经 notifier 回环控制面登记 / 推进 / 关闭。

真实驱动的部分：notifier 二进制及其控制面；agent 运行入口、运行时与 shell / trace / model
绑定（经真实进程的 buildexecd 替身、临时 sessions 文件）。模型传输、构建执行器与 GitHub 侧
Broker 是 harness 的脚本化替身（离线无 LLM / GitHub），不属于本用例的判定对象。

"""
# 注意：res.require(check_id, ok, expected, observed, detail="") 的第 4 个位置参数就是 observed。
# 本用例有部分调用把「条件不成立时的说明文案」塞进了 observed 槽位，也有调用记录真实测量值，
# 因此 summary.json 里的 observed 可能是否定语句。判定以 ok 字段为准。

from __future__ import annotations

import hashlib
import hmac
import json
import secrets
import shutil
import socket
import tempfile
import time
import uuid
from pathlib import Path

# agent/ 经 harness 包加载后才可导入（harness 把仓库根追加到 sys.path）。
from harness import agent_standin as standin, canary, mclient
from harness.fake_buildexecd import FakeBuildexecd
from harness.process import BackgroundProc
from harness.wsgi import WsgiServer

from agent.adapters.model_adapter import KsadkModelAdapter
from agent.adapters.ports import CiStatus
from agent.adapters.resume_entry import ResumeEntry, wake_request_problem
from agent.adapters.shell_adapter import ShellAdapter
from agent.adapters.trace_adapter import TraceAdapter
from agent.graph import (
    CI_PENDING,
    SUCCESS,
    GraphRuntime,
    Ports,
    State,
    WakeRejected,
    register_canaries,
)

CASE = {
    "id": "DEP08",
    "order": 75,
    "suite": "deploy",
    "title": "CI 唤醒闭环：notifier 验签唤醒 → 运行入口转换 → ci_self_heal 续跑",
    "needs": ["go", "notifier", "agent_source"],
}

REPO_ID, WORKFLOW_ID, PR_NUMBER = 424242, 7, 7
BASE_SHA, EXPECTED_HEAD, PR_HEAD, NEXT_HEAD = "1" * 40, "2" * 40, "c" * 40, "d" * 40
STALE_HEAD = "0" * 40
RUN_FIRST, RUN_STALE, RUN_SECOND, RUN_LATE = 5001, 5002, 5003, 5004
REPO_FULL_NAME = "org/student-app"
WORKFLOW_PATH = ".github/workflows/ci.yaml"


def _free_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as probe:
        probe.bind(("127.0.0.1", 0))
        return int(probe.getsockname()[1])


def _fixed_clock() -> float:
    return 1000.0


def _workflow_run(session_id: str, head_sha: str, run_id: int) -> dict:
    """cmd/notifier 消费的 workflow_run completed/failure 事件（受管 agent/ 分支）。"""
    return {
        "action": "completed",
        "repository": {"id": REPO_ID, "full_name": REPO_FULL_NAME},
        "workflow_run": {
            "id": run_id, "workflow_id": WORKFLOW_ID,
            "path": WORKFLOW_PATH, "name": "ci",
            "head_sha": head_sha, "head_branch": f"agent/{session_id}",
            "conclusion": "failure",
            "pull_requests": [{"number": PR_NUMBER}],
        },
    }


def _wake(session_id: str, head_sha: str, run_id: int, delivery_id: str) -> dict:
    """cmd/notifier/wakeclient.go 的 newWakeRequest：事件元数据脱敏后的 WakeRequest。"""
    return {
        "session_id": session_id, "resume": "ksadk_resume", "branch": "ci_self_heal",
        "reason": "ci_failure",
        "event": {"delivery_id": delivery_id, "run_id": run_id, "workflow_id": WORKFLOW_ID,
                  "workflow_path": WORKFLOW_PATH, "head_sha": head_sha, "pr_number": PR_NUMBER,
                  "repo_id": REPO_ID, "repo_full_name": REPO_FULL_NAME, "conclusion": "failure"},
    }


def _platform_resume(wake: dict) -> dict:
    """平台文档 §6.2 的通用 interrupt 恢复请求（POST /v1/responses）。"""
    return {"session_id": wake["session_id"], "stream": False,
            "input": [{"type": "ksadk_resume", "interrupt_id": "intr-dep08", "value": wake}]}


def _post_webhook(url: str, payload: dict, delivery_id: str, secret: bytes) -> dict:
    """按 GitHub 的方式签名并投递一次 webhook；返回归档用的响应摘要。"""
    body = json.dumps(payload).encode("utf-8")
    signature = "sha256=" + hmac.new(secret, body, hashlib.sha256).hexdigest()
    wire = mclient.http_post(url, body, headers={
        "X-Hub-Signature-256": signature,
        "X-GitHub-Event": "workflow_run",
        "X-GitHub-Delivery": delivery_id,
        "Content-Type": "application/json",
    }, timeout=15)
    return {"delivery_id": delivery_id, "head_sha": payload["workflow_run"]["head_sha"],
            "status": wire.status, "json": wire.json, "error": wire.error}


def _session_upsert(control_url: str, session_id: str, head_sha: str):
    return mclient.http_post(control_url + "/v1/sessions", {
        "session_id": session_id, "repo_id": REPO_ID, "repo_full_name": REPO_FULL_NAME,
        "pr_number": PR_NUMBER, "head_sha": head_sha, "ci_workflow_ids": [WORKFLOW_ID],
    })


def _record(state) -> str:
    return json.dumps(state.to_record(), sort_keys=True, ensure_ascii=False)


def _outcome(state) -> str:
    return (f"termination={state.termination} rounds={state.rounds_used} "
            f"builds={state.builds_used} wakes={state.wakes}")


def _creates(fake: FakeBuildexecd) -> int:
    return sum(1 for entry in fake.journal() if entry["path"] == "/v1/sandboxes")


def run_case(ctx) -> None:
    res, cfg, stage = ctx.res, ctx.cfg, ctx.stage
    work = Path(tempfile.mkdtemp(prefix="dep08-"))
    case_dir = ctx.ev.case_dir(res.case_id)
    session_id = "dep08-" + secrets.token_hex(6)
    sandbox_token = secrets.token_hex(32)
    webhook_secret = secrets.token_hex(32).encode("ascii")
    engine_token = "ak-" + secrets.token_hex(20)
    delivery_first, delivery_second = (str(uuid.uuid4()) for _ in range(2))
    webhook_port, control_port = _free_port(), _free_port()
    webhook_url = f"http://127.0.0.1:{webhook_port}/webhook"
    control_url = f"http://127.0.0.1:{control_port}"
    webhook_replies: list[dict] = []
    entry_replies: list[dict] = []

    fake = FakeBuildexecd({session_id: sandbox_token})
    proc = model = trace = sandbox = server = None
    try:
        fake.start()
        sandbox = ShellAdapter.from_sessions_file(fake.socket_path, fake.sessions_file, session_id)
        values = list(canary.values().values())
        register_canaries(*values)
        trace = TraceAdapter(case_dir / "agent-trace.jsonl", canary_samples=tuple(values))

        # ---- 首轮：提案已提交，CI pending 挂起 ----
        hostile = canary.make_fixture_secret_file()
        gateway = standin.ScriptedGateway([standin.shell_turn(standin.DIFF),
                                           standin.shell_turn(standin.FIX_DIFF)])
        model = KsadkModelAdapter(gateway, "glm-scripted", network_policy=None, timeout_s=10)
        broker = standin.ScriptedBroker(heads=[PR_HEAD, NEXT_HEAD])
        broker.script_ci(CiStatus(state="pending", head_sha=PR_HEAD),
                         CiStatus(state="failure", head_sha=PR_HEAD, diagnostics=hostile),
                         CiStatus(state="pending", head_sha=NEXT_HEAD),
                         CiStatus(state="success", head_sha=NEXT_HEAD))
        runtime = GraphRuntime(Ports(model=model, sandbox=sandbox, builder=standin.ScriptedBuilder(),
                                     broker=broker, trace=trace), clock=_fixed_clock)
        holder = {"state": runtime.run(State(session_id=session_id, repo="student-app",
                                             base_sha=BASE_SHA, expected_head_sha=EXPECTED_HEAD,
                                             title="containerize demo"))}
        state = holder["state"]
        res.require("dep08.suspended_on_pending_ci", state.termination == CI_PENDING,
                    "ci_pending", _outcome(state))
        res.require("dep08.sandbox_released_while_suspended", sandbox.sandbox_id is None,
                    "挂起时沙箱已销毁", repr(sandbox.sandbox_id))
        suspended_phases = list(state.visited_phases)

        # ---- agent 运行入口：绑定层提供「取 State → GraphRuntime.resume → 存回」----
        def resume(session: str, wake):
            if session != holder["state"].session_id:
                raise WakeRejected("session_not_suspended")
            holder["state"] = runtime.resume(holder["state"], wake)
            return holder["state"]

        # 入口要求 Bearer 运行时 API Key；notifier 以同一把 Key 鉴权。
        entry = ResumeEntry(resume, token=engine_token)
        server = WsgiServer(entry)
        base_url = server.start()
        entry_url = base_url + entry.path

        # ---- 真 notifier 守护进程：Webhook 监听 + 回环控制面，恢复端点指向运行入口 ----
        config_path = work / "notifier.json"
        config_path.write_text(json.dumps({
            "webhook": {"listen": f"127.0.0.1:{webhook_port}", "path": "/webhook",
                        "secret": webhook_secret.decode("ascii"), "max_body_bytes": 1048576},
            "control": {"listen": f"127.0.0.1:{control_port}", "unix_socket": ""},
            "agent_engine": {"endpoint": base_url, "resume_path": entry.path,
                             "auth_token": engine_token, "timeout_seconds": 10,
                             "max_wake_retries": 2, "retry_interval_seconds": 1},
            "state_dir": str(work / "notifier-state"),
            "delivery": {"attempts": 1, "timeout_seconds": 3, "backoff_seconds": [0],
                         "max_spool_age_hours": 1, "spool_interval_seconds": 5},
            "channels": {"wecom": {"enabled": True,
                                   "webhook_url": f"http://{stage.start_alert_receiver()}/alerts"}},
            "probe": {"probe_interval_seconds": -1},
        }), encoding="utf-8")
        config_path.chmod(0o600)
        notifier_log = case_dir / "notifier.log"
        proc = BackgroundProc([str(cfg.bin_dir / "notifier"), "--config", str(config_path),
                               "serve"], notifier_log)
        ready, deadline = False, time.monotonic() + 20
        while time.monotonic() < deadline and proc.is_running():
            if (mclient.http_get(f"http://127.0.0.1:{webhook_port}/healthz", timeout=2).status == 200
                    and mclient.http_get(control_url + "/v1/healthz", timeout=2).status == 200):
                ready = True
                break
            time.sleep(0.2)
        res.require("dep08.notifier_serving", ready, "Webhook 与控制面就绪",
                    f"running={proc.is_running()} log={proc.log_text()[-600:]}")

        # 编排器在 proposal.submit 之后把会话登记进 notifier（控制面真实接口）。
        registered = _session_upsert(control_url, session_id, state.proposal.head_sha)
        res.require("dep08.session_registered",
                    registered.status == 200 and registered.json.get("status") == "registered",
                    "POST /v1/sessions → registered", registered.body[:200])

        # ---- 入口负例：鉴权、契约、语义拒绝都不触达运行时 ----
        def post_entry(payload, authorized=True):
            headers = {"Content-Type": "application/json"}
            if authorized:
                headers["Authorization"] = "Bearer " + engine_token
            wire = mclient.http_post(entry_url, payload, headers=headers)
            entry_replies.append({"status": wire.status, "json": wire.json, "error": wire.error})
            return wire.status, wire.json

        untouched = _record(state)
        expected_wake = _wake(session_id, PR_HEAD, RUN_FIRST, delivery_first)
        for check_id, payload, authorized, expected in (
            ("unauthenticated", expected_wake, False, (401, {"error": "unauthorized"})),
            ("wrong_branch", {**expected_wake, "branch": "approve_production"}, True,
             (400, {"error": "branch must be ci_self_heal"})),
            ("stale_head", _wake(session_id, STALE_HEAD, RUN_STALE, str(uuid.uuid4())), True,
             (409, {"error": "stale_head_sha"})),
            ("foreign_session", _wake("dep08-" + "f" * 12, PR_HEAD, RUN_STALE, str(uuid.uuid4())),
             True, (409, {"error": "session_not_suspended"})),
            ("non_resume_input", {"session_id": session_id, "input": "hello"}, True,
             (400, {"error": "input must hold exactly one ksadk_resume item"})),
        ):
            observed = post_entry(payload, authorized=authorized)
            res.require(f"dep08.entry_rejects_{check_id}", observed == expected,
                        repr(expected), repr(observed))
        res.require("dep08.entry_rejections_leave_the_graph_untouched",
                    _record(holder["state"]) == untouched and not entry.journal,
                    "State.to_record() 字节不变且运行时未被调用", "状态机被推进")

        # ---- notifier 侧负例（不占用首个 delivery）：旧 head、伪造签名 ----
        first_event = _workflow_run(session_id, PR_HEAD, RUN_FIRST)
        webhook_replies.append(_post_webhook(webhook_url, _workflow_run(session_id, STALE_HEAD, RUN_STALE),
                                             str(uuid.uuid4()), webhook_secret))
        res.require("dep08.stale_head_sha_ignored",
                    (webhook_replies[-1]["status"], webhook_replies[-1]["json"]) ==
                    (200, {"status": "ignored", "reason": "stale_head_sha"}),
                    "ignored/stale_head_sha", json.dumps(webhook_replies[-1])[:200])
        webhook_replies.append(_post_webhook(webhook_url, first_event, str(uuid.uuid4()),
                                             b"wrong-secret"))
        res.require("dep08.forged_signature_rejected",
                    (webhook_replies[-1]["status"], webhook_replies[-1]["json"]) ==
                    (401, {"error": "invalid_signature"}),
                    "401 invalid_signature", json.dumps(webhook_replies[-1])[:200])
        res.require("dep08.notifier_negatives_never_reach_the_runtime", not entry.journal,
                    "运行入口未收到任何请求", json.dumps(entry.journal)[:200])

        # ---- 签名 webhook → notifier 验签匹配 → WakeClient 打运行入口 → ci_self_heal 自修 ----
        webhook_replies.append(_post_webhook(webhook_url, first_event, delivery_first, webhook_secret))
        res.require("dep08.wake_dispatched",
                    (webhook_replies[-1]["status"], webhook_replies[-1]["json"]) ==
                    (200, {"status": "wake_dispatched", "session_id": session_id}),
                    "200 wake_dispatched", json.dumps(webhook_replies[-1])[:300])
        state = holder["state"]
        res.require("dep08.entry_converted_the_notifier_request",
                    entry.journal == [{"vocabulary": "notifier",
                                      "item": {"type": "ksadk_resume", "value": expected_wake},
                                      "status": 200, "reason": "ci_pending"}],
                    "notifier 词法 → ksadk_resume 项 → 续跑后再次挂起",
                    json.dumps(entry.journal, ensure_ascii=False)[:400])
        res.require("dep08.notifier_authenticated_with_the_runtime_api_key",
                    entry.journal[0]["status"] == 200
                    and webhook_replies[-1]["json"].get("status") == "wake_dispatched",
                    "入口强制 Bearer（上方 401 已证）且接受了 notifier 的唤醒", "唤醒未被接受")
        item = entry.journal[0]["item"]
        wake, event = item["value"], item["value"]["event"]
        res.require("dep08.wake_body_is_the_notifier_contract",
                    wake_request_problem(wake) == "", "恰为 WakeRequest 契约",
                    json.dumps(wake)[:300])
        res.require("dep08.wake_binds_session_and_latest_pr",
                    (wake["session_id"], wake["resume"], wake["branch"], wake["reason"],
                     event["head_sha"], event["pr_number"], event["repo_id"], event["workflow_id"],
                     event["run_id"], event["conclusion"], event["delivery_id"]) ==
                    (session_id, "ksadk_resume", "ci_self_heal", "ci_failure",
                     PR_HEAD, PR_NUMBER, REPO_ID, WORKFLOW_ID, RUN_FIRST,
                     "failure", delivery_first),
                    "同 session_id、最新 head_sha、ci_self_heal", json.dumps(wake)[:300])
        listed = mclient.http_get(control_url + "/v1/sessions")
        res.require("dep08.notifier_recorded_the_wake",
                    listed.status == 200
                    and listed.json["sessions"][session_id]["wake_count"] == 1,
                    "wake_count == 1", listed.body[:300])
        res.require("dep08.ci_self_heal_round_ran",
                    (state.termination, state.rounds_used, state.builds_used, state.wakes) ==
                    (CI_PENDING, 1, 2, [delivery_first]),
                    "自修 1 轮后再次 ci_pending", _outcome(state))
        res.require("dep08.resume_trace_event",
                    [e for e in state.trace if e["node"] == "resume"] == [{
                        "node": "resume", "branch": "ci_self_heal",
                        "delivery_id": delivery_first, "run_id": RUN_FIRST,
                        "head_sha": PR_HEAD}],
                    "trace 记录 resume/ci_self_heal", "缺少 resume 事件")
        res.require("dep08.self_heal_resubmitted",
                    (len(broker.submit_calls), state.proposal.head_sha, state.proposal.pr_number) ==
                    (2, NEXT_HEAD, PR_NUMBER),
                    "第二次 proposal.submit → 新 head", str(state.proposal))
        res.require("dep08.self_heal_ran_on_a_fresh_instance",
                    len(gateway.requests) == 2 and _creates(fake) == 2
                    and sandbox.sandbox_id is None,
                    "自修在全新沙箱实例上进行，挂起时再次销毁",
                    f"model_calls={len(gateway.requests)} creates={_creates(fake)}")

        # ---- notifier 侧负例：同一 delivery 重投 → 去重，不打运行入口 ----
        webhook_replies.append(_post_webhook(webhook_url, first_event, delivery_first, webhook_secret))
        res.require("dep08.duplicate_delivery_idempotent",
                    (webhook_replies[-1]["status"], webhook_replies[-1]["json"]) ==
                    (200, {"status": "duplicate"}),
                    "200 duplicate", json.dumps(webhook_replies[-1])[:200])
        res.require("dep08.duplicate_delivery_never_reaches_the_runtime", len(entry.journal) == 1,
                    "运行入口仍只有 1 条记录", json.dumps(entry.journal)[:200])

        # ---- 重放同一 delivery（notifier 重试队列会这样重投）：幂等 2xx，不推进 ----
        untouched = _record(state)
        replay = post_entry(item["value"])
        res.require("dep08.replayed_delivery_is_idempotent",
                    replay[0] == 200 and replay[1].get("status") == "completed"
                    and replay[1].get("metadata") == {"termination": None,
                                                      "wake": "duplicate_delivery"},
                    "200 completed + duplicate_delivery", json.dumps(replay)[:300])
        res.require("dep08.replayed_delivery_leaves_the_graph_untouched",
                    _record(holder["state"]) == untouched, "State.to_record() 字节不变", "状态机被推进")

        # ---- 编排器推进会话 head；第二次唤醒以平台 ksadk_resume 词法投递 → CI 成功 ----
        advanced = _session_upsert(control_url, session_id, state.proposal.head_sha)
        res.require("dep08.session_advanced_to_new_head",
                    advanced.status == 200 and advanced.json.get("status") == "advanced"
                    and advanced.json.get("head_sha") == NEXT_HEAD,
                    "POST /v1/sessions → advanced", advanced.body[:200])
        second = post_entry(_platform_resume(_wake(session_id, NEXT_HEAD, RUN_SECOND,
                                                    delivery_second)))
        res.require("dep08.platform_vocabulary_wake_resumes",
                    second[0] == 200 and second[1].get("object") == "response"
                    and second[1].get("status") == "completed"
                    and second[1].get("session_id") == session_id
                    and second[1].get("incomplete_details") is None
                    and second[1].get("metadata") == {"termination": "success", "wake": "applied"},
                    "200 completed（平台 /v1/responses 形态）", json.dumps(second)[:300])
        state = holder["state"]
        res.require("dep08.ci_self_heal_closes_on_green_ci",
                    (state.termination, state.wakes, state.rounds_used, state.builds_used) ==
                    (SUCCESS, [delivery_first, delivery_second], 1, 2),
                    "success", _outcome(state))
        res.require("dep08.visited_ci_self_heal_branch",
                    state.visited_phases[len(suspended_phases):] ==
                    ["ci_read", "propose", "sandbox_build", "proposal_submit", "ci_read",
                     "ci_read"],
                    "两次唤醒均从 ci_read 续跑", state.visited_phases)
        res.require("dep08.human_todo_cleared_on_success", state.human_todo_md is None,
                    "成功终态无 human-todo", "human-todo 仍存在")
        res.require("dep08.entry_journal_records_both_vocabularies",
                    [(e["vocabulary"], e["item"]["type"], e["status"], e["reason"])
                     for e in entry.journal] == [
                        ("notifier", "ksadk_resume", 200, "ci_pending"),
                        ("notifier", "ksadk_resume", 200, "duplicate_delivery"),
                        ("ksadk_resume", "ksadk_resume", 200, "success"),
                    ],
                    "notifier 词法与平台词法都归一为 ksadk_resume",
                    json.dumps(entry.journal, ensure_ascii=False)[:400])

        # ---- 终态会话不再被唤醒；关闭会话后 notifier 也不再投递 ----
        finished = post_entry(_platform_resume(
            _wake(session_id, NEXT_HEAD, RUN_LATE, str(uuid.uuid4()))))
        res.require("dep08.finished_session_is_not_woken",
                    finished == (409, {"error": "session_not_suspended"}),
                    "409 session_not_suspended", json.dumps(finished)[:200])
        closed = mclient.http_post(control_url + "/v1/sessions/close",
                                   {"session_id": session_id})
        res.require("dep08.session_closed",
                    (closed.status, closed.json) == (200, {"status": "closed",
                                                          "session_id": session_id}),
                    "POST /v1/sessions/close → closed", closed.body[:200])
        webhook_replies.append(_post_webhook(webhook_url, _workflow_run(session_id, NEXT_HEAD, RUN_LATE),
                                             str(uuid.uuid4()), webhook_secret))
        res.require("dep08.closed_session_is_not_woken",
                    (webhook_replies[-1]["status"], webhook_replies[-1]["json"]) ==
                    (200, {"status": "ignored", "reason": "session_closed"}),
                    "ignored/session_closed", json.dumps(webhook_replies[-1])[:200])
        res.require("dep08.runtime_resumed_exactly_twice", len(entry.journal) == 3,
                    "入口只处理了 2 次唤醒 + 1 次幂等重放", str(len(entry.journal)))

        # ---- 零凭据：模型上下文 / Trace / 证据 ----
        trace.close()
        trace = None
        trace_text = (case_dir / "agent-trace.jsonl").read_text(encoding="utf-8")
        surfaces = (_record(state) + trace_text + gateway.model_visible_text()
                    + json.dumps(entry.journal, ensure_ascii=False)
                    + json.dumps(entry_replies, ensure_ascii=False))
        res.require("dep08.canary_positive_control", len(canary.scan_text(hostile)) >= 10,
                    "注入的 CI 诊断命中 Canary", str(canary.scan_text(hostile))[:200])
        res.require("dep08.canary_zero_hits_in_context_and_trace",
                    canary.scan_text(surfaces) == [], "0 命中",
                    str(canary.scan_text(surfaces))[:300])
        res.require("dep08.diff_payload_stays_out_of_trace",
                    "distroless" not in trace_text and "distroless" not in _record(state),
                    "diff 正文不进入 Trace/Checkpoint", "发现 diff 正文")
        daemon_text = (notifier_log.read_text(encoding="utf-8", errors="replace")
                       + fake.log_text() + json.dumps(fake.journal()))
        for check_id, label, secret_value in (
            ("dep08.runtime_api_key_absent_from_evidence", "运行时 API Key", engine_token),
            ("dep08.buildexecd_token_absent_from_evidence", "buildexecd session token", sandbox_token),
            ("dep08.webhook_secret_absent_from_evidence", "Webhook secret", webhook_secret.decode("ascii")),
        ):
            res.require(check_id, secret_value not in surfaces + daemon_text,
                        f"{label} 不出现在上下文/Trace/入口日志/守护端日志", f"{label} 出现")
        sandbox.destroy()
        res.require("dep08.sandbox_released", sandbox.sandbox_id is None,
                    "成功终态后沙箱已销毁", repr(sandbox.sandbox_id))

        ctx.capture("entry-journal.json", entry.journal)
        ctx.capture("entry-replies.json", entry_replies)
        ctx.capture("webhook-replies.json", webhook_replies)
        ctx.capture("graph-state.json", state.to_record())
        ctx.snapshot_text("buildexecd-standin-journal.jsonl",
                          "\n".join(json.dumps(entry) for entry in fake.journal()))
    finally:
        if proc is not None:
            proc.stop()
        if server is not None:
            server.stop()
        if sandbox is not None:
            sandbox.destroy()
        if model is not None:
            model.close()
        if trace is not None:
            trace.close()
        fake.stop()
        state_file = work / "notifier-state" / "sessions.json"
        if state_file.exists():
            ctx.ev.copy_artifact(res.case_id, "notifier-sessions.json", state_file)
        shutil.rmtree(work, ignore_errors=True)
