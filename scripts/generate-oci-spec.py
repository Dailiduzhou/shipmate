#!/usr/bin/env python3
"""Resolve a Registry v2 image to a digest-pinned buildexecd -oci-image file."""

import argparse
import hashlib
import http.client
import json
import math
import os
from pathlib import Path
import re
import sys
import tempfile
import urllib.error
import urllib.parse
import urllib.request

MIRROR = "https://docker.m.daocloud.io"
INDEXES = ("application/vnd.oci.image.index.v1+json",
           "application/vnd.docker.distribution.manifest.list.v2+json")
MANIFESTS = ("application/vnd.oci.image.manifest.v1+json",
             "application/vnd.docker.distribution.manifest.v2+json")
ACCEPT = ", ".join((*INDEXES, *MANIFESTS))
DIGEST = re.compile(r"sha256:[0-9a-f]{64}")
COMPONENT = r"[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*"


class SpecError(Exception):
    """Only fixed, non-sensitive diagnostics may reach stderr."""


def parse_image(image, allow_tag):
    repo, sep, selector = image.partition("@")
    if sep:
        if not DIGEST.fullmatch(selector):
            raise SpecError("expected @sha256:<64 lowercase hex>")
    else:
        repo, sep, selector = image.rpartition(":")
        if not allow_tag or not sep or not re.fullmatch(r"\w[\w.-]{0,127}", selector, re.ASCII):
            raise SpecError("pin the image with @sha256:<digest> or explicitly use --allow-tag with repo:tag")
    if not all(re.fullmatch(COMPONENT, part) for part in repo.split("/")):
        raise SpecError("invalid repository path")
    return (repo if "/" in repo else "library/" + repo), selector


def https_url(url, *, query=False):
    parts = urllib.parse.urlsplit(url)
    if (not url.startswith("https://") or not parts.hostname or parts.username is not None
            or parts.port == 0 or "#" in url or (not query and "?" in url)
            or re.search(r"[\s\\\x00-\x1f\x7f]", url)):
        raise SpecError("expected an HTTPS endpoint without credentials or fragment")
    return url


def fetch(url, timeout, accept, token=None):
    request = urllib.request.Request(url, headers={"Accept": accept})
    if token:
        # urllib must never forward the bearer token to a redirect target.
        request.add_unredirected_header("Authorization", "Bearer " + token)
    with urllib.request.urlopen(request, timeout=timeout) as response:
        raw = response.read((8 << 20) + 1)
        if len(raw) > (8 << 20):
            raise SpecError("registry metadata exceeds 8 MiB")
        return raw, response.headers.get("Docker-Content-Digest")


def bearer_token(challenge, timeout):
    scheme, _, params = challenge.partition(" ")
    if scheme.lower() != "bearer":
        raise SpecError("registry requires Bearer authentication")
    fields = {key.lower(): value for key, value in
              urllib.request.parse_keqv_list(urllib.request.parse_http_list(params)).items()}
    realm = https_url(fields["realm"], query=True)
    args = {key: fields[key] for key in ("service", "scope") if key in fields}
    if args:
        realm += ("&" if "?" in realm else "?") + urllib.parse.urlencode(args)
    raw, _ = fetch(realm, timeout, "application/json")
    data = json.loads(raw)
    token = data.get("token") or data.get("access_token")
    if not isinstance(token, str) or not re.fullmatch(r"[!-~]+", token):
        raise SpecError("invalid registry bearer token")
    return token


def read_object(url, selector, timeout, accept=ACCEPT):
    try:
        raw, header = fetch(url, timeout, accept)
    except urllib.error.HTTPError as exc:
        if exc.code != 401:
            raise
        with exc:
            challenge = exc.headers.get("WWW-Authenticate", "")
        raw, header = fetch(url, timeout, accept, bearer_token(challenge, timeout))
    digest = "sha256:" + hashlib.sha256(raw).hexdigest()
    if (DIGEST.fullmatch(selector) and digest != selector) or (header and digest != header):
        raise SpecError("registry SHA-256 digest mismatch")
    return json.loads(raw), digest


def select_manifest(index, platform):
    if index["schemaVersion"] != 2:
        raise SpecError("unsupported image index version")
    for item in index["manifests"]:
        if "vnd.docker.reference.type" in item.get("annotations", {}):
            continue
        target = item.get("platform", {})
        if (target.get("os"), target.get("architecture")) == platform:
            return descriptor_digest(item)
    raise SpecError("no matching platform in image index")


def descriptor_digest(descriptor):
    digest = descriptor["digest"]
    if not DIGEST.fullmatch(digest):
        raise SpecError("invalid descriptor SHA-256 digest")
    return digest


def resolve(reference, image, *, mirror=MIRROR, platform="linux/amd64", timeout=30, allow_tag=False):
    if not re.fullmatch(r"[a-z][a-z0-9_-]{0,31}", reference):
        raise SpecError("invalid --reference")
    if not re.fullmatch(r"[a-z0-9_-]+/[a-z0-9_-]+", platform):
        raise SpecError("expected --platform os/arch")
    if not math.isfinite(timeout) or timeout <= 0:
        raise SpecError("--timeout must be positive")
    repo, selector = parse_image(image, allow_tag)
    base = f"{https_url(mirror).rstrip('/')}/v2/{repo}"
    target = tuple(platform.split("/"))
    manifest, digest = read_object(f"{base}/manifests/{selector}", selector, timeout)
    indexed = manifest["mediaType"] in INDEXES
    if indexed:
        selector = select_manifest(manifest, target)
        manifest, digest = read_object(f"{base}/manifests/{selector}", selector, timeout)
    if (manifest["mediaType"] not in MANIFESTS or manifest["schemaVersion"] != 2
            or not isinstance(manifest["layers"], list)):
        raise SpecError("expected a v2 image manifest")

    def blob(desc):
        pin = descriptor_digest(desc)
        return {"url": f"{base}/blobs/{pin}", "sha256": pin[7:]}

    config = blob(manifest["config"])
    if not indexed:
        # A direct image manifest carries no platform. Its config does.
        meta, _ = read_object(config["url"], manifest["config"]["digest"], timeout, "application/octet-stream")
        if (meta["os"], meta["architecture"]) != target:
            raise SpecError("image config does not match --platform")
    return {
        "reference": reference,
        "manifest": {"url": f"{base}/manifests/{digest}", "sha256": digest[7:]},
        "config": config,
        "layers": [blob(layer) for layer in manifest["layers"]],
    }


def emit(spec, out):
    data = json.dumps(spec, indent=2) + "\n"
    if len(data) > (1 << 20):
        raise SpecError("buildexecd spec exceeds 1 MiB")
    if out == "-":
        sys.stdout.write(data)
        return
    path = Path(out)
    fd, tmp_path = tempfile.mkstemp(dir=path.parent)
    try:
        with os.fdopen(fd, "wb") as tmp:
            tmp.write(data.encode())
            tmp.flush()
            os.fchmod(tmp.fileno(), 0o644)
            os.fsync(tmp.fileno())
        os.replace(tmp_path, path)
    except OSError:
        Path(tmp_path).unlink(missing_ok=True)
        raise
    fd = os.open(path.parent, os.O_RDONLY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def self_test():
    import io
    import unittest
    from email.message import Message
    from unittest.mock import patch

    def pin(raw):
        return "sha256:" + hashlib.sha256(raw).hexdigest()

    def response(raw):
        stream = io.BytesIO(raw)
        stream.headers = Message()
        return stream

    config = b'{"os":"linux","architecture":"amd64"}'
    manifest = json.dumps({
        "schemaVersion": 2, "mediaType": MANIFESTS[0], "config": {"digest": pin(config)},
        "layers": [{"digest": pin(b"one")}, {"digest": pin(b"two")}],
    }).encode()
    image = "python@" + pin(manifest)

    class Tests(unittest.TestCase):
        def setUp(self):
            patcher = patch("urllib.request.urlopen")
            self.open = patcher.start()
            self.addCleanup(patcher.stop)

        def test_inputs(self):
            self.assertEqual(parse_image(image, False), ("library/python", pin(manifest)))
            self.assertEqual(parse_image("org/app@" + pin(config), False)[0], "org/app")
            self.assertEqual(parse_image("python:3", True), ("library/python", "3"))
            for name, ref in [("python", "python:3"), ("A", image), ("a" * 33, image), ("bad!", image)]:
                with self.assertRaises(SpecError):
                    resolve(name, ref)
            for mirror in ("http://registry", "https://user@registry", "https://registry?q"):
                with self.assertRaises(SpecError):
                    resolve("python", image, mirror=mirror)
            self.open.assert_not_called()

        def test_index(self):
            target = {"os": "linux", "architecture": "amd64"}
            for media in INDEXES:
                raw = json.dumps({"schemaVersion": 2, "mediaType": media, "manifests": [
                    {"platform": target, "annotations": {"vnd.docker.reference.type": "attestation-manifest"}},
                    {"platform": dict(target, architecture="arm64"), "digest": pin(b"arm64")},
                    {"platform": target, "digest": pin(manifest)},
                ]}).encode()
                self.open.side_effect = [response(raw), response(manifest)]
                spec = resolve("python", "python@" + pin(raw))
                self.assertEqual(spec["manifest"]["sha256"], pin(manifest)[7:])
                self.assertEqual(self.open.call_args.args[0].full_url, spec["manifest"]["url"])
                with self.assertRaises(SpecError):
                    select_manifest(json.loads(raw), ("linux", "s390x"))

        def test_direct(self):
            self.open.side_effect = [response(manifest), response(config)]
            spec = resolve("python", "python:3", allow_tag=True, mirror=MIRROR + "/")
            self.assertEqual(spec["manifest"]["url"], MIRROR + "/v2/library/python/manifests/" + pin(manifest))
            self.assertEqual(self.open.call_args.args[0].full_url, spec["config"]["url"])
            self.open.side_effect = [response(manifest), response(config)]
            with self.assertRaisesRegex(SpecError, "platform"):
                resolve("python", image, platform="linux/arm64")

        def test_auth(self):
            headers = Message()
            headers["Www-Authenticate"] = ('Bearer realm="https://auth.invalid/token",'
                                           'service="registry",scope="repository:library/python:pull"')
            self.open.side_effect = [urllib.error.HTTPError("url", 401, "", headers, None),
                                     response(b'{"access_token":"fixture"}'), response(manifest), response(config)]
            resolve("python", image)
            first, auth, retry, _ = [call.args[0] for call in self.open.call_args_list]
            self.assertEqual(first.full_url, retry.full_url)
            self.assertEqual(urllib.parse.parse_qs(urllib.parse.urlsplit(auth.full_url).query),
                             {"service": ["registry"], "scope": ["repository:library/python:pull"]})
            self.assertEqual(retry.get_header("Authorization"), "Bearer fixture")
            self.assertNotIn("Authorization", retry.headers)

        def test_digest_mismatch(self):
            self.open.side_effect = [response(manifest + b" ")]
            with self.assertRaisesRegex(SpecError, "digest mismatch"):
                resolve("python", image)
            index = json.dumps({"schemaVersion": 2, "mediaType": INDEXES[0], "manifests": [
                {"platform": {"os": "linux", "architecture": "amd64"}, "digest": pin(manifest)}
            ]}).encode()
            self.open.side_effect = [response(index), response(manifest + b"\n")]
            with self.assertRaisesRegex(SpecError, "digest mismatch"):
                resolve("python", "python@" + pin(index))

        def test_output(self):
            self.open.side_effect = [response(manifest), response(config)]
            spec = resolve("python", image)
            self.assertEqual(set(spec), {"reference", "manifest", "config", "layers"})
            self.assertEqual(spec["reference"], "python")
            self.assertEqual(len(spec["layers"]), 2)
            for item, raw in zip([spec["manifest"], spec["config"], *spec["layers"]],
                                 [manifest, config, b"one", b"two"], strict=True):
                self.assertEqual(set(item), {"url", "sha256"})
                self.assertRegex(item["sha256"], r"^[0-9a-f]{64}$")
                self.assertEqual(item["sha256"], pin(raw)[7:])
                self.assertTrue(item["url"].endswith("/" + pin(raw)))
            with self.assertRaises(SpecError):
                descriptor_digest({"digest": "sha256:" + "A" * 64})

    result = unittest.TextTestRunner().run(unittest.defaultTestLoader.loadTestsFromTestCase(Tests))
    return int(not result.wasSuccessful())


def main():
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    parser.add_argument("--reference")
    parser.add_argument("--image")
    parser.add_argument("--allow-tag", action="store_true")
    parser.add_argument("--mirror", default=MIRROR)
    parser.add_argument("--platform", default="linux/amd64")
    parser.add_argument("--out", default="-")
    parser.add_argument("--timeout", default=30, type=float)
    parser.add_argument("--self-test", action="store_true")
    args = parser.parse_args()
    if args.self_test:
        return self_test()
    if not args.reference or not args.image:
        parser.error("--reference and --image are required")
    try:
        spec = resolve(args.reference, args.image, mirror=args.mirror, platform=args.platform,
                       timeout=args.timeout, allow_tag=args.allow_tag)
        emit(spec, args.out)
    except SpecError as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 1
    except urllib.error.HTTPError as exc:
        print(f"error: registry HTTP {exc.code}", file=sys.stderr)
        return 1
    except (OSError, http.client.HTTPException, ValueError, KeyError, TypeError, AttributeError,
            OverflowError, RecursionError):
        print("error: invalid registry response, endpoint or file I/O failure", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
