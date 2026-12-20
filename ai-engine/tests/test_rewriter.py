"""Conversational query rewriting, schema carry-over, retry grounding, and diagnostic guards."""

from __future__ import annotations

import json
import logging
from datetime import date
from pathlib import Path
from typing import Any

import pytest
from fastapi.testclient import TestClient

from app.config import Settings
from app.llm.base import LLMError
from app.llm.fake import FakeClient
from app.rag.chroma import SPACE
from app.rag.embed import DIM, MODEL_NAME
from app.rag.retriever import MAX_TABLES, retrieve
from app.rag.rewriter import build_rewrite_messages, rewrite_followup
from app.rag.schema import Column, Dump, ForeignKey, Source, Table, load_dump
from app.schemas import ThreadSQLTurn
from app.sql_guard import extract_tables, is_effectively_same_sql
from conftest import AUTH, Script

FIXTURES = Path(__file__).with_name("fixtures")

TURN1_SQL = (
    "SELECT p.name AS urun_adi, SUM(oi.quantity) AS satilan_adet "
    "FROM orders o "
    "JOIN order_items oi ON oi.order_id = o.id "
    "JOIN products p ON p.id = oi.product_id "
    "WHERE o.order_date >= DATE '2025-01-01' AND o.order_date < DATE '2025-02-01' "
    "GROUP BY p.name ORDER BY satilan_adet DESC LIMIT 5"
)

TURN1_PRIOR = {
    "question": "2025 Ocak ayı en fazla satış yapan 5 ürün?",
    "sql": TURN1_SQL,
    "explanation": "Ocak 2025 satış adedine göre ilk 5 ürün.",
    "columns": ["urun_adi", "satilan_adet"],
    "tables": ["order_items", "orders", "products"],
    "row_count": 5,
}

TURN1_HISTORY = [
    {
        "question": "2025 Ocak ayı en fazla satış yapan 5 ürün?",
        "sql": TURN1_SQL,
        "tables": ["order_items", "orders", "products"],
    }
]


def _sql_reply(sql: str, explanation: str = "ok") -> str:
    return json.dumps({"intent": "sql_query", "sql": sql, "explanation": explanation})


def _rw_reply(
    *,
    is_followup: bool,
    standalone_query: str,
    keywords: list[str] | None = None,
    is_diagnostic: bool = False,
) -> str:
    return json.dumps(
        {
            "is_followup": is_followup,
            "is_diagnostic": is_diagnostic,
            "standalone_query": standalone_query,
            "keywords": keywords or [],
        }
    )


def _big_dump(n_extra: int = 12) -> Dump:
    """Build a dump with >MAX_TABLES tables so eviction pressure is real."""
    tables = [
        Table(
            name="customers",
            comment="Müşteriler",
            columns=[
                Column(name="id", type="integer", nullable=False, pk=True),
                Column(name="full_name", type="text", nullable=False),
                Column(name="segment", type="text", nullable=True, comment="Şehir ve segment"),
            ],
        ),
        Table(
            name="products",
            comment="Ürünler",
            columns=[
                Column(name="id", type="integer", nullable=False, pk=True),
                Column(name="name", type="text", nullable=False),
            ],
        ),
        Table(
            name="orders",
            comment="Siparişler",
            columns=[
                Column(name="id", type="integer", nullable=False, pk=True),
                Column(
                    name="customer_id",
                    type="integer",
                    nullable=False,
                    fk=ForeignKey(table="customers", column="id"),
                ),
                Column(name="order_date", type="date", nullable=False),
                Column(name="total_amount", type="numeric", nullable=False),
                Column(name="status", type="text", nullable=False),
            ],
        ),
        Table(
            name="order_items",
            comment="Sipariş satırları",
            columns=[
                Column(name="id", type="integer", nullable=False, pk=True),
                Column(
                    name="order_id",
                    type="integer",
                    nullable=False,
                    fk=ForeignKey(table="orders", column="id"),
                ),
                Column(
                    name="product_id",
                    type="integer",
                    nullable=False,
                    fk=ForeignKey(table="products", column="id"),
                ),
                Column(name="quantity", type="integer", nullable=False),
                Column(name="unit_price", type="numeric", nullable=False),
            ],
        ),
        Table(
            name="inventory",
            comment="Depo stokları",
            columns=[
                Column(name="id", type="integer", nullable=False, pk=True),
                Column(
                    name="product_id",
                    type="integer",
                    nullable=False,
                    fk=ForeignKey(table="products", column="id"),
                ),
                Column(name="warehouse", type="text", nullable=False),
                Column(name="quantity", type="integer", nullable=False),
            ],
        ),
    ]
    for i in range(n_extra):
        tables.append(
            Table(
                name=f"extra_module_{i:02d}",
                comment=f"Ek tablo {i}",
                columns=[Column(name="id", type="integer", nullable=False, pk=True)],
            )
        )
    return Dump(
        version=1,
        generated_at="2026-12-19T00:00:00Z",
        source=Source(database="company", schema="ai", tool="test"),
        fingerprint="sha256:" + "a" * 64,
        tables=tables,
    )


class _FakeCollection:
    def __init__(self, hits: list[dict[str, Any]], *, fingerprint: str | None = None):
        self.hits = hits
        meta: dict[str, Any] = {"embed_model": MODEL_NAME, "dim": DIM, "space": SPACE}
        if fingerprint is not None:
            meta["schema_fingerprint"] = fingerprint
        self.metadata = meta

    def count(self) -> int:
        return len(self.hits)

    def query(self, *, query_embeddings, n_results, include, where=None):  # noqa: ANN001
        hits = self.hits[:n_results]
        out: dict[str, Any] = {
            "ids": [[h["id"] for h in hits]],
            "distances": [[h["distance"] for h in hits]],
        }
        if "metadatas" in include:
            out["metadatas"] = [[h["metadata"] for h in hits]]
        if "documents" in include:
            out["documents"] = [[h.get("document", "") for h in hits]]
        return out


class _FakeChroma:
    def __init__(self, dump: Dump, ddl_tables: list[str]):
        hits = [
            {"id": f"ddl:{t}", "metadata": {"kind": "ddl", "tables": t}, "distance": 0.1 + i * 0.02}
            for i, t in enumerate(ddl_tables)
        ]
        self.stores = {
            "ddl": _FakeCollection(hits, fingerprint=dump.fingerprint),
            "glossary": _FakeCollection([]),
            "examples": _FakeCollection([]),
        }

    def get_or_create_collection(self, *, name, embedding_function=None, metadata=None):  # noqa: ANN001
        return self.stores[name]


# ---------------------------------------------------------------------------
# Scenario 1: New thread / no history -> Fast-path (rewriter never called)
# ---------------------------------------------------------------------------


def test_new_thread_fast_path_skips_rewriter(client: TestClient, script: Script) -> None:
    fake = script(_sql_reply("SELECT COUNT(*) AS adet FROM orders"))

    res = client.post(
        "/v1/mention",
        headers=AUTH,
        json={
            "request_id": "req_rwnew001",
            "message": "Toplam kaç sipariş var?",
        },
    )
    assert res.status_code == 200
    body = res.json()
    assert body["rewritten"] is False
    assert body["is_followup"] is None
    assert body["rewrite_fallback"] is False
    assert body["standalone_query"] == ""
    assert len(fake.calls) == 1  # single LLM call, zero rewriter overhead


# ---------------------------------------------------------------------------
# Scenario 2: Time-change follow-up ("peki geçen ay için?") ->
#             anchor-date prompt + metric continuity + prior SQL preserved
# ---------------------------------------------------------------------------


def test_time_change_followup_preserves_prior_sql_tables_and_metric_continuity(
    client: TestClient, script: Script
) -> None:
    dec_sql = TURN1_SQL.replace("2025-01-01", "2024-12-01").replace("2025-02-01", "2025-01-01")
    fake = script(
        _rw_reply(
            is_followup=True,
            standalone_query="2024 Aralık ayında en fazla satılan 5 ürün (satış adedi)",
            keywords=["2024 Aralık", "satış adedi", "ürün", "order_items"],
        ),
        _sql_reply(dec_sql, "2024 Aralık ayında satış adedine göre ilk 5 ürün."),
    )

    res = client.post(
        "/v1/mention",
        headers=AUTH,
        json={
            "request_id": "req_rwtime01",
            "message": "peki geçen ay için?",
            "prior_report": TURN1_PRIOR,
            "thread_history": TURN1_HISTORY,
        },
    )
    assert res.status_code == 200
    body = res.json()
    assert body["rewritten"] is True
    assert body["is_followup"] is True
    assert body["rewrite_fallback"] is False
    assert body["standalone_query"] == "2024 Aralık ayında en fazla satılan 5 ürün (satış adedi)"
    assert body["sql_tables"] == ["order_items", "orders", "products"]
    assert len(fake.calls) == 2

    # 1. Rewriter call used thinking=off, temperature=0 (json_mode=True) and compressed history.
    rw_sys = fake.calls[0][0]["content"]
    rw_user = fake.calls[0][1]["content"]
    assert "Anchor-date resolution" in rw_sys
    assert "Metric and unit continuity" in rw_sys
    assert "SUM(oi.quantity)" in rw_user
    assert "order_items, orders, products" in rw_user
    assert fake.call_options[0]["thinking"] == "off"
    assert fake.call_options[0]["json_mode"] is True

    # 2. SQL generator received BOTH original user wording (in user role) AND standalone + prior SQL + metric continuity rule!
    gen_sys = fake.calls[1][0]["content"]
    gen_user = fake.calls[1][1]["content"]
    assert gen_user == "peki geçen ay için?"
    assert "2024 Aralık ayında en fazla satılan 5 ürün (satış adedi)" in gen_sys
    assert "Prior published report in this thread" in gen_sys
    assert "Tables: order_items, orders, products" in gen_sys
    assert "SUM(oi.quantity)" in gen_sys
    assert "NEVER silently swap it to SUM(o.total_amount)" in gen_sys


# ---------------------------------------------------------------------------
# Scenario 3: Breakdown follow-up ("bunu şehre göre böl") ->
#             new table retrieved + prior main tables preserved via Schema Carry-Over
# ---------------------------------------------------------------------------


def test_schema_carry_over_protects_prior_tables_from_top_k_eviction() -> None:
    dump = _big_dump(n_extra=12)
    # Dense hits return customers + 9 unrelated extra tables (orders/order_items/products NOT in top-k!).
    dense_hits = ["customers", *[f"extra_module_{i:02d}" for i in range(9)]]
    cfg = Settings(ai_internal_token="t" * 32, llm_mode="fake", retrieval_mode="ddl")

    result = retrieve(
        "2025 Ocak ayında en fazla satılan 5 ürünün müşteri şehrine göre dağılımı",
        mode="ddl",
        top_k_examples=0,
        dump=dump,
        settings=cfg,
        chroma_client=_FakeChroma(dump, dense_hits),
        embedder=lambda texts: [[0.0] * DIM for _ in texts],
        lexical_query="2025 Ocak ürün müşteri segment şehir",
        carry_over_tables=("order_items", "orders", "products"),
    )

    assert "customers" in result.tables
    assert "orders" in result.tables
    assert "order_items" in result.tables
    assert "products" in result.tables
    assert len(result.tables) >= 4
    assert len(result.tables) <= max(MAX_TABLES, 3 + 3)


def test_breakdown_followup_passes_standalone_lexical_and_carry_over_tables(
    client: TestClient, script: Script, monkeypatch: pytest.MonkeyPatch
) -> None:
    captured: list[dict[str, Any]] = []
    from app.api import mention as mention_mod

    orig_retrieve = mention_mod.retrieve

    def _spy(question: str, **kwargs: Any):
        captured.append({"question": question, **kwargs})
        return orig_retrieve(question, **kwargs)

    monkeypatch.setattr(mention_mod, "retrieve", _spy)

    breakdown_sql = (
        "SELECT c.full_name, p.name AS urun_adi, SUM(oi.quantity) AS satilan_adet "
        "FROM orders o "
        "JOIN customers c ON c.id = o.customer_id "
        "JOIN order_items oi ON oi.order_id = o.id "
        "JOIN products p ON p.id = oi.product_id "
        "WHERE o.order_date >= DATE '2025-01-01' AND o.order_date < DATE '2025-02-01' "
        "GROUP BY c.full_name, p.name ORDER BY satilan_adet DESC LIMIT 5"
    )
    script(
        _rw_reply(
            is_followup=True,
            standalone_query="2025 Ocak ayında en çok satan 5 ürünün müşteri segmentine göre satış adedi kırılımı",
            keywords=["müşteri", "segment", "satış adedi", "ürün"],
        ),
        _sql_reply(breakdown_sql),
    )

    res = client.post(
        "/v1/mention",
        headers=AUTH,
        json={
            "request_id": "req_rwbrk001",
            "message": "bunu şehre göre böl",
            "prior_report": TURN1_PRIOR,
            "thread_history": TURN1_HISTORY,
        },
    )
    assert res.status_code == 200
    assert len(captured) == 1
    assert "segmentine göre" in captured[0]["question"]
    assert "müşteri" in (captured[0]["lexical_query"] or "")
    assert set(captured[0]["carry_over_tables"]) == {"order_items", "orders", "products"}
    assert set(res.json()["sql_tables"]) == {"customers", "order_items", "orders", "products"}


# ---------------------------------------------------------------------------
# Scenario 4: Topic change inside same thread -> is_followup=False,
#             zero old table carry-over, prior_report stripped from prompt!
# ---------------------------------------------------------------------------


def test_topic_change_in_same_thread_prevents_old_table_and_sql_leakage(
    client: TestClient, script: Script, monkeypatch: pytest.MonkeyPatch
) -> None:
    captured: list[dict[str, Any]] = []
    from app.api import mention as mention_mod

    orig_retrieve = mention_mod.retrieve

    def _spy(question: str, **kwargs: Any):
        captured.append({"question": question, **kwargs})
        return orig_retrieve(question, **kwargs)

    monkeypatch.setattr(mention_mod, "retrieve", _spy)

    fake = script(
        _rw_reply(
            is_followup=False,
            standalone_query="Toplam kayıtlı müşteri sayısı nedir?",
            keywords=["müşteri", "customers"],
        ),
        _sql_reply("SELECT COUNT(*) AS musteri_sayisi FROM customers"),
    )

    res = client.post(
        "/v1/mention",
        headers=AUTH,
        json={
            "request_id": "req_rwtop001",
            "message": "Toplam kaç kayıtlı müşterimiz var?",
            "prior_report": TURN1_PRIOR,
            "thread_history": TURN1_HISTORY,
        },
    )
    assert res.status_code == 200
    body = res.json()
    assert body["rewritten"] is True
    assert body["is_followup"] is False
    assert body["sql_tables"] == ["customers"]

    # Zero carry-over tables from old orders/order_items/products turn!
    assert len(captured) == 1
    assert captured[0]["carry_over_tables"] == ()

    # Prior SQL report must NOT contaminate the new topic prompt!
    gen_sys = fake.calls[1][0]["content"]
    assert "Prior published report in this thread" not in gen_sys
    assert "order_items" not in gen_sys or "Schema:" in gen_sys  # flat mode lists dump tables, not prior SQL
    assert TURN1_SQL not in gen_sys


# ---------------------------------------------------------------------------
# Scenario 5: Rewriter timeout / malformed JSON -> crash-proof fallback
# ---------------------------------------------------------------------------


@pytest.mark.parametrize(
    "bad_rewrite",
    [
        LLMError("LLM_TIMEOUT", "timeout", "rewriter timed out"),
        "not valid json {{{",
        '{"is_followup": "yes", "standalone_query": "x"}',
        '{"is_followup": true, "standalone_query": "   "}',
    ],
)
def test_rewriter_failure_falls_back_gracefully_without_crashing(
    client: TestClient,
    script: Script,
    monkeypatch: pytest.MonkeyPatch,
    caplog: pytest.LogCaptureFixture,
    bad_rewrite: Any,
) -> None:
    captured: list[dict[str, Any]] = []
    from app.api import mention as mention_mod

    orig_retrieve = mention_mod.retrieve

    def _spy(question: str, **kwargs: Any):
        captured.append({"question": question, **kwargs})
        return orig_retrieve(question, **kwargs)

    monkeypatch.setattr(mention_mod, "retrieve", _spy)

    script(bad_rewrite, _sql_reply("SELECT id FROM orders LIMIT 5"))

    with caplog.at_level(logging.INFO, logger="app.api.mention"):
        res = client.post(
            "/v1/mention",
            headers=AUTH,
            json={
                "request_id": "req_rwfb0001",
                "message": "peki geçen ay için?",
                "prior_report": TURN1_PRIOR,
                "thread_history": TURN1_HISTORY,
            },
        )

    assert res.status_code == 200
    body = res.json()
    assert body["rewritten"] is False
    assert body["rewrite_fallback"] is True
    assert body["is_followup"] is True
    assert body["sql"] == "SELECT id FROM orders LIMIT 5"

    # Fallback keeps prior question + carry-over tables safely.
    assert len(captured) == 1
    assert "peki geçen ay için?" in captured[0]["question"]
    assert TURN1_PRIOR["question"] in captured[0]["question"]
    assert set(captured[0]["carry_over_tables"]) == {"order_items", "orders", "products"}

    # Zero-PII structured log records fallback without raw user message or SQL.
    logs = [r.message for r in caplog.records if r.name == "app.api.mention"]
    assert logs
    parsed = json.loads(logs[-1])
    assert parsed["rewrite_fallback"] is True
    assert parsed["carry_over_tables_n"] == 3
    assert "peki geçen ay" not in logs[-1]


# ---------------------------------------------------------------------------
# Scenario 6: DB Retry (preview or execution) preserves rewrite_context and
#             NEVER loses retrieval grounding or calls rewriter again!
# ---------------------------------------------------------------------------


def test_retry_reuses_rewrite_context_without_calling_rewriter_or_losing_tables(
    client: TestClient, script: Script, monkeypatch: pytest.MonkeyPatch
) -> None:
    captured: list[dict[str, Any]] = []
    from app.api import mention as mention_mod

    orig_retrieve = mention_mod.retrieve

    def _spy(question: str, **kwargs: Any):
        captured.append({"question": question, **kwargs})
        return orig_retrieve(question, **kwargs)

    monkeypatch.setattr(mention_mod, "retrieve", _spy)

    fake = script(
        _sql_reply(
            "SELECT c.full_name, SUM(oi.quantity) AS adet "
            "FROM orders o JOIN customers c ON c.id = o.customer_id "
            "JOIN order_items oi ON oi.order_id = o.id GROUP BY c.full_name"
        )
    )

    res = client.post(
        "/v1/mention",
        headers=AUTH,
        json={
            "request_id": "req_rwret001",
            "message": "bunu şehre göre böl",
            "prior_report": TURN1_PRIOR,
            "thread_history": TURN1_HISTORY,
            "rewrite_context": {
                "is_followup": True,
                "standalone_query": "2025 Ocak ayında en çok satan 5 ürünün müşteri şehrine göre satış adedi",
                "keywords": ["müşteri", "şehir", "satış adedi"],
            },
            "previous_attempt": {
                "sql": "SELECT c.city, SUM(oi.quantity) FROM orders o JOIN customers c ON c.id = o.customer_id JOIN order_items oi ON oi.order_id = o.id GROUP BY c.city",
                "error": 'PostgreSQL 42703: column c.city does not exist',
            },
        },
    )

    assert res.status_code == 200
    body = res.json()
    assert len(fake.calls) == 1  # rewriter NOT called on retry!
    assert body["rewritten"] is True
    assert body["retry_thinking"] is True
    assert len(captured) == 1
    assert captured[0]["question"] == "2025 Ocak ayında en çok satan 5 ürünün müşteri şehrine göre satış adedi"
    assert "şehir" in (captured[0]["lexical_query"] or "")
    # Carry-over includes BOTH prior tables AND previous_attempt tables (customers)!
    assert set(captured[0]["carry_over_tables"]) == {
        "customers",
        "order_items",
        "orders",
        "products",
    }


# ---------------------------------------------------------------------------
# Scenario 7: Structural same-SQL guard catches alias-only diagnostic repeats
# ---------------------------------------------------------------------------


def test_is_effectively_same_sql_catches_alias_only_rename() -> None:
    sql_a = (
        "SELECT p.name AS urun, SUM(oi.quantity) AS adet "
        "FROM orders o JOIN order_items oi ON oi.order_id = o.id "
        "JOIN products p ON p.id = oi.product_id GROUP BY p.name LIMIT 5"
    )
    sql_b = (
        "SELECT p.name AS product_name, SUM(oi.quantity) AS toplam_satis "
        "FROM orders o JOIN order_items oi ON oi.order_id = o.id "
        "JOIN products p ON p.id = oi.product_id GROUP BY p.name LIMIT 5"
    )
    sql_c = (
        "SELECT p.name AS product_name, COUNT(DISTINCT o.id) AS siparis_sayisi, "
        "SUM(oi.quantity) AS toplam_satis "
        "FROM orders o JOIN order_items oi ON oi.order_id = o.id "
        "JOIN products p ON p.id = oi.product_id GROUP BY p.name LIMIT 5"
    )
    assert is_effectively_same_sql(sql_a, sql_b) is True
    assert is_effectively_same_sql(sql_a, sql_c) is False


def test_extract_tables_returns_canonical_base_tables() -> None:
    dump = load_dump(FIXTURES / "schema_dump.json")
    assert extract_tables(TURN1_SQL, dump) == ("order_items", "orders", "products")
    assert extract_tables("not valid sql ???", dump) == ()


def test_build_rewrite_messages_caps_history_to_last_3_turns() -> None:
    history = [
        ThreadSQLTurn(question=f"Soru {i}", sql=f"SELECT {i} FROM orders", tables=["orders"])
        for i in range(1, 6)
    ]
    msgs = build_rewrite_messages(
        message="peki geçen ay?",
        history=history,
        reference_date=date(2026, 12, 19),
    )
    content = msgs[1]["content"]
    assert "Today is 2026-12-19" in content
    assert "Soru 1" not in content
    assert "Soru 2" not in content
    assert "Soru 3" in content
    assert "Soru 4" in content
    assert "Soru 5" in content


def test_rewriter_parses_is_diagnostic_and_enforces_followup_invariant() -> None:
    history = [
        ThreadSQLTurn(question="Ocak satışları", sql=TURN1_SQL, tables=["order_items", "orders", "products"])
    ]
    cfg = Settings(llm_mode="fake", ai_internal_token="test-internal-token-1234")
    # 1. Follow-up diagnostic -> True
    rw_diag = rewrite_followup(
        client=FakeClient(cfg, script=[_rw_reply(is_followup=True, is_diagnostic=True, standalone_query="Ocak satışları kök neden", keywords=["satış"])]),
        message="bunun arkasında ne var?",
        history=history,
        reference_date=date(2026, 12, 19),
        timeout_s=5.0,
    )
    assert rw_diag.fallback is False
    assert rw_diag.is_followup is True
    assert rw_diag.is_diagnostic is True

    # 2. Topic change with is_diagnostic=True -> forced False (invariant)
    rw_topic = rewrite_followup(
        client=FakeClient(cfg, script=[_rw_reply(is_followup=False, is_diagnostic=True, standalone_query="Mevcut depo stoğu", keywords=["stok"])]),
        message="depoda kaç ürün var?",
        history=history,
        reference_date=date(2026, 12, 19),
        timeout_s=5.0,
    )
    assert rw_topic.fallback is False
    assert rw_topic.is_followup is False
    assert rw_topic.is_diagnostic is False

    # 3. Missing is_diagnostic defaults to False
    rw_omitted = rewrite_followup(
        client=FakeClient(cfg, script=['{"is_followup": true, "standalone_query": "2025 Ocak en yüksek 5 ürün", "keywords": []}']),
        message="en yüksek 5",
        history=history,
        reference_date=date(2026, 12, 19),
        timeout_s=5.0,
    )
    assert rw_omitted.fallback is False
    assert rw_omitted.is_diagnostic is False

    # 4. Non-boolean is_diagnostic triggers safe fallback
    rw_bad = rewrite_followup(
        client=FakeClient(cfg, script=['{"is_followup": true, "is_diagnostic": "yes", "standalone_query": "x"}']),
        message="neden?",
        history=history,
        reference_date=date(2026, 12, 19),
        timeout_s=5.0,
    )
    assert rw_bad.fallback is True
    assert rw_bad.is_diagnostic is False


def test_rewriter_prompt_enforces_no_fabrication_and_neutral_diagnostic_output() -> None:
    history = [
        ThreadSQLTurn(
            question="2025 Ocak ayının en yüksek tutarlı 5 satışını isteyeceğim.",
            sql=(
                "SELECT o.id, o.customer_id, o.total_amount, o.order_date "
                "FROM orders o WHERE o.order_date >= DATE '2025-01-01' "
                "AND o.order_date < DATE '2025-02-01' ORDER BY o.total_amount DESC LIMIT 5"
            ),
            tables=["orders"],
        )
    ]
    msgs = build_rewrite_messages(
        message="Bunun arkasındaki sebep nedir, kırılımlarıyla inceleyelim",
        history=history,
        reference_date=date(2026, 12, 20),
    )
    sys_prompt = msgs[0]["content"]
    # No-fabrication rule + balanced neutral/positive/negative examples + dimension keywords rule
    assert "STRICT FAITHFULNESS (no fabrication)" in sys_prompt
    assert "bunun arkasındaki sebep nedir?" in sys_prompt
    assert "bu yüksek tutarın kaynağı ne?" in sys_prompt
    assert "neden düşük?" in sys_prompt
    assert "product" in sys_prompt and "category" in sys_prompt

    cfg = Settings(llm_mode="fake", ai_internal_token="test-internal-token-1234")
    neutral_standalone = (
        "2025 Ocak ayındaki en yüksek tutarlı 5 siparişin arkasındaki etkenleri ve kırılımlarını incele"
    )
    dim_keywords = ["ürün", "kategori", "müşteri", "şehir", "product", "category", "customer", "city"]
    rw = rewrite_followup(
        client=FakeClient(
            cfg,
            script=[
                _rw_reply(
                    is_followup=True,
                    is_diagnostic=True,
                    standalone_query=neutral_standalone,
                    keywords=dim_keywords,
                )
            ],
        ),
        message="Bunun arkasındaki sebep nedir, kırılımlarıyla inceleyelim",
        history=history,
        reference_date=date(2026, 12, 20),
        timeout_s=5.0,
    )
    assert rw.fallback is False
    assert rw.is_followup is True
    assert rw.is_diagnostic is True
    assert rw.standalone_query == neutral_standalone
    assert "düşük" not in rw.standalone_query.lower()
    assert set(dim_keywords).issubset(set(rw.keywords))
