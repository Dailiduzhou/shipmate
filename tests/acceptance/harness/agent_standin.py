"""Deterministic stand-ins for the agent ports that have no offline real counterpart.

The binding tests and DEP08 drive the real ``agent/`` runtime and adapters. Only three
external dependencies are replaced by scripted objects, none of which is a boundary under
judgment there:

    ``ScriptedGateway``  the LLM transport (``ksadk.model_gateway`` ``complete`` coroutine)
    ``ScriptedBuilder``  the build executor (buildexecd ``/v1/builds``)
    ``ScriptedBroker``   the GitHub-backed devops-broker four-action plane

Webhook verification, session matching and the wake client run as the real ``notifier``
binary; the shell, trace and model bindings are the real adapter code.
"""

from __future__ import annotations

import json
from dataclasses import dataclass, field
from typing import Any, Sequence

from agent.adapters.ports import BuildOutcome, CiStatus, ProposalSubmitResult

REPO_FILES = {
    "go.mod": b"module example.com/demo\n\ngo 1.23\n",
    "main.go": b"package main\n\nfunc main() {}\n",
}

DIFF = (
    "diff --git a/Dockerfile b/Dockerfile\n"
    "new file mode 100644\n"
    "--- /dev/null\n"
    "+++ b/Dockerfile\n"
    "@@ -0,0 +1,3 @@\n"
    "+FROM golang:1.23 AS build\n"
    "+FROM gcr.io/distroless/static\n"
    "+COPY --from=build /app /app\n"
)

FIX_DIFF = (
    "diff --git a/Dockerfile b/Dockerfile\n"
    "new file mode 100644\n"
    "--- /dev/null\n"
    "+++ b/Dockerfile\n"
    "@@ -0,0 +1,4 @@\n"
    "+FROM golang:1.23 AS build\n"
    "+FROM gcr.io/distroless/static\n"
    "+COPY --from=build /app /app\n"
    "+USER 10001:10001\n"
)


@dataclass(frozen=True)
class _Usage:
    total_tokens: int


@dataclass(frozen=True)
class _Call:
    id: str
    name: str
    arguments: str


@dataclass(frozen=True)
class _Response:
    content: str = ""
    finish_reason: str = "stop"
    usage: _Usage = field(default_factory=lambda: _Usage(0))
    tool_calls: tuple = ()


def shell_turn(diff: str, usage: int = 120) -> _Response:
    """One model turn that calls the fixed ``shell`` tool with ``unified_diff``."""
    return _Response(tool_calls=(_Call("call", "shell", json.dumps({"unified_diff": diff})),),
                     usage=_Usage(usage))


class ScriptedGateway:
    """One scripted response per gateway call; any extra call is a test failure."""

    def __init__(self, responses: Sequence[Any]):
        self.responses = list(responses)
        self.requests: list[dict] = []

    async def complete(self, model, **kwargs):
        self.requests.append({"model": model, **kwargs})
        if not self.responses:
            raise AssertionError("unexpected extra model call: the ledger let the graph run too far")
        return self.responses.pop(0)

    def model_visible_text(self) -> str:
        return json.dumps([request["messages"] for request in self.requests], ensure_ascii=False)


class ScriptedBuilder:
    """Every build succeeds; each call is recorded with the snapshot it consumed."""

    def __init__(self):
        self.calls: list[dict] = []

    def build(self, snapshot_id, preset, timeout_s) -> BuildOutcome:
        self.calls.append({"snapshot_id": snapshot_id, "preset": preset, "timeout_s": timeout_s})
        return BuildOutcome(ok=True, summary="build ok")


class ScriptedBroker:
    """In-memory tree, scripted ``ci.read`` statuses and one PR head per ``proposal.submit``."""

    def __init__(self, *, pr_number: int = 7, heads: Sequence[str]):
        self.pr_number = pr_number
        self.heads = list(heads)
        self.ci_script: list[CiStatus] = []
        self.ci_seen: list[CiStatus] = []
        self.submit_calls: list[dict] = []

    def script_ci(self, *statuses: CiStatus) -> None:
        self.ci_script.extend(statuses)

    def repo_read(self, paths) -> dict[str, bytes]:
        return dict(REPO_FILES)

    def workspace(self, diff):
        files = dict(REPO_FILES)
        if diff:
            files["Dockerfile"] = "".join(line[1:] for line in diff.splitlines(True)
                                          if line.startswith("+") and not line.startswith("+++")).encode()
        return files

    def sandbox_build(self, snapshot_id, preset):
        raise NotImplementedError("sandbox.build is delegated to the BuildExecutor port")

    def proposal_submit(self, base_sha, expected_head_sha, title, diff) -> ProposalSubmitResult:
        self.submit_calls.append({
            "base_sha": base_sha, "expected_head_sha": expected_head_sha,
            "title": title, "diff": diff,
        })
        head = self.heads.pop(0) if len(self.heads) > 1 else self.heads[0]
        return ProposalSubmitResult(pr_number=self.pr_number, head_sha=head,
                                   summary="managed PR created")

    def ci_read(self) -> CiStatus:
        if not self.ci_script:
            raise AssertionError("unexpected extra ci.read: the ledger let the graph run too far")
        status = self.ci_script.pop(0)
        self.ci_seen.append(status)
        return status


__all__ = ["DIFF", "FIX_DIFF", "REPO_FILES", "ScriptedBroker", "ScriptedBuilder",
           "ScriptedGateway", "shell_turn"]
