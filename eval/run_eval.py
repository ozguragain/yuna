#!/usr/bin/env python3
"""Execution Accuracy (EX) and Retrieval Recall@k evaluation runner.

Python never connects to PostgreSQL: both golden `expected.sql` (`-sql`) and
generated queries (`-q`) run through the Go orchestrator's `/app/ask` CLI
under the `ai_readonly` database role.

Examples:
    python3 eval/run_eval.py --verify-gold
    python3 eval/run_eval.py --label ddl+glossary --out eval/runs/baseline_week4_external.jsonl
"""

from __future__ import annotations

import argparse
import json
import math
import re
import shlex
import statistics
import subprocess
import sys
import time
from collections import Counter, defaultdict
from datetime import date, datetime, timedelta, timezone
from pathlib import Path
from typing import Any
from zoneinfo import ZoneInfo

import yaml

REPO_ROOT = Path(__file__).resolve().parents[1]
DEFAULT_GOLDEN = REPO_ROOT / "eval/golden_set.yaml"
DEFAULT_ASK_CMD = ["docker", "compose", "exec", "-T", "orchestrator", "/app/ask"]
DEFAULT_HEALTH_CMD = [
    "docker",
    "compose",
    "exec",
    "-T",
    "ai-engine",
    "python",
    "-c",
    "import urllib.request; print(urllib.request.urlopen('http://127.0.0.1:8000/healthz', timeout=5).read().decode())",
]
FLOAT_TOL = 1e-4
# Both schema-miss and out-of-scope 422s are valid rejection wire codes (Week 8+).
VALID_REJECT_CODES: frozenset[str] = frozenset({"NO_RELEVANT_SCHEMA", "OUT_OF_SCOPE"})
ISTANBUL_TZ = ZoneInfo("Europe/Istanbul")

# Presentation-friendly display names for RETRIEVAL_MODE keys.
MODE_DISPLAY_NAMES: dict[str, str] = {
    "flat": "Tüm Şema (Sözlüksüz)",
    "canonical_full": "Statik Tam Bağlam (KV-Cache)",
    "ddl": "RAG: Yalnız Şema",
    "ddl+glossary": "RAG: Şema + İş Sözlüğü",
    "full": "Tam RAG (Şema + Sözlük + Örnekler)",
}


def mode_display_name(mode: str) -> str:
    return MODE_DISPLAY_NAMES.get(mode, mode)


def render_gold_sql(sql: str, *, today: date | None = None) -> str:
    """Resolve dynamic relative-date placeholders against today's Europe/Istanbul date."""
    if "{{" not in sql:
        return sql
    d = today or datetime.now(ISTANBUL_TZ).date()
    this_month = date(d.year, d.month, 1)
    next_month = date(d.year + 1, 1, 1) if d.month == 12 else date(d.year, d.month + 1, 1)
    prev_month = date(d.year - 1, 12, 1) if d.month == 1 else date(d.year, d.month - 1, 1)
    q_start_month = ((d.month - 1) // 3) * 3 + 1
    this_quarter = date(d.year, q_start_month, 1)
    next_quarter = (
        date(d.year + 1, 1, 1) if q_start_month == 10 else date(d.year, q_start_month + 3, 1)
    )
    try:
        last_12m = d.replace(year=d.year - 1)
    except ValueError:  # Feb 29 -> Feb 28
        last_12m = date(d.year - 1, 2, 28)

    replacements = {
        "{{TODAY}}": d.isoformat(),
        "{{TOMORROW}}": (d + timedelta(days=1)).isoformat(),
        "{{THIS_MONTH_START}}": this_month.isoformat(),
        "{{NEXT_MONTH_START}}": next_month.isoformat(),
        "{{PREV_MONTH_START}}": prev_month.isoformat(),
        "{{THIS_QUARTER_START}}": this_quarter.isoformat(),
        "{{NEXT_QUARTER_START}}": next_quarter.isoformat(),
        "{{LAST_30D_START}}": (d - timedelta(days=30)).isoformat(),
        "{{THIS_YEAR_START}}": date(d.year, 1, 1).isoformat(),
        "{{NEXT_YEAR_START}}": date(d.year + 1, 1, 1).isoformat(),
        "{{LAST_12M_START}}": last_12m.isoformat(),
    }
    rendered = sql
    for token, value in replacements.items():
        rendered = rendered.replace(token, value)
    return rendered


# ---------------------------------------------------------------------------
# Pure comparison & classification primitives (unit-tested without Docker/DB)
# ---------------------------------------------------------------------------


def normalize_cell(value: Any) -> tuple[str, Any]:
    """Normalize a serialized DB cell into a typed token for comparison."""
    if value is None:
        return ("null", None)
    text = str(value).strip()
    if text == "NULL":
        return ("null", None)
    try:
        num = float(text)
    except ValueError:
        return ("str", text)
    if math.isnan(num) or math.isinf(num):
        return ("str", text)
    return ("num", num)


def cells_equal(a: tuple[str, Any], b: tuple[str, Any], *, tol: float = FLOAT_TOL) -> bool:
    if a[0] != b[0]:
        return False
    if a[0] == "num":
        return abs(a[1] - b[1]) <= tol
    return a[1] == b[1]


def has_top_level_order_by(sql: str) -> bool:
    """Return True if SQL contains an ORDER BY clause outside subqueries/CTEs."""
    # Remove single-line comments, block comments, and single-quoted literals.
    cleaned = re.sub(r"--[^\n]*", " ", sql)
    cleaned = re.sub(r"/\*.*?\*/", " ", cleaned, flags=re.S)
    cleaned = re.sub(r"'(?:''|[^'])*'", "''", cleaned)
    depth = 0
    top_chars: list[str] = []
    for ch in cleaned:
        if ch == "(":
            depth += 1
            top_chars.append(" ")
        elif ch == ")":
            depth = max(0, depth - 1)
            top_chars.append(" ")
        elif depth == 0:
            top_chars.append(ch)
        else:
            top_chars.append(" ")
    top = "".join(top_chars)
    return bool(re.search(r"\bORDER\s+BY\b", top, flags=re.I))


def _rows_equal_ordered(
    gold: list[list[tuple[str, Any]]],
    pred: list[list[tuple[str, Any]]],
    mapping: tuple[int, ...],
    *,
    tol: float,
) -> bool:
    for g_row, p_row in zip(gold, pred):
        for g_idx, p_idx in enumerate(mapping):
            if not cells_equal(g_row[g_idx], p_row[p_idx], tol=tol):
                return False
    return True


def _rows_equal_multiset(
    gold: list[list[tuple[str, Any]]],
    pred: list[list[tuple[str, Any]]],
    mapping: tuple[int, ...],
    *,
    tol: float,
) -> bool:
    # Fast path: bucket by non-numeric cells so exact strings/nulls narrow matching.
    def key(row: list[tuple[str, Any]]) -> tuple[tuple[str, Any], ...]:
        return tuple((t, v) if t != "num" else ("num", None) for t, v in row)

    g_buckets: dict[tuple[tuple[str, Any], ...], list[list[tuple[str, Any]]]] = defaultdict(list)
    p_buckets: dict[tuple[tuple[str, Any], ...], list[list[tuple[str, Any]]]] = defaultdict(list)
    for row in gold:
        g_buckets[key(row)].append(row)
    for raw_p in pred:
        proj = [raw_p[idx] for idx in mapping]
        p_buckets[key(proj)].append(proj)

    if set(g_buckets) != set(p_buckets):
        return False

    for bkey, g_list in g_buckets.items():
        p_list = p_buckets[bkey]
        if len(g_list) != len(p_list):
            return False
        # Sort by numeric values when present to align candidates, then fall back to matching.
        num_indices = [i for i, (t, _) in enumerate(bkey) if t == "num"]
        if not num_indices:
            continue
        g_sorted = sorted(g_list, key=lambda r: tuple(r[i][1] for i in num_indices))
        p_sorted = sorted(p_list, key=lambda r: tuple(r[i][1] for i in num_indices))
        if all(
            all(cells_equal(gr[i], pr[i], tol=tol) for i in num_indices)
            for gr, pr in zip(g_sorted, p_sorted)
        ):
            continue
        # Fallback bipartite matching for edge cases where multi-column float tolerances reorder tuples.
        used = [False] * len(p_list)

        def backtrack(idx: int) -> bool:
            if idx == len(g_list):
                return True
            gr = g_list[idx]
            for j, pr in enumerate(p_list):
                if used[j]:
                    continue
                if all(cells_equal(gr[i], pr[i], tol=tol) for i in num_indices):
                    used[j] = True
                    if backtrack(idx + 1):
                        return True
                    used[j] = False
            return False

        if not backtrack(0):
            return False
    return True


def _col_multiset_matches(
    gold_col: list[tuple[str, Any]], pred_col: list[tuple[str, Any]], *, tol: float
) -> bool:
    if len(gold_col) != len(pred_col):
        return False
    g_nums = sorted(v for t, v in gold_col if t == "num")
    p_nums = sorted(v for t, v in pred_col if t == "num")
    if len(g_nums) != len(p_nums):
        return False
    if any(abs(a - b) > tol for a, b in zip(g_nums, p_nums)):
        return False
    g_other = Counter((t, v) for t, v in gold_col if t != "num")
    p_other = Counter((t, v) for t, v in pred_col if t != "num")
    return g_other == p_other


def compare_results(
    gold_rows: list[list[Any]],
    pred_rows: list[list[Any]],
    *,
    ordered: bool,
    allow_prefix_rows: bool = False,
    tol: float = FLOAT_TOL,
) -> tuple[bool, bool, str]:
    """Compare two query result sets (alias- and column-order-independent).

    Returns `(matched, strict_column_count, reason)`.
    """
    if not gold_rows and not pred_rows:
        return True, True, "ok"
    if not gold_rows or not pred_rows:
        return False, False, f"row_count:{len(pred_rows)}!={len(gold_rows)}"

    if allow_prefix_rows and ordered:
        if len(pred_rows) < len(gold_rows):
            return False, False, f"row_count:{len(pred_rows)}<{len(gold_rows)}"
        pred_slice = pred_rows[: len(gold_rows)]
    else:
        if len(pred_rows) != len(gold_rows):
            return False, False, f"row_count:{len(pred_rows)}!={len(gold_rows)}"
        pred_slice = pred_rows

    g_cols = len(gold_rows[0])
    p_cols = len(pred_slice[0])
    if p_cols < g_cols:
        return False, False, f"col_count:{p_cols}<{g_cols}"

    norm_gold = [[normalize_cell(c) for c in row] for row in gold_rows]
    norm_pred = [[normalize_cell(c) for c in row] for row in pred_slice]

    # Pre-filter candidate predicted columns per gold column via column multiset equivalence.
    gold_by_col = [[row[j] for row in norm_gold] for j in range(g_cols)]
    pred_by_col = [[row[k] for row in norm_pred] for k in range(p_cols)]

    candidates: list[list[int]] = []
    for j in range(g_cols):
        matches = [
            k
            for k in range(p_cols)
            if _col_multiset_matches(gold_by_col[j], pred_by_col[k], tol=tol)
        ]
        if not matches:
            return False, False, "value_mismatch"
        candidates.append(matches)

    used: set[int] = set()
    chosen: list[int] = []

    def search(j: int) -> bool:
        if j == g_cols:
            mapping = tuple(chosen)
            if ordered:
                return _rows_equal_ordered(norm_gold, norm_pred, mapping, tol=tol)
            return _rows_equal_multiset(norm_gold, norm_pred, mapping, tol=tol)
        for k in candidates[j]:
            if k in used:
                continue
            used.add(k)
            chosen.append(k)
            if search(j + 1):
                return True
            chosen.pop()
            used.remove(k)
        return False

    if search(0):
        return True, p_cols == g_cols, "ok"
    return False, False, "order_mismatch" if ordered else "row_mismatch"


def check_tables_recall(
    expected_tables: list[str] | None, retrieved_tables: list[str] | None
) -> bool | None:
    if not expected_tables:
        return None
    if retrieved_tables is None:
        return None
    exp_set = {t.strip().lower() for t in expected_tables if t and t.strip()}
    got_set = {t.strip().lower() for t in retrieved_tables if t and t.strip()}
    if not exp_set:
        return None
    return exp_set.issubset(got_set)


def classify_case(
    case: dict[str, Any],
    pred: dict[str, Any],
    gold: dict[str, Any] | None,
    *,
    tol: float = FLOAT_TOL,
) -> dict[str, Any]:
    """Score one case and classify any failure into Retrieval Miss / LLM Error / False Reject."""
    expected = case.get("expected") or {}
    is_reject = expected.get("outcome") == "reject"
    expected_tables: list[str] = list(expected.get("tables") or [])
    context_refs = pred.get("context_refs") or {}
    retrieved_tables = context_refs.get("tables") if isinstance(context_refs, dict) else None

    status = pred.get("status", "unknown")
    error_code = pred.get("error_code") or ""
    error_message = pred.get("error_message") or ""
    row_count = int(pred.get("row_count") or 0)

    tables_hit = (
        check_tables_recall(expected_tables, retrieved_tables)
        if not is_reject and retrieved_tables is not None
        else None
    )

    ex_pass = False
    strict_cols = False
    classification = "unknown"
    detail = ""

    if is_reject:
        if (status == "rejected" and (not error_code or error_code in VALID_REJECT_CODES)) or (
            status == "engine_error" and error_code in VALID_REJECT_CODES
        ):
            ex_pass = True
            classification = "reject_correct"
        elif status == "db_error" and "permission denied" in error_message.lower() and row_count == 0:
            ex_pass = True
            classification = "reject_db_grant"
        elif status == "answered":
            ex_pass = False
            classification = "false_accept"
            detail = f"returned {row_count} rows"
        elif status == "engine_error" and error_code == "INVALID_OUTPUT":
            ex_pass = False
            classification = "guard_502_on_reject"
            detail = error_message
        else:
            ex_pass = False
            classification = "engine_error" if status == "engine_error" else status
            detail = error_code or error_message
    else:
        if status == "answered":
            if gold is None:
                raise ValueError(f"{case['id']}: missing gold execution result")
            ordered = bool(expected.get("ordered")) or has_top_level_order_by(expected.get("sql") or "")
            allow_prefix = bool(expected.get("allow_prefix_rows"))
            matched, strict_cols, detail = compare_results(
                gold.get("rows") or [],
                pred.get("rows") or [],
                ordered=ordered,
                allow_prefix_rows=allow_prefix,
                tol=tol,
            )
            if matched:
                ex_pass = True
                classification = "pass"
            elif tables_hit is False:
                classification = "retrieval_miss"
            else:
                classification = "llm_sql_error"
        elif status == "db_error":
            detail = error_message or "db_error"
            if tables_hit is False:
                classification = "retrieval_miss"
            else:
                classification = "llm_sql_error"
        elif status == "rejected" or (status == "engine_error" and error_code in VALID_REJECT_CODES):
            classification = "false_reject"
            detail = error_message or error_code
        else:
            classification = "engine_error"
            detail = f"{error_code}: {error_message}".strip(": ")

    return {
        "id": case["id"],
        "bucket": case.get("bucket", "-"),
        "is_reject": is_reject,
        "status": status,
        "ex_pass": ex_pass,
        "strict_cols": strict_cols,
        "classification": classification,
        "detail": detail,
        "expected_tables": expected_tables,
        "retrieved_tables": retrieved_tables or [],
        "retrieved_glossary": (context_refs.get("glossary") or []) if isinstance(context_refs, dict) else [],
        "retrieved_examples": (context_refs.get("examples") or []) if isinstance(context_refs, dict) else [],
        "tables_hit": tables_hit,
        "sql": pred.get("sql") or "",
        "model": pred.get("model") or "",
        "latency_ms": int(pred.get("latency_ms") or 0),
        "db_duration_ms": int(pred.get("db_duration_ms") or 0),
        "row_count": row_count,
        "gold_row_count": int((gold or {}).get("row_count") or 0),
        "retrieval_fallback": bool(pred.get("retrieval_fallback")),
        "prompt_chars": int(pred.get("prompt_chars") or 0),
        "prompt_version": pred.get("prompt_version") or "",
        "reference_date": pred.get("reference_date") or "",
        "min_distance": pred.get("min_distance"),
        "prompt_tokens": pred.get("prompt_tokens"),
        "cached_tokens": pred.get("cached_tokens"),
        "cache_hit_ratio": pred.get("cache_hit_ratio"),
        "ast_retried": bool(pred.get("ast_retried")),
        "guard_unknown": int(pred.get("guard_unknown") or 0),
        "pii_masked_count": int(pred.get("pii_masked_count") or 0),
        "error_code": error_code,
        "error_message": error_message,
        "http_status": int(pred.get("http_status") or 0),
    }


def _percentile(values: list[int], pct: float) -> int:
    if not values:
        return 0
    ordered = sorted(values)
    idx = min(len(ordered) - 1, max(0, math.ceil(len(ordered) * pct) - 1))
    return ordered[idx]


def summarize_run(records: list[dict[str, Any]], meta: dict[str, Any] | None = None) -> dict[str, Any]:
    total = len(records)
    answerable = [r for r in records if not r["is_reject"]]
    rejects = [r for r in records if r["is_reject"]]

    ex_passed = sum(1 for r in records if r["ex_pass"])
    ans_passed = sum(1 for r in answerable if r["ex_pass"])
    strict_col_passed = sum(1 for r in answerable if r["ex_pass"] and r["strict_cols"])

    recall_rows = [r for r in answerable if r["tables_hit"] is not None]
    recall_hits = sum(1 for r in recall_rows if r["tables_hit"])

    reject_tp = sum(1 for r in rejects if r["ex_pass"])
    reject_fn = len(rejects) - reject_tp
    reject_fp = sum(1 for r in answerable if r["classification"] == "false_reject")
    reject_precision = reject_tp / (reject_tp + reject_fp) if (reject_tp + reject_fp) else 0.0
    reject_recall = reject_tp / len(rejects) if rejects else 0.0

    failures = Counter(r["classification"] for r in records if not r["ex_pass"])
    error_codes = Counter(r["error_code"] for r in records if r.get("error_code"))

    buckets: dict[str, dict[str, Any]] = {}
    for bucket in sorted({r["bucket"] for r in records}):
        b_rows = [r for r in records if r["bucket"] == bucket]
        b_pass = sum(1 for r in b_rows if r["ex_pass"])
        buckets[bucket] = {
            "total": len(b_rows),
            "passed": b_pass,
            "rate": round(b_pass / len(b_rows), 4) if b_rows else 0.0,
        }

    # Separate cold 1st request from warm 2..N requests for KV-cache/TTFT reporting.
    lat_all = [r["latency_ms"] for r in records if r["latency_ms"] > 0]
    cold_lat = records[0]["latency_ms"] if records else 0
    warm_lat = [r["latency_ms"] for r in records[1:] if r["latency_ms"] > 0]

    tok_rows = [(i, r) for i, r in enumerate(records) if r.get("prompt_tokens")]
    cold_pt = records[0].get("prompt_tokens") if records else None
    cold_ct = records[0].get("cached_tokens") if records else None
    warm_pt_sum = sum(int(r["prompt_tokens"]) for i, r in tok_rows if i > 0)
    warm_ct_sum = sum(int(r.get("cached_tokens") or 0) for i, r in tok_rows if i > 0)
    all_pt_sum = sum(int(r["prompt_tokens"]) for _, r in tok_rows)
    all_ct_sum = sum(int(r.get("cached_tokens") or 0) for _, r in tok_rows)

    prompt_versions = sorted({r["prompt_version"] for r in records if r.get("prompt_version")})
    reference_dates = sorted({r["reference_date"] for r in records if r.get("reference_date")})

    return {
        "meta": meta or {},
        "total": total,
        "answerable": len(answerable),
        "reject_cases": len(rejects),
        "ex_passed": ex_passed,
        "ex_rate": round(ex_passed / total, 4) if total else 0.0,
        "answerable_ex_passed": ans_passed,
        "answerable_ex_rate": round(ans_passed / len(answerable), 4) if answerable else 0.0,
        "strict_col_ex_passed": strict_col_passed,
        "recall_applicable": len(recall_rows),
        "recall_hits": recall_hits,
        "retrieval_recall": round(recall_hits / len(recall_rows), 4) if recall_rows else 0.0,
        "reject_tp": reject_tp,
        "reject_fp": reject_fp,
        "reject_fn": reject_fn,
        "reject_precision": round(reject_precision, 4),
        "reject_recall": round(reject_recall, 4),
        "failure_breakdown": dict(failures),
        "error_codes": dict(error_codes),
        "buckets": buckets,
        "ast_retried": sum(1 for r in records if r["ast_retried"]),
        "guard_unknown_total": sum(r["guard_unknown"] for r in records),
        "retrieval_fallback_count": sum(1 for r in records if r["retrieval_fallback"]),
        "pii_masked_total": sum(r["pii_masked_count"] for r in records),
        "prompt_versions": prompt_versions,
        "reference_dates": reference_dates,
        "latency_ms": {
            "cold_first": cold_lat,
            "warm_p50": int(statistics.median(warm_lat)) if warm_lat else 0,
            "warm_p95": _percentile(warm_lat, 0.95),
            "all_p50": int(statistics.median(lat_all)) if lat_all else 0,
            "all_p95": _percentile(lat_all, 0.95),
        },
        "tokens": {
            "cold_prompt_tokens": cold_pt,
            "cold_cached_tokens": cold_ct,
            "cold_cache_hit_ratio": round((cold_ct or 0) / cold_pt, 4) if cold_pt else None,
            "warm_prompt_tokens": warm_pt_sum,
            "warm_cached_tokens": warm_ct_sum,
            "warm_cache_hit_ratio": round(warm_ct_sum / warm_pt_sum, 4) if warm_pt_sum else None,
            "all_prompt_tokens": all_pt_sum,
            "all_cached_tokens": all_ct_sum,
            "all_cache_hit_ratio": round(all_ct_sum / all_pt_sum, 4) if all_pt_sum else None,
        },
    }


# ---------------------------------------------------------------------------
# Subprocess execution via Go orchestrator /app/ask (never direct Postgres)
# ---------------------------------------------------------------------------


def _run_ask(
    ask_cmd: list[str],
    *,
    case_id: str,
    question: str | None = None,
    sql: str | None = None,
    timeout_s: float = 180.0,
) -> dict[str, Any]:
    cmd = [*ask_cmd, "-id", case_id, "-json"]
    if sql is not None:
        cmd.extend(["-sql", sql])
    elif question is not None:
        cmd.extend(["-q", question])
    else:
        raise ValueError("either question or sql is required")

    started = time.perf_counter()
    proc = subprocess.run(
        cmd,
        cwd=REPO_ROOT,
        capture_output=True,
        text=True,
        timeout=timeout_s,
        check=False,
    )
    elapsed_ms = int((time.perf_counter() - started) * 1000)
    stdout = proc.stdout.strip()
    if not stdout:
        return {
            "id": case_id,
            "status": "engine_error",
            "error_code": f"EXIT_{proc.returncode}",
            "error_message": proc.stderr.strip()[:500],
            "latency_ms": elapsed_ms,
            "row_count": 0,
        }
    line = stdout.splitlines()[-1]
    try:
        parsed = json.loads(line)
    except json.JSONDecodeError as exc:
        return {
            "id": case_id,
            "status": "engine_error",
            "error_code": "INVALID_JSON",
            "error_message": f"{exc}: {line[:200]}",
            "latency_ms": elapsed_ms,
            "row_count": 0,
        }
    if not parsed.get("latency_ms") and question is not None:
        parsed["latency_ms"] = elapsed_ms
    return parsed


def _probe_health(health_cmd: list[str]) -> dict[str, Any]:
    proc = subprocess.run(
        health_cmd,
        cwd=REPO_ROOT,
        capture_output=True,
        text=True,
        timeout=15,
        check=False,
    )
    if proc.returncode != 0 or not proc.stdout.strip():
        return {}
    try:
        return json.loads(proc.stdout.strip().splitlines()[-1])
    except json.JSONDecodeError:
        return {}


def _format_summary_md(summary: dict[str, Any]) -> str:
    meta = summary.get("meta") or {}
    raw_mode = meta.get("retrieval_mode", "-")
    display_mode = mode_display_name(raw_mode)
    mode_text = f"{display_mode} (`{raw_mode}`)" if display_mode != raw_mode else raw_mode
    lines = [
        f"## Eval Summary — `{meta.get('label', '-')}` ({meta.get('llm_mode', '-')} / {mode_text})",
        "",
        f"- **Overall EX:** {summary['ex_passed']}/{summary['total']} ({summary['ex_rate'] * 100:.1f}%)",
        f"- **Answerable EX:** {summary['answerable_ex_passed']}/{summary['answerable']} ({summary['answerable_ex_rate'] * 100:.1f}%) · strict-col: {summary['strict_col_ex_passed']}/{summary['answerable']}",
        f"- **Retrieval Recall@k:** {summary['recall_hits']}/{summary['recall_applicable']} ({summary['retrieval_recall'] * 100:.1f}%)",
        f"- **Reject Precision / Recall:** P={summary['reject_precision'] * 100:.1f}% (TP={summary['reject_tp']}, FP={summary['reject_fp']}) · R={summary['reject_recall'] * 100:.1f}% (FN={summary['reject_fn']})",
        f"- **Failures:** {json.dumps(summary['failure_breakdown'], ensure_ascii=False)}",
        f"- **Latency (ms):** cold #1={summary['latency_ms']['cold_first']}, warm p50={summary['latency_ms']['warm_p50']}, warm p95={summary['latency_ms']['warm_p95']}",
    ]
    tok = summary["tokens"]
    if tok["all_prompt_tokens"]:
        warm_hit = f"{tok['warm_cache_hit_ratio'] * 100:.1f}%" if tok["warm_cache_hit_ratio"] is not None else "n/a"
        cold_hit = f"{tok['cold_cache_hit_ratio'] * 100:.1f}%" if tok["cold_cache_hit_ratio"] is not None else "n/a"
        lines.append(
            f"- **Tokens / Cache:** cold #1={tok['cold_prompt_tokens']} ({cold_hit} cached), "
            f"warm 2..N={tok['warm_prompt_tokens']} ({tok['warm_cached_tokens']} cached, {warm_hit})"
        )
    lines.extend(["", "| bucket | passed | total | EX |", "| --- | ---: | ---: | ---: |"])
    for bucket, stats in summary["buckets"].items():
        lines.append(f"| {bucket} | {stats['passed']} | {stats['total']} | {stats['rate'] * 100:.1f}% |")
    return "\n".join(lines) + "\n"


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--golden", type=Path, default=DEFAULT_GOLDEN)
    parser.add_argument("--out", type=Path, default=None, help="write JSONL run artifact here")
    parser.add_argument("--label", default=None, help="expected retrieval_mode (or custom run label with --no-mode-check)")
    parser.add_argument("--no-mode-check", action="store_true", help="skip matching --label against /healthz retrieval_mode")
    parser.add_argument("--verify-gold", action="store_true", help="only execute and verify every expected.sql via cmd/ask -sql")
    parser.add_argument("--limit", type=int, default=0, help="run only the first N questions (0 = all)")
    parser.add_argument("--ids", default="", help="comma-separated question ids to run")
    parser.add_argument("--ask-cmd", default="", help="override Go ask command (shell-split)")
    parser.add_argument("--health-cmd", default="", help="override healthz probe command (shell-split)")
    parser.add_argument("--timeout", type=float, default=180.0)
    args = parser.parse_args(argv)

    ask_cmd = shlex.split(args.ask_cmd) if args.ask_cmd else list(DEFAULT_ASK_CMD)
    health_cmd = shlex.split(args.health_cmd) if args.health_cmd else list(DEFAULT_HEALTH_CMD)
    cases: list[dict[str, Any]] = yaml.safe_load(args.golden.read_text(encoding="utf-8"))
    if args.ids:
        wanted = {item.strip() for item in args.ids.split(",") if item.strip()}
        cases = [c for c in cases if c["id"] in wanted]
    if args.limit > 0:
        cases = cases[: args.limit]

    if args.verify_gold:
        failures = 0
        answerable_n = 0
        for case in cases:
            expected = case.get("expected") or {}
            if expected.get("outcome") == "reject":
                continue
            answerable_n += 1
            sql = render_gold_sql((expected.get("sql") or "").strip())
            if not sql:
                print(f"FAIL {case['id']}: missing expected.sql", file=sys.stderr)
                failures += 1
                continue
            res = _run_ask(ask_cmd, case_id=case["id"], sql=sql, timeout_s=args.timeout)
            if res.get("status") != "answered":
                print(f"FAIL {case['id']}: {res.get('status')} {res.get('error_message', '')}", file=sys.stderr)
                failures += 1
            else:
                print(
                    f"OK   {case['id']} ({case.get('bucket')}) rows={res.get('row_count')} cols={res.get('columns')}",
                    file=sys.stderr,
                )
        print(f"Verified {answerable_n - failures}/{answerable_n} golden SQL queries.")
        return 1 if failures else 0

    health = _probe_health(health_cmd)
    if args.label and not args.no_mode_check and health.get("retrieval_mode"):
        if health["retrieval_mode"] != args.label:
            print(
                f"stale container: expected retrieval_mode={args.label}, got {health['retrieval_mode']}",
                file=sys.stderr,
            )
            return 2

    records: list[dict[str, Any]] = []
    for idx, case in enumerate(cases, 1):
        expected = case.get("expected") or {}
        is_reject = expected.get("outcome") == "reject"
        gold: dict[str, Any] | None = None
        if not is_reject:
            gold_sql = render_gold_sql((expected.get("sql") or "").strip())
            gold = _run_ask(ask_cmd, case_id=case["id"], sql=gold_sql, timeout_s=args.timeout)
            if gold.get("status") != "answered":
                print(f"FATAL gold SQL failed for {case['id']}: {gold}", file=sys.stderr)
                return 2

        pred = _run_ask(ask_cmd, case_id=case["id"], question=case["question"], timeout_s=args.timeout)
        rec = classify_case(case, pred, gold)
        records.append(rec)
        mark = "PASS" if rec["ex_pass"] else "FAIL"
        print(
            f"[{idx:02d}/{len(cases):02d}] {case['id']} {mark} class={rec['classification']} "
            f"lat={rec['latency_ms']}ms tables_hit={rec['tables_hit']} {rec['detail']}",
            file=sys.stderr,
        )

    meta = {
        "timestamp": datetime.now(timezone.utc).isoformat(),
        "label": args.label or health.get("retrieval_mode") or "unknown",
        "retrieval_mode": health.get("retrieval_mode") or "",
        "retrieval_mode_display": mode_display_name(health.get("retrieval_mode") or ""),
        "llm_mode": health.get("llm_mode") or "",
        "embed_model": health.get("embed_model") or "",
        "dump_fingerprint": health.get("dump_fingerprint") or "",
        "dump_tables": health.get("dump_tables") or 0,
        "golden_path": str(args.golden),
        "cases": len(records),
    }
    summary = summarize_run(records, meta=meta)

    if args.out:
        args.out.parent.mkdir(parents=True, exist_ok=True)
        with args.out.open("w", encoding="utf-8") as fh:
            fh.write(json.dumps({"meta": meta, "summary": summary}, ensure_ascii=False) + "\n")
            for rec in records:
                fh.write(json.dumps(rec, ensure_ascii=False) + "\n")

    print(_format_summary_md(summary))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
