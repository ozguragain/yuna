"""Guard shape rules (WEEK2.md Day 3): fences are stripped, non-SELECT and multi-statement fail."""

from __future__ import annotations

import pytest

from app.api.errors import ApiError
from app.schemas import ERROR_STATUS
from app.sql_guard import check_sql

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
    "double_semicolon": "SELECT 1;;",
    "unterminated_fence": "```sql SELECT 1",
}


@pytest.mark.parametrize(("raw", "expected"), ACCEPTED.values(), ids=ACCEPTED.keys())
def test_accepted(raw, expected):
    assert check_sql(raw) == expected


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
