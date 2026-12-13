"""Loopback-only client for the Go F02 integration test."""

import http.client
import json
from pathlib import Path
import ssl
import sys
from urllib.parse import urlsplit

from agent.adapters.broker_mcp_adapter import BrokerMCPAdapter


def main(origin: str, work: Path):
    url = urlsplit(origin)
    if url.hostname != "127.0.0.1":
        raise ValueError("F02 fixture requires a loopback server")
    tokens = json.loads((work / "tokens.json").read_text(encoding="utf-8"))
    adapter = BrokerMCPAdapter(origin, work / "ca.pem", work / "agent.pem", work / "agent.key", tokens["valid"])
    tools = adapter.list_tools()
    assert [t["name"] for t in tools] == ["repo.read"]
    assert tools[0]["inputSchema"]["oneOf"] == [{"required": ["paths"]}, {"required": ["workspace_diff"]}]
    val = adapter.repo_read(["README.md"])
    expected = [{"path": "README.md", "content": "fixture source\n[REDACTED:github_token]\n"}]
    assert val == expected
    print("initialize, initialized, tools/list, tools/call: repo.read HTTP 200, source redacted")

    def raw(body, auth, identity="agent", *, version="2025-06-18", origin_header=None):
        ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
        ctx.load_verify_locations(cafile=str(work / "ca.pem"))
        ctx.minimum_version = ssl.TLSVersion.TLSv1_3
        if identity:
            ctx.load_cert_chain(str(work / (identity + ".pem")), str(work / (identity + ".key")))
        conn = http.client.HTTPSConnection(url.hostname, url.port, context=ctx, timeout=5)
        try:
            headers = {
                "Content-Type": "application/json",
                "Accept": "application/json, text/event-stream",
                "MCP-Protocol-Version": version,
            }
            if auth is not None:
                headers["Authorization"] = auth
            if origin_header is not None:
                headers["Origin"] = origin_header
            conn.request("POST", "/mcp", body, headers)
            reply = conn.getresponse()
            return reply.status, json.loads(reply.read(4096))
        finally:
            conn.close()

    def call(arguments, name="repo.read"):
        return ('{"jsonrpc":"2.0","id":"check","method":"tools/call",'
                '"params":{"name":"' + name + '","arguments":' + arguments + '}}')

    args = '{"paths":["README.md"]}'
    body = call(args)
    for label, identity, token in (
        ("forged token", "agent", "Z" * 43),
        ("revoked token", "agent", tokens["revoked"]),
        ("expired token", "agent", tokens["expired"]),
        ("cross-identity token", "other", tokens["valid"]),
    ):
        assert raw(body, "Bearer " + token, identity) == (403, {"code": "ERR_AUTH_INVALID"})
        print(label + ": HTTP 403")
    assert raw(body, None) == (401, {"code": "ERR_AUTH_INVALID"})
    assert raw(body, tokens["valid"]) == (401, {"code": "ERR_AUTH_INVALID"})
    print("missing or malformed Authorization: HTTP 401")
    auth = "Bearer " + tokens["valid"]
    assert raw(call('{"paths":["README.md"],"session_id":"elsewhere"}'), auth)[0] == 400
    assert raw(call('{"paths":["README.md"],"base_sha":"' + "d" * 40 + '"}'), auth)[0] == 400
    assert raw(call('{"paths":["README.md"],"paths":["other.md"]}'), auth)[0] == 400
    print("binding overrides and duplicate JSON keys: HTTP 400")
    status, unknown = raw(call(args, "not-a-tool"), auth)
    assert (status, unknown["id"], unknown["error"]["code"]) == (400, "check", -32602)
    assert raw(body, auth, version="obsolete")[0] == 400
    assert raw(body, auth, origin_header="https://fixture.invalid")[0] == 403
    print("unavailable tool, unsupported protocol header and non-native Origin: rejected")
    try:
        raw(body, auth, identity=None)
    except ssl.SSLError as err:
        assert "CERTIFICATE_REQUIRED" in str(err), type(err).__name__
        print("missing client certificate: TLS certificate required (no HTTP response)")
    else:
        raise AssertionError("request without mTLS certificate reached HTTP")


if __name__ == "__main__":
    main(sys.argv[1], Path(sys.argv[2]))
