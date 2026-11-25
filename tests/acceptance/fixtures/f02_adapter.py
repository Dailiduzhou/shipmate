"""Loopback-only client for the Go F02 integration test."""

import http.client
import json
from pathlib import Path
import ssl
import sys
from urllib.parse import urlsplit

from agent.adapters.broker_repo_read import BrokerReadError, BrokerRepoRead


def main(origin: str, work: Path):
    if urlsplit(origin).hostname != "127.0.0.1":
        raise ValueError("F02 fixture requires a loopback server")
    tokens = json.loads((work / "tokens.json").read_text(encoding="utf-8"))

    def adapter(identity, token):
        return BrokerRepoRead(origin, work / "ca.pem", work / (identity + ".pem"),
                              work / (identity + ".key"), token)

    val = adapter("agent", tokens["valid"]).repo_read(["README.md"])
    expected = [{"path": "README.md", "content": "fixture source\n[REDACTED:github_token]\n"}]
    assert val == expected
    print("valid adapter read: HTTP 200, source redacted")

    def denied(identity, token, status):
        try:
            adapter(identity, token).repo_read(["README.md"])
        except BrokerReadError as err:
            assert err.status == status, (err.status, status)
            assert token not in str(err)
        else:
            raise AssertionError("unexpected repo.read success")

    for label, identity, token in (
        ("forged token", "agent", "Z" * 43),
        ("revoked token", "agent", tokens["revoked"]),
        ("expired token", "agent", tokens["expired"]),
        ("cross-identity token", "other", tokens["valid"]),
    ):
        denied(identity, token, 403)
        print(label + ": HTTP 403")

    def raw(body, auth, client_cert=True):
        url = urlsplit(origin)
        ctx = ssl.create_default_context(cafile=str(work / "ca.pem"))
        ctx.minimum_version = ssl.TLSVersion.TLSv1_3
        if client_cert:
            ctx.load_cert_chain(str(work / "agent.pem"), str(work / "agent.key"))
        conn = http.client.HTTPSConnection(url.hostname, url.port, context=ctx, timeout=5)
        try:
            headers = {"Content-Type": "application/json"}
            if auth is not None:
                headers["Authorization"] = auth
            conn.request("POST", "/v1/repo.read", body, headers)
            return conn.getresponse().status
        finally:
            conn.close()

    body = '{"paths":["README.md"]}'
    assert raw(body, None) == 401
    assert raw(body, tokens["valid"]) == 401
    print("missing or malformed Authorization: HTTP 401")
    auth = "Bearer " + tokens["valid"]
    assert raw('{"paths":["README.md"],"session_id":"elsewhere"}', auth) == 400
    assert raw('{"paths":["README.md"],"base_sha":"' + "d" * 40 + '"}', auth) == 400
    assert raw('{"paths":["README.md"],"paths":["other.md"]}', auth) == 400
    print("binding overrides and duplicate JSON keys: HTTP 400")
    try:
        raw(body, auth, client_cert=False)
    except ssl.SSLError as err:
        assert "CERTIFICATE_REQUIRED" in str(err), type(err).__name__
        print("missing client certificate: TLS certificate required (no HTTP response)")
    else:
        raise AssertionError("request without mTLS certificate reached HTTP")


if __name__ == "__main__":
    main(sys.argv[1], Path(sys.argv[2]))
