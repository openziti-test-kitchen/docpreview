#!/usr/bin/env python3
"""Tell nfpreview that a CI run has a report for it: POST {"repo", "run_id"} to /webhook/github/run.

Two ways to reach nfpreview, picked by the environment:

  NFPREVIEW_WEBHOOK_IDENTITY set   dial over OpenZiti. The value is an enrolled OpenZiti identity,
                                   as JSON or as a path to the JSON file. For a zrok share, that is
                                   the identity of a zrok environment that has access to the share
                                   (~/.zrok2/identities/environment.json). Needs `pip install openziti`.
  otherwise                        HTTPS POST to --url.

  python run-hook.py --repo openziti/ziti-doc --run-id 123 \\
      [--service nfpreview] [--url https://nfpreview.shares.zrok.io/webhook/github/run]

In a workflow, run it after the step that uploads the report, with `if: failure()`. GITHUB_REPOSITORY
and GITHUB_RUN_ID fill --repo and --run-id. nfpreview looks the run up through the GitHub API, so
the request carries no secret.
"""

import argparse
import json
import os
import sys
import tempfile
import urllib.request

PATH = "/webhook/github/run"


def post_ziti(identity: str, service: str, body: bytes) -> str:
    import openziti

    path = identity
    tmp = None
    if identity.lstrip().startswith("{"):
        tmp = tempfile.NamedTemporaryFile("w", suffix=".json", delete=False)
        tmp.write(identity)
        tmp.close()
        path = tmp.name
    try:
        ctx, err = openziti.load(path)
        if err != 0:
            raise RuntimeError(f"loading the OpenZiti identity failed: {err}")
        sock = ctx.connect(service, timeout=60)
        try:
            request = (
                f"POST {PATH} HTTP/1.1\r\n"
                f"Host: {service}\r\n"
                "Content-Type: application/json\r\n"
                f"Content-Length: {len(body)}\r\n"
                "Connection: close\r\n\r\n"
            ).encode() + body
            sock.sendall(request)
            reply = b""
            while chunk := sock.recv(4096):
                reply += chunk
        finally:
            sock.close()
    finally:
        if tmp:
            os.unlink(tmp.name)
    status = reply.split(b"\r\n", 1)[0].decode(errors="replace")
    if " 202 " not in status + " ":
        raise RuntimeError(f"nfpreview answered: {status or '(nothing)'}")
    return status


def post_https(url: str, body: bytes) -> str:
    req = urllib.request.Request(url, data=body, method="POST",
                                 headers={"Content-Type": "application/json"})
    with urllib.request.urlopen(req, timeout=60) as resp:
        return f"HTTP {resp.status}"


def main() -> int:
    ap = argparse.ArgumentParser(description=__doc__.split("\n", 1)[0])
    ap.add_argument("--repo", default=os.environ.get("GITHUB_REPOSITORY"), help="owner/name")
    ap.add_argument("--run-id", type=int, default=int(os.environ.get("GITHUB_RUN_ID") or 0))
    ap.add_argument("--service", default=os.environ.get("NFPREVIEW_WEBHOOK_SERVICE", "nfpreview"),
                    help="OpenZiti service to dial: the zrok share token")
    ap.add_argument("--url", default=os.environ.get("NFPREVIEW_WEBHOOK_URL"),
                    help="HTTPS URL of the run hook, used when no identity is set")
    args = ap.parse_args()

    if not args.repo or args.run_id <= 0:
        ap.error("--repo and --run-id are required (or GITHUB_REPOSITORY and GITHUB_RUN_ID)")
    body = json.dumps({"repo": args.repo, "run_id": args.run_id}).encode()

    identity = os.environ.get("NFPREVIEW_WEBHOOK_IDENTITY", "").strip()
    if identity:
        status = post_ziti(identity, args.service, body)
        print(f"run hook over OpenZiti service {args.service!r}: {status}")
    elif args.url:
        status = post_https(args.url, body)
        print(f"run hook over HTTPS: {status}")
    else:
        ap.error("set NFPREVIEW_WEBHOOK_IDENTITY or pass --url")
    return 0


if __name__ == "__main__":
    sys.exit(main())
