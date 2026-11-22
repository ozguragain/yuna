"""Golden-set smoke test for POST /v1/sql/generate.

Runs inside the ai-engine container against 127.0.0.1:8000, so it works before the
service is reachable from the host. Prints a markdown table for the eval baseline.

    docker compose run --rm ai-engine python scripts/smoke.py --out /eval/baseline.md
    docker compose run --rm -T ai-engine python scripts/smoke.py --label ddl --json > eval/smoke_ddl.jsonl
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


def _health(base_url: str) -> dict[str, Any]:
    with urllib.request.urlopen(f"{base_url}/healthz", timeout=10) as response:
        return json.load(response)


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
        refs = payload.get("context_refs") or {}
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
                "tables": refs.get("tables") or [],
                "glossary": refs.get("glossary") or [],
                "examples": refs.get("examples") or [],
                "prompt_chars": payload.get("prompt_chars", 0),
                "fallback": payload.get("retrieval_fallback", False),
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
    parser.add_argument("--label", default=None, help="expected retrieval_mode; exit 2 when it differs")
    parser.add_argument("--json", action="store_true", help="print JSONL instead of a markdown table")
    args = parser.parse_args()

    if not args.token:
        print("AI_INTERNAL_TOKEN is not set", file=sys.stderr)
        return 2

    health = _health(args.base_url)
    # A label that does not match the running server measures the wrong arm, and the
    # numbers look plausible; refusing here is cheaper than a retracted week.
    if args.label is not None and health.get("retrieval_mode") != args.label:
        print(
            f"stale container: expected {args.label}, got {health.get('retrieval_mode')}",
            file=sys.stderr,
        )
        return 2

    golden = yaml.safe_load(args.golden.read_text(encoding="utf-8"))
    rows = _rows(golden, args.base_url, args.token, args.timeout)
    report = _report(rows, f"{health.get('llm_mode')} / {len(rows)} cases")

    if args.json:
        # One JSON object per line; stdout stays parseable, progress went to stderr.
        meta = {
            "label": args.label or health.get("retrieval_mode"),
            "retrieval_mode": health.get("retrieval_mode"),
            "embed_model": health.get("embed_model"),
            "llm_mode": health.get("llm_mode"),
            "dump_fingerprint": health.get("dump_fingerprint"),
            "dump_tables": health.get("dump_tables"),
            "cases": len(rows),
        }
        print(json.dumps({"meta": meta}))
        for row in rows:
            print(json.dumps(row))
    else:
        print(report)

    if args.out:
        args.out.parent.mkdir(parents=True, exist_ok=True)
        args.out.write_text(report, encoding="utf-8")

    broken = [row["id"] for row in rows if row["http"] >= 500]
    if broken:
        print(f"transport failures: {', '.join(broken)}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
