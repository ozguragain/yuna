"""Ask one question through the real pipeline (prompt -> LLM -> guard).

    make ask Q="2025 Haziran ayında en çok satan 5 ürün?"
    make ask Q="..." --previous-sql "SELECT 1" --previous-error "missing FROM-clause"

Runs inside the ai-engine container, like smoke.py: the service has no published port.
"""

from __future__ import annotations

import argparse
import json
import os
import sys
import urllib.error
import urllib.request
import uuid
from typing import Any, Final

DEFAULT_BASE_URL: Final = "http://127.0.0.1:8000"


def _post(base_url: str, token: str, body: dict[str, Any], timeout_s: float) -> tuple[int, dict[str, Any]]:
    request = urllib.request.Request(
        f"{base_url}/v1/sql/generate",
        data=json.dumps(body).encode(),
        headers={"Content-Type": "application/json", "X-Internal-Token": token},
    )
    try:
        with urllib.request.urlopen(request, timeout=timeout_s) as response:
            return response.status, json.load(response)
    except urllib.error.HTTPError as exc:
        return exc.code, json.loads(exc.read() or b"{}")


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("question", nargs="*")
    parser.add_argument("--locale", default="tr", choices=("tr", "en"))
    parser.add_argument("--previous-sql", default=None)
    parser.add_argument("--previous-error", default=None)
    parser.add_argument("--base-url", default=DEFAULT_BASE_URL)
    parser.add_argument("--token", default=os.environ.get("AI_INTERNAL_TOKEN", ""))
    parser.add_argument("--timeout", type=float, default=180.0)
    args = parser.parse_args()

    text = " ".join(args.question).strip()
    if not text and not sys.stdin.isatty():
        text = sys.stdin.read().strip()
    if not text:
        parser.error('no question: make ask Q="…" (or pipe one in)')

    if not args.token:
        print("AI_INTERNAL_TOKEN is not set", file=sys.stderr)
        return 2

    body: dict[str, Any] = {
        "request_id": f"req_{uuid.uuid4().hex[:12]}",
        "question": text,
        "user_context": {"locale": args.locale},
    }
    if args.previous_sql:
        body["previous_attempt"] = {"sql": args.previous_sql, "error": args.previous_error}

    status, payload = _post(args.base_url, args.token, body, args.timeout)
    error = payload.get("error")
    if error:
        # A reject is a correct pipeline outcome, not a failure: ask exits 0 either way.
        print(f"{status} {error['code']}: {error['message']}")
        return 0 if error["code"] == "NO_RELEVANT_SCHEMA" else 1

    model = payload["model"]
    print(payload["sql"].strip().rstrip(";") + ";\n")
    if payload.get("explanation"):
        print(f"-- {payload['explanation']}\n")
    print(f"-- {model['provider']} / {model['name']} · {payload['latency_ms']} ms")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
