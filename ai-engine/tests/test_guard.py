"""Guard: shape rules on the parse tree, plus identifier drift detection."""

from __future__ import annotations

from pathlib import Path

import pytest

from app.api.errors import ApiError
from app.rag.schema import load_dump
from app.schemas import ERROR_STATUS
from app.sql_guard import check_sql

FIXTURES = Path(__file__).with_name("fixtures")

ACCEPTED = {
    "plain": ("SELECT 1;", "SELECT 1"),
    "fenced_with_language": ("```sql\nSELECT 1 AS ok\n```", "SELECT 1 AS ok"),
    "fenced_without_language": ("```\nselect id from orders\n```", "select id from orders"),
    "cte": ("  WITH t AS (SELECT 1) SELECT * FROM t  ", "WITH t AS (SELECT 1) SELECT * FROM t"),
    "case_insensitive_keyword": ("with t as (select 1) select 1", "with t as (select 1) select 1"),
    "aggregate": (
        "SELECT count(*) FROM orders WHERE order_date >= '2025-06-01'",
        "SELECT count(*) FROM orders WHERE order_date >= '2025-06-01'",
    ),
    "semicolon_in_a_literal": ("SELECT 'a; b' AS x", "SELECT 'a; b' AS x"),
    "comment_with_semicolon": ("SELECT 1 -- a; b", "SELECT 1 -- a; b"),
    "double_semicolon": ("SELECT 1;;", "SELECT 1"),
}

REJECTED = {
    "empty": "",
    "whitespace": "  \n ",
    "empty_fence": "```sql\n```",
    "drop": "DROP TABLE orders;",
    "delete": "delete from orders",
    "insert": "INSERT INTO orders VALUES (1)",
    "explain": "EXPLAIN SELECT 1",
    "two_statements": "SELECT 1; SELECT 2",
    "unterminated_fence": "```sql SELECT 1",
    "garbage": "SELECT FROM WHERE ((",
}


@pytest.fixture
def dump():
    return load_dump(FIXTURES / "schema_dump.json")


@pytest.mark.parametrize(("raw", "expected"), ACCEPTED.values(), ids=ACCEPTED.keys())
def test_accepted(raw, expected):
    assert check_sql(raw).sql == expected


@pytest.mark.parametrize("raw", REJECTED.values(), ids=REJECTED.keys())
def test_rejected(raw):
    with pytest.raises(ApiError) as caught:
        check_sql(raw)
    assert caught.value.code == "INVALID_OUTPUT"
    assert ERROR_STATUS[caught.value.code] == 502


def test_rejection_message_does_not_echo_the_sql():
    # The message crosses the seam to the Slack user; model output stays out of it.
    with pytest.raises(ApiError) as caught:
        check_sql("DROP TABLE customers;")
    assert "customers" not in caught.value.message


def test_identifiers_are_checked_only_when_a_dump_is_given():
    ambiguous = "SELECT oi.order_date FROM order_items oi"
    assert check_sql(ambiguous).unknown == []
    assert check_sql("SELECT 1 FROM nope").unknown == []


def test_a_hallucinated_column_is_reported(dump):
    checked = check_sql("SELECT oi.order_date FROM order_items oi", dump=dump, mode="log")

    assert checked.unknown == ["oi.order_date"]


def test_a_hallucinated_table_is_reported(dump):
    checked = check_sql("SELECT sum(total_amount) FROM shipments", dump=dump, mode="log")

    assert checked.unknown == ["shipments"]


def test_a_hallucinated_alias_is_reported(dump):
    checked = check_sql("SELECT p.name FROM orders o JOIN products p ON p.id = o.id", dump=dump)

    assert checked.unknown == []


def test_cte_names_are_not_tables(dump):
    checked = check_sql(
        "WITH t AS (SELECT id FROM orders) SELECT id FROM t", dump=dump, mode="log"
    )

    assert checked.unknown == []


def test_off_mode_skips_the_walk(dump):
    checked = check_sql("SELECT oi.order_date FROM order_items oi", dump=dump, mode="off")

    assert checked.unknown == []


def test_enforce_mode_rejects_a_hallucinated_column(dump):
    with pytest.raises(ApiError) as caught:
        check_sql("SELECT oi.order_date FROM order_items oi", dump=dump, mode="enforce")

    assert caught.value.code == "INVALID_OUTPUT"
    assert "oi.order_date" in caught.value.message


def test_functions_and_casts_are_not_identifiers(dump):
    sql = (
        "SELECT date_trunc('month', o.order_date) AS ay, count(*) AS n, "
        "sum(oi.quantity * oi.unit_price)::numeric(14,2) AS total "
        "FROM orders o JOIN order_items oi ON oi.order_id = o.id GROUP BY 1"
    )

    assert check_sql(sql, dump=dump, mode="enforce").unknown == []
