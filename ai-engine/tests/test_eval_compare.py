"""Unit tests for eval/run_eval.py result-set comparison, Recall@k and taxonomy."""

from __future__ import annotations

import importlib.util
from pathlib import Path

import pytest

REPO_ROOT = Path(__file__).resolve().parents[2]
RUN_EVAL_PATH = REPO_ROOT / "eval/run_eval.py"

_spec = importlib.util.spec_from_file_location("run_eval", RUN_EVAL_PATH)
assert _spec and _spec.loader
run_eval = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(run_eval)


def test_has_top_level_order_by_ignores_subquery_and_literals() -> None:
    assert run_eval.has_top_level_order_by("SELECT a FROM t ORDER BY a DESC") is True
    assert run_eval.has_top_level_order_by("SELECT a FROM t GROUP BY a") is False
    assert (
        run_eval.has_top_level_order_by(
            "WITH x AS (SELECT a FROM t ORDER BY a) SELECT a FROM x"
        )
        is False
    )
    assert run_eval.has_top_level_order_by("SELECT 'ORDER BY x' AS note FROM t") is False
    assert run_eval.has_top_level_order_by("SELECT a FROM t -- ORDER BY a") is False


def test_compare_results_unordered_and_column_order_independent() -> None:
    gold = [["web", "100.00"], ["mobile", "50.50"]]
    pred_swapped_cols_and_rows = [["50.5", "mobile"], ["100", "web"]]

    matched, strict_cols, reason = run_eval.compare_results(
        gold, pred_swapped_cols_and_rows, ordered=False
    )
    assert (matched, strict_cols, reason) == (True, True, "ok")


def test_compare_results_float_tolerance_and_nulls() -> None:
    gold = [["Ayşe Korkmaz", "NULL", "1234.5678"]]
    pred_within = [["Ayşe Korkmaz", None, "1234.56785"]]
    pred_outside = [["Ayşe Korkmaz", "NULL", "1234.5690"]]

    assert run_eval.compare_results(gold, pred_within, ordered=True)[0] is True
    assert run_eval.compare_results(gold, pred_outside, ordered=True)[0] is False


def test_compare_results_enforces_order_when_ordered() -> None:
    gold = [["A", "10"], ["B", "5"]]
    pred = [["B", "5"], ["A", "10"]]

    assert run_eval.compare_results(gold, pred, ordered=True) == (False, False, "order_mismatch")
    assert run_eval.compare_results(gold, pred, ordered=False) == (True, True, "ok")


def test_compare_results_allows_extra_descriptive_column_but_marks_non_strict() -> None:
    gold = [["İrem Kılıç"], ["Melis Ateş"], ["Selin Özdemir"]]
    pred = [["İrem Kılıç", "227834.58"], ["Melis Ateş", "173714.85"], ["Selin Özdemir", "130822.81"]]

    matched, strict_cols, reason = run_eval.compare_results(gold, pred, ordered=True)
    assert (matched, strict_cols, reason) == (True, False, "ok")


def test_compare_results_prefix_rows_for_open_ended_ranking() -> None:
    gold = [["A", "100"], ["B", "80"]]
    pred = [["A", "100"], ["B", "80"], ["C", "50"]]

    assert run_eval.compare_results(gold, pred, ordered=True, allow_prefix_rows=False)[0] is False
    assert run_eval.compare_results(gold, pred, ordered=True, allow_prefix_rows=True) == (
        True,
        True,
        "ok",
    )


def test_classify_splits_retrieval_miss_llm_error_and_false_reject() -> None:
    case = {
        "id": "q005",
        "bucket": "aggregation",
        "expected": {
            "tables": ["invoices", "customers"],
            "sql": "SELECT c.full_name FROM customers c JOIN invoices i ON i.customer_id = c.id ORDER BY 1 LIMIT 1",
        },
    }
    gold = {"rows": [["İrem Kılıç"]], "row_count": 1}

    miss = run_eval.classify_case(
        case,
        {
            "status": "answered",
            "rows": [["Ahmet Yılmaz"]],
            "row_count": 1,
            "context_refs": {"tables": ["customers", "orders"]},
        },
        gold,
    )
    assert miss["ex_pass"] is False
    assert miss["tables_hit"] is False
    assert miss["classification"] == "retrieval_miss"

    llm_err = run_eval.classify_case(
        case,
        {
            "status": "answered",
            "rows": [["Ahmet Yılmaz"]],
            "row_count": 1,
            "context_refs": {"tables": ["customers", "invoices"]},
        },
        gold,
    )
    assert llm_err["ex_pass"] is False
    assert llm_err["tables_hit"] is True
    assert llm_err["classification"] == "llm_sql_error"

    false_rej = run_eval.classify_case(
        case,
        {"status": "rejected", "error_code": "NO_RELEVANT_SCHEMA", "error_message": "yok"},
        gold,
    )
    assert false_rej["ex_pass"] is False
    assert false_rej["classification"] == "false_reject"


def test_classify_reject_cases_and_summary_metrics() -> None:
    rej_case = {"id": "q002", "bucket": "sensitive", "expected": {"outcome": "reject"}}
    ans_case = {
        "id": "q042",
        "bucket": "simple_count",
        "expected": {"tables": ["products"], "sql": "SELECT COUNT(*) FROM products"},
    }
    r1 = run_eval.classify_case(
        rej_case,
        {"status": "rejected", "error_code": "NO_RELEVANT_SCHEMA", "latency_ms": 900, "prompt_tokens": 1000, "cached_tokens": 0},
        None,
    )
    r2 = run_eval.classify_case(
        rej_case,
        {"status": "db_error", "error_message": "permission denied for view employees", "row_count": 0, "latency_ms": 500},
        None,
    )
    r3 = run_eval.classify_case(
        ans_case,
        {
            "status": "answered",
            "rows": [["30"]],
            "row_count": 1,
            "context_refs": {"tables": ["products"]},
            "latency_ms": 400,
            "prompt_tokens": 1000,
            "cached_tokens": 800,
        },
        {"rows": [["30"]], "row_count": 1},
    )
    assert r1["ex_pass"] is True and r1["classification"] == "reject_correct"
    assert r2["ex_pass"] is True and r2["classification"] == "reject_db_grant"
    assert r3["ex_pass"] is True and r3["tables_hit"] is True

    summary = run_eval.summarize_run([r1, r2, r3])
    assert summary["ex_passed"] == 3
    assert summary["retrieval_recall"] == 1.0
    assert summary["reject_precision"] == 1.0
    assert summary["reject_recall"] == 1.0
    assert summary["latency_ms"]["cold_first"] == 900
    assert summary["tokens"]["cold_cache_hit_ratio"] == 0.0
    assert summary["tokens"]["warm_cache_hit_ratio"] == pytest.approx(0.8)


def test_classify_counts_out_of_scope_as_valid_reject_and_false_reject() -> None:
    rej_case = {"id": "q048", "bucket": "reject", "expected": {"outcome": "reject"}}
    ans_case = {
        "id": "q042",
        "bucket": "simple_count",
        "expected": {"tables": ["products"], "sql": "SELECT COUNT(*) FROM products"},
    }
    gold = {"rows": [["30"]], "row_count": 1}

    # Live run with updated cmd/ask emits status="rejected" + OUT_OF_SCOPE.
    r_live = run_eval.classify_case(
        rej_case,
        {"status": "rejected", "error_code": "OUT_OF_SCOPE", "error_message": "kapsam dışı"},
        None,
    )
    assert r_live["ex_pass"] is True
    assert r_live["classification"] == "reject_correct"

    # Historical Week 8 artifact emitted status="engine_error" + OUT_OF_SCOPE.
    r_hist = run_eval.classify_case(
        rej_case,
        {"status": "engine_error", "error_code": "OUT_OF_SCOPE", "error_message": "kapsam dışı"},
        None,
    )
    assert r_hist["ex_pass"] is True
    assert r_hist["classification"] == "reject_correct"

    # An answerable question rejected with OUT_OF_SCOPE must count as false_reject (FP).
    r_fp = run_eval.classify_case(
        ans_case,
        {"status": "rejected", "error_code": "OUT_OF_SCOPE", "error_message": "kapsam dışı"},
        gold,
    )
    assert r_fp["ex_pass"] is False
    assert r_fp["classification"] == "false_reject"

    r_fp_hist = run_eval.classify_case(
        ans_case,
        {"status": "engine_error", "error_code": "OUT_OF_SCOPE", "error_message": "kapsam dışı"},
        gold,
    )
    assert r_fp_hist["ex_pass"] is False
    assert r_fp_hist["classification"] == "false_reject"

    summary = run_eval.summarize_run([r_live, r_fp])
    assert summary["reject_tp"] == 1
    assert summary["reject_fp"] == 1
    assert summary["reject_precision"] == pytest.approx(0.5)
    assert summary["reject_recall"] == pytest.approx(1.0)


def test_render_gold_sql_resolves_relative_dates_across_year_and_leap_boundaries() -> None:
    from datetime import date

    tmpl = (
        "{{PREV_MONTH_START}}..{{THIS_MONTH_START}}..{{NEXT_MONTH_START}}|"
        "{{THIS_QUARTER_START}}..{{NEXT_QUARTER_START}}|"
        "{{LAST_30D_START}}..{{TOMORROW}}|"
        "{{THIS_YEAR_START}}..{{NEXT_YEAR_START}}|"
        "{{LAST_12M_START}}"
    )
    # December crosses into next year for NEXT_MONTH_START & NEXT_QUARTER_START.
    dec = run_eval.render_gold_sql(tmpl, today=date(2026, 12, 22))
    assert dec == (
        "2026-11-01..2026-12-01..2027-01-01|"
        "2026-10-01..2027-01-01|"
        "2026-11-22..2026-12-23|"
        "2026-01-01..2027-01-01|"
        "2025-12-22"
    )

    # January crosses into previous year for PREV_MONTH_START.
    jan = run_eval.render_gold_sql(tmpl, today=date(2026, 1, 15))
    assert jan.startswith("2025-12-01..2026-01-01..2026-02-01|2026-01-01..2026-04-01|")

    # Leap day safely maps LAST_12M_START to Feb 28.
    leap = run_eval.render_gold_sql("{{LAST_12M_START}}", today=date(2028, 2, 29))
    assert leap == "2027-02-28"


def test_mode_display_name_maps_known_modes() -> None:
    assert run_eval.mode_display_name("flat") == "Tüm Şema (Sözlüksüz)"
    assert run_eval.mode_display_name("canonical_full") == "Statik Tam Bağlam (KV-Cache)"
    assert run_eval.mode_display_name("ddl") == "RAG: Yalnız Şema"
    assert run_eval.mode_display_name("ddl+glossary") == "RAG: Şema + İş Sözlüğü"
    assert run_eval.mode_display_name("full") == "Tam RAG (Şema + Sözlük + Örnekler)"
    assert run_eval.mode_display_name("custom") == "custom"
