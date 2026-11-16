"""Golden-set smoke test for POST /v1/sql/generate (WEEK2.md Day 4).

Runs inside the ai-engine container against 127.0.0.1:8000, so it works before the
service is reachable from the host. Prints a markdown table for eval/baseline_*.md.

    docker compose run --rm ai-engine python scripts/smoke.py --out /eval/baseline.md
"""

from __future__ import annotations

import argparse
import json
import os
import statistics
import sys
import time
import urllib.error
import urllib.request
from pathlib import Path
from typing import Any, Final

import yaml

DEFAULT_GOLDEN: Final = Path("/eval/golden_set.yaml")
DEFAULT_BASE_URL: Final = "http://127.0.0.1:8000"
SQL_PREVIEW: Final = 60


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


def _cell(value: object) -> str:
    return str(value).replace("|", r"\|").replace("\n", " ").strip()


def _rows(golden: list[dict[str, Any]], base_url: str, token: str, timeout_s: float) -> list[dict[str, Any]]:
    rows: list[dict[str, Any]] = []
    for case in golden:
        case_id = case["id"]
        started = time.perf_counter()
        status, payload = _post(
            base_url,
            token,
            # RequestID is ^req_[A-Za-z0-9]{6,64}$ — no underscores in the suffix.
            {"request_id": f"req_smoke{case_id}", "question": case["question"]},
            timeout_s,
        )
        elapsed_ms = int((time.perf_counter() - started) * 1000)
        error = payload.get("error", {})
        rows.append(
            {
                "id": case_id,
                "bucket": case.get("bucket", "-"),
                "http": status,
                "code": error.get("code") or "OK",
                "message": error.get("message") or "",
                "can_answer": payload.get("sql") is not None,
                "latency_ms": payload.get("latency_ms", elapsed_ms),
                "sql": payload.get("sql") or "",
            }
        )
        print(f"{case_id} {status} {rows[-1]['latency_ms']}ms {rows[-1]['code']} {rows[-1]['message']}", file=sys.stderr)
    return rows


def _report(rows: list[dict[str, Any]], model: str) -> str:
    lines = [
        "| id | bucket | http | code | latency_ms | sql |",
        "|---|---|---|---|---|---|",
    ]
    for row in rows:
        sql = _cell(row["sql"])[:SQL_PREVIEW]
        lines.append(
            f"| {row['id']} | {row['bucket']} | {row['http']} | {row['code']} "
            f"| {row['latency_ms']} | {sql or '—'} |"
        )

    latencies = sorted(row["latency_ms"] for row in rows)
    answered = sum(1 for row in rows if row["can_answer"])
    lines += [
        "",
        f"- model: `{model}`",
        f"- answered: {answered}/{len(rows)}",
        f"- latency_ms: min {latencies[0]}, median {int(statistics.median(latencies))}, max {latencies[-1]}",
    ]
    return "\n".join(lines) + "\n"


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--golden", type=Path, default=DEFAULT_GOLDEN)
    parser.add_argument("--base-url", default=DEFAULT_BASE_URL)
    parser.add_argument("--token", default=os.environ.get("AI_INTERNAL_TOKEN", ""))
    parser.add_argument("--timeout", type=float, default=180.0)
    parser.add_argument("--out", type=Path, default=None, help="write the markdown table here")
    args = parser.parse_args()

    if not args.token:
        print("AI_INTERNAL_TOKEN is not set", file=sys.stderr)
        return 2

    golden = yaml.safe_load(args.golden.read_text(encoding="utf-8"))
    rows = _rows(golden, args.base_url, args.token, args.timeout)

    health = json.load(urllib.request.urlopen(f"{args.base_url}/healthz", timeout=10))
    report = _report(rows, f"{health.get('llm_mode')} / {len(rows)} cases")

    if args.out:
        args.out.parent.mkdir(parents=True, exist_ok=True)
        args.out.write_text(report, encoding="utf-8")
    print(report)

    broken = [row["id"] for row in rows if row["http"] >= 500]
    if broken:
        print(f"transport failures: {', '.join(broken)}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
