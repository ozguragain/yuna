"""Guard: AST security boundary, scope-accurate identifier checks, and zero FP on golden SQL."""

from __future__ import annotations

from pathlib import Path

import pytest
import yaml

from app.api.errors import ApiError
from app.rag.schema import load_dump
from app.schemas import ERROR_STATUS
from app.sql_guard import GuardError, check_sql

FIXTURES = Path(__file__).with_name("fixtures")
REPO_ROOT = Path(__file__).resolve().parents[2]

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
    "empty": ("", False),
    "whitespace": ("  \n ", False),
    "empty_fence": ("```sql\n```", False),
    "drop": ("DROP TABLE orders;", False),
    "delete": ("delete from orders", False),
    "insert": ("INSERT INTO orders VALUES (1)", False),
    "update": ("UPDATE orders SET status = 'x'", False),
    "explain": ("EXPLAIN SELECT 1", False),
    "two_statements": ("SELECT 1; SELECT 2", False),
    "write_cte": ("WITH d AS (DELETE FROM orders RETURNING *) SELECT * FROM d", False),
    "pg_shadow": ("SELECT * FROM pg_shadow", False),
    "pg_authid": ("SELECT * FROM pg_authid", False),
    "pg_roles": ("SELECT * FROM pg_roles", False),
    "pg_catalog": ("SELECT * FROM pg_catalog.pg_tables", False),
    "information_schema": ("SELECT * FROM information_schema.tables", False),
    "pg_sleep": ("SELECT pg_sleep(5)", False),
    "pg_read_file": ("SELECT pg_read_file('/etc/passwd')", False),
    "pg_ls_dir": ("SELECT * FROM pg_ls_dir('.')", False),
    "dblink": ("SELECT * FROM dblink('conn', 'SELECT 1') AS t(a int)", False),
    "lo_import": ("SELECT lo_import('/etc/passwd')", False),
    "current_date": ("SELECT * FROM orders WHERE order_date >= CURRENT_DATE", False),
    "now_func": ("SELECT * FROM orders WHERE order_date >= NOW()", False),
    "current_timestamp": ("SELECT CURRENT_TIMESTAMP", False),
    "localtimestamp": ("SELECT LOCALTIMESTAMP", False),
    "clock_timestamp": ("SELECT clock_timestamp()", False),
    "unterminated_fence": ("```sql SELECT 1", False),
    "garbage": ("SELECT FROM WHERE ((", True),
}


@pytest.fixture
def dump():
    return load_dump(FIXTURES / "schema_dump.json")


@pytest.mark.parametrize(("raw", "expected"), ACCEPTED.values(), ids=ACCEPTED.keys())
def test_accepted(raw, expected):
    assert check_sql(raw).sql == expected


@pytest.mark.parametrize(("raw", "retryable"), REJECTED.values(), ids=REJECTED.keys())
def test_rejected(raw, retryable):
    with pytest.raises(GuardError) as caught:
        check_sql(raw)
    assert caught.value.code == "INVALID_OUTPUT"
    assert ERROR_STATUS[caught.value.code] == 502
    assert caught.value.retryable is retryable


def test_rejection_message_does_not_echo_the_sql():
    # The message crosses the seam to the Slack user; model output stays out of it.
    with pytest.raises(ApiError) as caught:
        check_sql("DROP TABLE customers;")
    assert "customers" not in caught.value.message


def test_volatile_time_functions_are_policy_controlled(dump):
    sql = "SELECT id FROM orders WHERE order_date >= CURRENT_DATE"
    with pytest.raises(GuardError) as caught:
        check_sql(sql, dump=dump, mode="enforce", allow_volatile_time_funcs=False)
    assert caught.value.retryable is False

    checked = check_sql(sql, dump=dump, mode="enforce", allow_volatile_time_funcs=True)
    assert checked.unknown == []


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


def test_unqualified_column_must_exist_in_from_or_join_scope(dump):
    # order_date exists on orders, NOT on order_items; old guard missed this.
    with pytest.raises(GuardError) as caught:
        check_sql("SELECT order_date FROM order_items", dump=dump, mode="enforce")
    assert caught.value.retryable is True
    assert "order_date" in caught.value.message


def test_select_aliases_are_allowed_in_order_group_and_having(dump):
    sql = (
        "SELECT o.customer_id, SUM(o.total_amount) AS toplam_satis "
        "FROM orders o "
        "GROUP BY o.customer_id "
        "HAVING toplam_satis > 100 "
        "ORDER BY toplam_satis DESC"
    )
    assert check_sql(sql, dump=dump, mode="enforce").unknown == []

    # Aliases are NOT valid columns in WHERE.
    with pytest.raises(GuardError) as caught:
        check_sql(
            "SELECT SUM(total_amount) AS toplam_satis FROM orders WHERE toplam_satis > 100",
            dump=dump,
            mode="enforce",
        )
    assert caught.value.retryable is True
    assert "toplam_satis" in caught.value.message


def test_a_hallucinated_alias_is_reported(dump):
    checked = check_sql("SELECT p.name FROM orders o JOIN products p ON p.id = o.id", dump=dump)
    assert checked.unknown == []

    with pytest.raises(GuardError) as caught:
        check_sql("SELECT x.id FROM orders o", dump=dump, mode="enforce")
    assert caught.value.retryable is True
    assert "x" in caught.value.message


def test_cte_and_projected_columns_are_resolved(dump):
    sql = (
        "WITH ord AS (SELECT customer_id, SUM(total_amount) AS siparis_toplami FROM orders GROUP BY customer_id) "
        "SELECT c.full_name, ord.siparis_toplami FROM customers c JOIN ord ON ord.customer_id = c.id"
    )
    assert check_sql(sql, dump=dump, mode="enforce").unknown == []

    # Unknown column on a CTE must still be caught.
    with pytest.raises(GuardError) as caught:
        check_sql(
            "WITH ord AS (SELECT customer_id FROM orders) SELECT ord.nope FROM ord",
            dump=dump,
            mode="enforce",
        )
    assert caught.value.retryable is True
    assert "ord.nope" in caught.value.message


def test_correlated_subquery_and_union_cte_are_resolved(dump):
    correlated = (
        "SELECT c.full_name FROM customers c "
        "WHERE EXISTS (SELECT 1 FROM orders o WHERE o.customer_id = c.id)"
    )
    assert check_sql(correlated, dump=dump, mode="enforce").unknown == []

    # Unqualified columns inside IN / NOT IN subqueries must not bubble up as outer-scope errors.
    not_in = "SELECT full_name FROM customers WHERE id NOT IN (SELECT customer_id FROM orders)"
    assert check_sql(not_in, dump=dump, mode="enforce").unknown == []

    in_subquery = (
        "SELECT COUNT(*) FROM orders "
        "WHERE customer_id IN (SELECT id FROM customers WHERE full_name = 'Ahmet Yılmaz')"
    )
    assert check_sql(in_subquery, dump=dump, mode="enforce").unknown == []

    # A real hallucinated column inside a subquery must still be rejected.
    with pytest.raises(GuardError) as caught:
        check_sql(
            "SELECT full_name FROM customers WHERE id NOT IN (SELECT nope_col FROM orders)",
            dump=dump,
            mode="enforce",
        )
    assert caught.value.retryable is True
    assert "nope_col" in caught.value.message

    union_cte = (
        "WITH u AS (SELECT id FROM orders UNION SELECT id FROM customers) "
        "SELECT u.id FROM u"
    )
    assert check_sql(union_cte, dump=dump, mode="enforce").unknown == []


def test_off_mode_skips_the_walk(dump):
    checked = check_sql("SELECT oi.order_date FROM order_items oi", dump=dump, mode="off")

    assert checked.unknown == []


def test_enforce_mode_rejects_a_hallucinated_column(dump):
    with pytest.raises(GuardError) as caught:
        check_sql("SELECT oi.order_date FROM order_items oi", dump=dump, mode="enforce")

    assert caught.value.code == "INVALID_OUTPUT"
    assert caught.value.retryable is True
    assert "oi.order_date" in caught.value.message


def test_functions_and_casts_are_not_identifiers(dump):
    sql = (
        "SELECT date_trunc('month', o.order_date) AS ay, count(*) AS n, "
        "sum(oi.quantity * oi.unit_price)::numeric(14,2) AS total "
        "FROM orders o JOIN order_items oi ON oi.order_id = o.id GROUP BY ay ORDER BY ay"
    )

    checked = check_sql(sql, dump=dump, mode="enforce")
    assert checked.unknown == []
    assert checked.tables == ("order_items", "orders")


def test_schema_qualifier_hygiene_and_cte_exclusion(dump):
    # `ai.` prefix is allowed and stripped from Checked.tables.
    checked = check_sql(
        "WITH recent AS (SELECT id, customer_id FROM ai.orders) "
        "SELECT c.full_name FROM ai.customers c JOIN recent r ON r.customer_id = c.id",
        dump=dump,
        mode="enforce",
    )
    assert checked.unknown == []
    assert checked.tables == ("customers", "orders")

    # `public.` and any other non-ai schema qualifier must be rejected (non-retryable).
    for bad_sql in (
        "SELECT id FROM public.orders",
        "SELECT id FROM other_schema.orders",
        "SELECT id FROM company.ai.orders",
    ):
        with pytest.raises(GuardError) as caught:
            check_sql(bad_sql, dump=dump, mode="enforce")
        assert caught.value.retryable is False
        assert "schema" in caught.value.message


def test_zero_false_positives_on_all_golden_expected_sql():
    dump_path = REPO_ROOT / "data/schema_dump.json"
    golden_path = REPO_ROOT / "eval/golden_set.yaml"
    if not dump_path.is_file() or not golden_path.is_file():
        pytest.skip("golden set or schema dump not present")

    real_dump = load_dump(dump_path)
    questions = yaml.safe_load(golden_path.read_text(encoding="utf-8"))
    checked_count = 0
    for item in questions:
        expected = item.get("expected")
        if isinstance(expected, dict) and "sql" in expected:
            res = check_sql(expected["sql"], dump=real_dump, mode="enforce")
            assert res.unknown == [], f"{item['id']} flagged unknown: {res.unknown}"
            checked_count += 1
    assert checked_count >= 35


def test_redacted_pii_placeholder_in_sql_literal_is_rejected(dump):
    for bad_sql in (
        "SELECT COUNT(*) FROM orders o JOIN customers c ON c.id = o.customer_id WHERE c.full_name = '[REDACTED_EMAIL]'",
        "SELECT id FROM customers WHERE full_name ILIKE '%[REDACTED_TCKN]%'",
        "SELECT '[REDACTED_PHONE]' AS p",
    ):
        with pytest.raises(GuardError) as caught:
            check_sql(bad_sql, dump=dump, mode="enforce")
        assert caught.value.code == "INVALID_OUTPUT"
        assert caught.value.retryable is False
        assert "REDACTED_PLACEHOLDER_IN_SQL" in caught.value.message


@pytest.mark.parametrize(
    ("sql", "want"),
    [
        # 1. Valid 1D DATE_TRUNC with positional GROUP BY + ORDER BY
        (
            "SELECT DATE_TRUNC('month', o.order_date) AS ay, SUM(o.total_amount) AS ciro "
            "FROM orders o GROUP BY 1 ORDER BY 1",
            True,
        ),
        # 2. Valid 1D DATE_TRUNC with alias GROUP BY + ORDER BY DESC
        (
            "SELECT DATE_TRUNC('month', o.order_date) AS ay, COUNT(*) AS adet "
            "FROM orders o GROUP BY ay ORDER BY ay DESC",
            True,
        ),
        # 3. Valid 1D EXTRACT with no ORDER BY
        (
            "SELECT EXTRACT(MONTH FROM o.order_date) AS ay, SUM(o.total_amount) AS ciro "
            "FROM orders o GROUP BY ay",
            True,
        ),
        # 4. Valid 1D direct schema date column
        (
            "SELECT o.order_date, COUNT(*) AS siparis_sayisi "
            "FROM orders o GROUP BY o.order_date ORDER BY o.order_date ASC",
            True,
        ),
        # 5. Top-N entity list (no GROUP BY, ORDER BY metric DESC LIMIT 5) -> False
        (
            "SELECT o.id AS siparis_id, o.customer_id AS musteri_id, "
            "o.total_amount AS toplam_tutar, o.order_date AS siparis_tarihi "
            "FROM orders o ORDER BY o.total_amount DESC LIMIT 5",
            False,
        ),
        # 6. Grouped by date, but Top-N ordered by metric DESC LIMIT 5 -> False
        (
            "SELECT o.order_date, SUM(o.total_amount) AS ciro "
            "FROM orders o GROUP BY o.order_date ORDER BY ciro DESC LIMIT 5",
            False,
        ),
        # 7. Multi-dimensional GROUP BY (date + customer) -> False
        (
            "SELECT DATE_TRUNC('month', o.order_date) AS ay, o.customer_id, SUM(o.total_amount) "
            "FROM orders o GROUP BY 1, 2 ORDER BY 1",
            False,
        ),
        # 8. Non-date 1D GROUP BY -> False
        (
            "SELECT o.customer_id, SUM(o.total_amount) AS ciro "
            "FROM orders o GROUP BY o.customer_id ORDER BY o.customer_id",
            False,
        ),
    ],
)
def test_time_series_eligible_ast_classification(sql: str, want: bool) -> None:
    dump = load_dump(FIXTURES / "schema_dump.json")
    checked = check_sql(sql, dump=dump, mode="enforce")
    assert checked.time_series_eligible is want


def test_extract_metric_metadata_sum_mul_orderby_and_non_additive() -> None:
    # 1. SUM wins over Mul and ORDER BY; AVG / Div / COUNT(DISTINCT) flagged non-additive.
    c1 = check_sql(
        "SELECT o.platform, COUNT(DISTINCT o.customer_id) AS uniq_cust, "
        "AVG(o.total_amount) AS avg_amt, "
        "SUM(o.total_amount) / NULLIF(COUNT(*), 0) AS ratio_amt, "
        "SUM(o.total_amount) AS x_total "
        "FROM orders o GROUP BY o.platform ORDER BY x_total DESC"
    )
    assert c1.primary_metric == "x_total"
    assert set(c1.non_additive_columns) == {"uniq_cust", "avg_amt", "ratio_amt"}

    # 2. CTE-projected multiplication expression (1-hop alias resolution) wins over ORDER BY.
    c2 = check_sql(
        "WITH line_cte AS ("
        "  SELECT oi.order_id, oi.quantity AS q, oi.unit_price AS p, "
        "         (oi.quantity * oi.unit_price) AS m_val "
        "  FROM order_items oi"
        ") "
        "SELECT o.id, o.total_amount, l.q, l.p, l.m_val "
        "FROM orders o JOIN line_cte l ON l.order_id = o.id "
        "ORDER BY o.total_amount DESC, l.m_val DESC"
    )
    assert c2.primary_metric == "m_val"
    assert c2.non_additive_columns == ()

    # 3. Plain SELECT with ORDER BY DESC picks the ordered additive column.
    c3 = check_sql(
        "SELECT o.id, o.platform, o.total_amount AS kpi_val "
        "FROM orders o ORDER BY kpi_val DESC LIMIT 5"
    )
    assert c3.primary_metric == "kpi_val"
    assert c3.non_additive_columns == ()

    # 4. ORDER BY referencing source column (o.total_amount) maps to its SELECT alias.
    c4 = check_sql(
        "SELECT o.id AS siparis_id, o.total_amount AS toplam_tutar "
        "FROM orders o ORDER BY o.total_amount DESC LIMIT 5"
    )
    assert c4.primary_metric == "toplam_tutar"
    assert c4.non_additive_columns == ()
