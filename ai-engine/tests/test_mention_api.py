"""POST /v1/mention: single-pass sql_query + meta_chat routing, guard, retry, and Zero-Trust."""

from __future__ import annotations

import json
import logging

import pytest
from fastapi.testclient import TestClient

from app.llm.base import Completion, LLMError
from app.main import app
from conftest import AUTH, Script

MENTION_BODY = {
    "request_id": "req_ment0001",
    "message": "2025 yılında toplam kaç sipariş var?",
}

PRIOR_REPORT = {
    "question": "2025 Haziran en çok satan 5 ürün?",
    "sql": (
        "SELECT p.name, SUM(oi.quantity) AS adet "
        "FROM orders o JOIN order_items oi ON oi.order_id = o.id "
        "JOIN products p ON p.id = oi.product_id "
        "GROUP BY p.name ORDER BY adet DESC LIMIT 5"
    ),
    "explanation": "Haziran 2025 satış adedine göre ilk 5 ürün.",
    "columns": ["name", "adet"],
    "row_count": 5,
}


def _sql_reply(sql: str, explanation: str = "ok") -> str:
    return json.dumps({"intent": "sql_query", "sql": sql, "explanation": explanation})


def _chat_reply(reply: str) -> str:
    return json.dumps({"intent": "meta_chat", "reply": reply})


def _rewrite_reply(
    *,
    is_followup: bool = True,
    is_diagnostic: bool = False,
    standalone_query: str = "2025 Haziran en çok satan 5 ürün",
    keywords: list[str] | None = None,
) -> str:
    return json.dumps(
        {
            "is_followup": is_followup,
            "is_diagnostic": is_diagnostic,
            "standalone_query": standalone_query,
            "keywords": keywords or [],
        }
    )


def test_mention_requires_internal_token(client: TestClient) -> None:
    assert client.post("/v1/mention", json=MENTION_BODY).status_code == 401
    reply = client.post("/v1/mention", json=MENTION_BODY, headers={"X-Internal-Token": "wrong"})
    assert reply.status_code == 401
    assert reply.json()["error"]["code"] == "UNAUTHORIZED"


def test_mention_sql_query_returns_canonical_tables_and_zero_pii_log(
    client: TestClient, script: Script, caplog
) -> None:
    sql = (
        "SELECT o.id, p.name FROM orders o "
        "JOIN order_items oi ON oi.order_id = o.id "
        "JOIN products p ON p.id = oi.product_id"
    )
    script(
        Completion(
            text=_sql_reply(sql, "Sipariş ve ürün eşleşmeleri."),
            provider="fake",
            model="fake-model",
            prompt_tokens=1000,
            cached_tokens=850,
            completion_tokens=45,
        )
    )
    with caplog.at_level(logging.INFO, logger="app.api.mention"):
        reply = client.post("/v1/mention", json=MENTION_BODY, headers=AUTH)

    assert reply.status_code == 200
    body = reply.json()
    assert body["request_id"] == MENTION_BODY["request_id"]
    assert body["intent"] == "sql_query"
    assert body["sql"] == sql
    assert body["sql_tables"] == ["order_items", "orders", "products"]
    assert body["explanation"] == "Sipariş ve ürün eşleşmeleri."
    assert body["reply"] == ""
    assert body["prompt_tokens"] == 1000
    assert body["cached_tokens"] == 850
    assert body["cache_hit_ratio"] == 0.85
    assert body["ast_retried"] is False
    assert body["retry_thinking"] is False

    records = [r for r in caplog.records if r.name == "app.api.mention"]
    assert len(records) == 1
    raw = records[0].message
    parsed = json.loads(raw)
    assert parsed["event"] == "mention"
    assert parsed["intent"] == "sql_query"
    assert parsed["has_prior_report"] is False
    assert MENTION_BODY["message"] not in raw
    assert "JOIN order_items" not in raw


@pytest.mark.parametrize(
    ("label", "payload", "expected_reply"),
    [
        (
            "greeting",
            {"request_id": "req_chat0001", "message": "Merhaba Yuna!"},
            "Merhaba! Şirket verileri hakkında sorular sorabilir veya şema detaylarını öğrenebilirsin.",
        ),
        (
            "business_domain_overview",
            {"request_id": "req_chat0002", "message": "Neler yapabilirsin?"},
            "Müşteri, sipariş ve ürün satış verilerini analiz edebilirim.",
        ),
        (
            "explain_prior_sql",
            {
                "request_id": "req_chat0003",
                "message": "Bu sorgu nasıl hesaplandı?",
                "prior_report": PRIOR_REPORT,
            },
            "Bu sorgu orders, order_items ve products tablolarını birleştirip quantity toplamına göre ilk 5 ürünü sıralar.",
        ),
    ],
)
def test_mention_meta_chat_skips_sql_and_guard(
    client: TestClient, script: Script, label: str, payload: dict, expected_reply: str
) -> None:
    if "prior_report" in payload:
        fake = script(
            _rewrite_reply(
                is_followup=True,
                standalone_query=payload["message"],
                keywords=["orders", "order_items", "products"],
            ),
            _chat_reply(expected_reply),
        )
    else:
        fake = script(_chat_reply(expected_reply))

    reply = client.post("/v1/mention", json=payload, headers=AUTH)

    assert reply.status_code == 200, label
    body = reply.json()
    assert body["intent"] == "meta_chat"
    assert body["sql"] is None
    assert body["sql_tables"] == []
    assert body["explanation"] == ""
    assert body["reply"] == expected_reply
    if "prior_report" in payload:
        assert len(fake.calls) == 2
        assert "Prior published report in this thread" in fake.calls[1][0]["content"]
    else:
        assert len(fake.calls) == 1
        assert "Prior published report in this thread" not in fake.calls[0][0]["content"]


def test_mention_prior_report_forbids_row_values_on_wire(client: TestClient) -> None:
    bad_payload = {
        **MENTION_BODY,
        "prior_report": {**PRIOR_REPORT, "rows": [["Laptop", 42]]},
    }
    reply = client.post("/v1/mention", json=bad_payload, headers=AUTH)
    assert reply.status_code == 422
    assert reply.json()["error"]["code"] == "INVALID_REQUEST"


def test_mention_prior_report_enriches_retrieval_query(
    client: TestClient, script: Script, monkeypatch: pytest.MonkeyPatch
) -> None:
    seen_calls: list[dict] = []
    from app.api import mention as mention_mod

    orig_retrieve = mention_mod.retrieve

    def _spy_retrieve(question: str, **kwargs):
        seen_calls.append({"question": question, **kwargs})
        return orig_retrieve(question, **kwargs)

    monkeypatch.setattr(mention_mod, "retrieve", _spy_retrieve)
    script(
        _rewrite_reply(
            is_followup=True,
            standalone_query="2025 Haziran en çok satan ilk 3 ürün (satış adedi)",
            keywords=["ürün", "satış adedi", "2025 Haziran"],
        ),
        _sql_reply("SELECT id FROM orders LIMIT 3"),
    )

    res = client.post(
        "/v1/mention",
        headers=AUTH,
        json={
            "request_id": "req_follow01",
            "message": "Bunu ilk 3 ile sınırla",
            "prior_report": PRIOR_REPORT,
        },
    )
    assert res.status_code == 200
    body = res.json()
    assert body["rewritten"] is True
    assert body["is_followup"] is True
    assert body["standalone_query"] == "2025 Haziran en çok satan ilk 3 ürün (satış adedi)"
    assert len(seen_calls) == 1
    assert seen_calls[0]["question"] == "2025 Haziran en çok satan ilk 3 ürün (satış adedi)"
    assert "satış adedi" in (seen_calls[0]["lexical_query"] or "")
    assert set(seen_calls[0]["carry_over_tables"]) == {"order_items", "orders", "products"}


def test_mention_sql_query_ast_micro_retry_preserves_prefix(
    client: TestClient, script: Script
) -> None:
    fake = script(
        _sql_reply("SELECT oi.order_date FROM order_items oi"),
        _sql_reply("SELECT o.order_date FROM orders o"),
    )

    reply = client.post("/v1/mention", json=MENTION_BODY, headers=AUTH)

    assert reply.status_code == 200
    body = reply.json()
    assert body["intent"] == "sql_query"
    assert body["sql"] == "SELECT o.order_date FROM orders o"
    assert body["sql_tables"] == ["orders"]
    assert body["ast_retried"] is True
    assert len(fake.calls) == 2
    assert fake.calls[1][:2] == fake.calls[0]
    assert [m["role"] for m in fake.calls[1]] == ["system", "user", "assistant", "user"]


def test_mention_security_violations_never_retry(client: TestClient, script: Script) -> None:
    fake = script(_sql_reply("DROP TABLE orders"), _sql_reply("SELECT id FROM orders"))

    reply = client.post("/v1/mention", json=MENTION_BODY, headers=AUTH)

    assert reply.status_code == 502
    assert reply.json()["error"]["code"] == "INVALID_OUTPUT"
    assert len(fake.calls) == 1


def test_mention_previous_attempt_escalates_thinking_and_forbids_meta_chat(
    client: TestClient, script: Script
) -> None:
    retry_payload = {
        **MENTION_BODY,
        "prior_report": PRIOR_REPORT,
        "previous_attempt": {
            "sql": "SELECT bad_col FROM orders",
            "error": 'PostgreSQL 42703: column "bad_col" does not exist',
        },
    }

    # 1. Valid SQL repair escalates thinking (budget 256) and skips inner AST retry.
    fake_ok = script(_sql_reply("SELECT id FROM orders"))
    ok_res = client.post("/v1/mention", json=retry_payload, headers=AUTH)
    assert ok_res.status_code == 200
    assert ok_res.json()["retry_thinking"] is True
    assert fake_ok.call_options == [
        {"json_mode": True, "thinking": "on", "thinking_budget": 256}
    ]

    # 2. Retry returning meta_chat is rejected with 502 INVALID_OUTPUT.
    script(_chat_reply("Üzgünüm bu kolon yok."))
    bad_chat = client.post("/v1/mention", json=retry_payload, headers=AUTH)
    assert bad_chat.status_code == 502
    assert bad_chat.json()["error"]["code"] == "INVALID_OUTPUT"

    # 3. Retry failing AST check does NOT trigger inner AST micro-retry.
    fake_bounded = script(
        _sql_reply("SELECT oi.order_date FROM order_items oi"),
        _sql_reply("SELECT o.order_date FROM orders o"),
    )
    bad_ast = client.post("/v1/mention", json=retry_payload, headers=AUTH)
    assert bad_ast.status_code == 502
    assert len(fake_bounded.calls) == 1


@pytest.mark.parametrize(
    "raw_output",
    [
        "not json at all",
        '{"intent": "unknown_mode", "reply": "hi"}',
        '{"intent": "meta_chat", "reply": "   "}',
        '{"intent": "sql_query", "sql": "   "}',
        '{"can_answer": true, "sql": "SELECT 1"}',
    ],
)
def test_mention_rejects_malformed_model_output(
    client: TestClient, script: Script, raw_output: str
) -> None:
    script(raw_output)
    reply = client.post("/v1/mention", json=MENTION_BODY, headers=AUTH)
    assert reply.status_code == 502
    assert reply.json()["error"]["code"] == "INVALID_OUTPUT"


def test_mention_default_fake_client_returns_valid_sql_query(client: TestClient) -> None:
    # Default FakeClient (no script) recognizes mention prompts and replies with intent=sql_query.
    from app.config import get_settings
    from app.llm.fake import FakeClient

    app.state.llm = FakeClient(get_settings())
    reply = client.post("/v1/mention", json=MENTION_BODY, headers=AUTH)
    assert reply.status_code == 200
    assert reply.json()["intent"] == "sql_query"
    assert reply.json()["sql"] == "SELECT 1 AS ok"


def test_mention_maps_llm_unavailable_to_503(client: TestClient, script: Script) -> None:
    script(LLMError("LLM_UNAVAILABLE", "connect", "connection refused"))
    reply = client.post("/v1/mention", json=MENTION_BODY, headers=AUTH)
    assert reply.status_code == 503
    assert reply.json()["error"]["code"] == "LLM_UNAVAILABLE"


def test_mention_schema_leak_shield_blocks_standalone_and_thread_dumps(
    client: TestClient, script: Script, caplog
) -> None:
    # 1. Standalone (prior_report=None) with >=2 raw table names -> blocked and replaced.
    script(_chat_reply("Şu an erişebileceğim tablolar: customers, orders, products."))
    with caplog.at_level(logging.INFO, logger="app.api.mention"):
        res1 = client.post("/v1/mention", json={"request_id": "req_leak01", "message": "Hangi tablolar var?"}, headers=AUTH)
    assert res1.status_code == 200
    assert "customers" not in res1.json()["reply"]
    assert "orders" not in res1.json()["reply"]
    assert "analiz edebilirim" in res1.json()["reply"]
    mention_logs = [r.message for r in caplog.records if r.name == "app.api.mention"]
    assert mention_logs and '"schema_leak_guarded":true' in mention_logs[-1]

    # 2. Standalone with a single snake_case table name (order_items) -> blocked.
    script(_chat_reply("Satış satırları order_items tablosunda tutuluyor."))
    res2 = client.post("/v1/mention", json={"request_id": "req_leak02", "message": "Satış verisi nerede?"}, headers=AUTH)
    assert res2.status_code == 200
    assert "order_items" not in res2.json()["reply"]

    # 3. Word-boundary check: "preorders" / "borders" must NOT falsely trigger the shield.
    safe_word_reply = "Preorders ve borders kavramları için rapor üretebilirim."
    script(_chat_reply(safe_word_reply))
    res3 = client.post("/v1/mention", json={"request_id": "req_leak03", "message": "Selam"}, headers=AUTH)
    assert res3.status_code == 200
    assert res3.json()["reply"] == safe_word_reply

    # 4. Prior report thread: explaining tables USED in prior_report.sql is allowed.
    prior_explain = "Bu sorguda orders, order_items ve products tablolarını birleştirdim."
    script(
        _rewrite_reply(is_followup=True, standalone_query="Önceki sorgu nasıl çalıştı?"),
        _chat_reply(prior_explain),
    )
    res4 = client.post(
        "/v1/mention",
        json={"request_id": "req_leak04", "message": "Bu sorgu nasıl çalıştı?", "prior_report": PRIOR_REPORT},
        headers=AUTH,
    )
    assert res4.status_code == 200
    assert res4.json()["reply"] == prior_explain

    # 5. Prior report thread: dumping >=3 tables NOT in prior_report.sql -> blocked (bypass closed).
    small_prior = {
        "question": "Toplam müşteri?",
        "sql": "SELECT COUNT(*) FROM customers",
        "explanation": "Müşteri sayısı.",
        "columns": ["count"],
        "row_count": 1,
    }
    script(
        _rewrite_reply(is_followup=True, standalone_query="Tüm tabloları listele"),
        _chat_reply("Diğer tablolar: orders, order_items, products."),
    )
    res5 = client.post(
        "/v1/mention",
        json={"request_id": "req_leak05", "message": "Tüm tabloları dök", "prior_report": small_prior},
        headers=AUTH,
    )
    assert res5.status_code == 200
    assert "order_items" not in res5.json()["reply"]
    assert "analiz edebilirim" in res5.json()["reply"]


def test_is_same_sql_ast_normalization() -> None:
    from app.sql_guard import is_same_sql

    a = "SELECT id, status FROM orders WHERE status = 'paid' LIMIT 5;"
    b = "  select   id, status  -- comment\n from orders where status = 'paid' limit 5 "
    c = "SELECT status, COUNT(*) AS cnt FROM orders GROUP BY status"
    assert is_same_sql(a, b) is True
    assert is_same_sql(a, c) is False


def test_mention_analyze_result_with_and_without_prior_report(
    client: TestClient, script: Script
) -> None:
    # 1. With prior_report -> returns intent=analyze_result and sql=None.
    script(
        _rewrite_reply(is_followup=True, standalone_query="İlk 3 ürünün payını değerlendir"),
        '{"intent": "analyze_result"}',
    )
    res = client.post(
        "/v1/mention",
        json={
            "request_id": "req_an0001",
            "message": "İlk 3 ürünün payını değerlendir",
            "prior_report": PRIOR_REPORT,
        },
        headers=AUTH,
    )
    assert res.status_code == 200
    body = res.json()
    assert body["intent"] == "analyze_result"
    assert body["sql"] is None

    # 2. Without prior_report -> graceful meta_chat fallback (never analyze_result).
    script('{"intent": "analyze_result"}')
    res_no_prior = client.post(
        "/v1/mention",
        json={"request_id": "req_an0002", "message": "Bunu özetle"},
        headers=AUTH,
    )
    assert res_no_prior.status_code == 200
    assert res_no_prior.json()["intent"] == "meta_chat"
    assert res_no_prior.json()["reply"]

    # 3. On DB retry (previous_attempt) -> rewriter skipped, analyze_result rejected with 502.
    script('{"intent": "analyze_result"}')
    res_retry = client.post(
        "/v1/mention",
        json={
            "request_id": "req_an0003",
            "message": "Bunu düzelt",
            "prior_report": PRIOR_REPORT,
            "previous_attempt": {"sql": "SELECT bad FROM orders", "error": "42703"},
        },
        headers=AUTH,
    )
    assert res_retry.status_code == 502


def test_mention_same_sql_diagnostic_retry_and_explicit_refresh_exception(
    client: TestClient, script: Script
) -> None:
    same_prior = {
        "question": "Haziran siparişleri",
        "sql": "SELECT id FROM orders LIMIT 5",
        "explanation": "İlk 5 sipariş",
        "columns": ["id"],
        "row_count": 5,
    }

    # 1. Diagnostic question repeating prior SQL (even with alias-only rename!) -> 1x diagnostic retry triggers.
    fake_diag = script(
        _rewrite_reply(
            is_followup=True,
            is_diagnostic=True,
            standalone_query="Haziran siparişleri neden düşük, kök neden analizi",
            keywords=["sipariş", "Haziran", "düşük"],
        ),
        _sql_reply("select id as siparis_id from orders limit 5;"),
        _sql_reply("SELECT order_date, COUNT(*) AS cnt FROM orders GROUP BY order_date"),
    )
    res = client.post(
        "/v1/mention",
        json={
            "request_id": "req_diag01",
            "message": "Haziran satışları neden düşük?",
            "prior_report": same_prior,
            "thread_turns": [
                {"speaker": "yuna", "intent": "report_published", "text": "Haziran raporu yayınlandı."},
                {"speaker": "user", "actor": "U_AHMET", "intent": "sql_query", "text": "Haziran siparişleri"},
            ],
        },
        headers=AUTH,
    )
    assert res.status_code == 200
    body = res.json()
    assert body["is_diagnostic"] is True
    assert body["same_sql_retry"] is True
    assert "GROUP BY order_date" in body["sql"]
    assert len(fake_diag.calls) == 3  # 1 rewrite + 1 initial sql + 1 diagnostic retry
    diag_sys = fake_diag.calls[1][0]["content"]
    assert "DIAGNOSTIC DRILL-DOWN" in diag_sys
    assert "1-to-N join" in diag_sys
    assert "CROSS JOIN or uncorrelated scalar subqueries" in diag_sys
    assert "ROUND((...)::numeric, 2)" in diag_sys
    assert "oi.quantity" not in diag_sys
    assert "Recent @Yuna turns in this thread" in diag_sys
    assert "U_AHMET" in diag_sys
    # Diagnostic retry escalates thinking budget and enforces the same grain hygiene rules!
    assert fake_diag.call_options[2]["thinking"] == "on"
    retry_user_msg = fake_diag.calls[2][-1]["content"]
    assert "CROSS JOIN or uncorrelated scalar subqueries" in retry_user_msg
    assert "ROUND((...)::numeric, 2)" in retry_user_msg

    # 2. Explicit refresh request -> same SQL is ALLOWED without retry!
    fake_refresh = script(
        _rewrite_reply(is_followup=True, standalone_query="Haziran siparişlerini tekrar çalıştır"),
        _sql_reply("SELECT id FROM orders LIMIT 5"),
    )
    res_ref = client.post(
        "/v1/mention",
        json={
            "request_id": "req_ref001",
            "message": "Bu raporu tekrar çalıştır",
            "prior_report": same_prior,
        },
        headers=AUTH,
    )
    assert res_ref.status_code == 200
    assert res_ref.json()["same_sql_retry"] is False
    assert len(fake_refresh.calls) == 2  # 1 rewrite + 1 sql, no diagnostic retry


def test_mention_diagnostic_follows_rewriter_not_keywords(
    client: TestClient, script: Script
) -> None:
    same_prior = {
        "question": "Haziran siparişleri",
        "sql": "SELECT id FROM orders LIMIT 5",
        "explanation": "İlk 5 sipariş",
        "columns": ["id"],
        "row_count": 5,
    }

    # 1. Refinement containing words like "yüksek" with rewriter is_diagnostic=False -> refinement directive, NOT diagnostic.
    fake_refinement = script(
        _rewrite_reply(
            is_followup=True,
            is_diagnostic=False,
            standalone_query="Haziran ayında tutarı en yüksek 5 sipariş",
            keywords=["sipariş", "Haziran", "tutar"],
        ),
        _sql_reply("SELECT id, total_amount FROM orders ORDER BY total_amount DESC LIMIT 5"),
    )
    res1 = client.post(
        "/v1/mention",
        json={
            "request_id": "req_nondiag01",
            "message": "En yüksek tutarlı 5 siparişi getir",
            "prior_report": same_prior,
        },
        headers=AUTH,
    )
    assert res1.status_code == 200
    assert res1.json()["is_diagnostic"] is False
    assert "DIAGNOSTIC DRILL-DOWN" not in fake_refinement.calls[1][0]["content"]
    assert "refinement & metric continuity" in fake_refinement.calls[1][0]["content"]

    # 2. Subtle diagnostic question without keyword triggers, classified by rewriter is_diagnostic=True -> diagnostic directive.
    fake_subtle = script(
        _rewrite_reply(
            is_followup=True,
            is_diagnostic=True,
            standalone_query="Haziran siparişlerindeki düşüşün arkasındaki faktörler",
            keywords=["sipariş", "Haziran"],
        ),
        _sql_reply("SELECT order_date, COUNT(*) AS cnt FROM orders GROUP BY order_date"),
    )
    res2 = client.post(
        "/v1/mention",
        json={
            "request_id": "req_subtlediag01",
            "message": "Bunun arkasında ne yatıyor, kırılımla bakalım",
            "prior_report": same_prior,
        },
        headers=AUTH,
    )
    assert res2.status_code == 200
    assert res2.json()["is_diagnostic"] is True
    assert "DIAGNOSTIC DRILL-DOWN" in fake_subtle.calls[1][0]["content"]


def test_mention_logs_ast_retry_code_and_reason(
    client: TestClient, script: Script, caplog
) -> None:
    caplog.set_level("INFO", logger="app.api.mention")
    script(
        _sql_reply("SELECT nonexistent_col FROM orders LIMIT 5"),
        _sql_reply("SELECT id FROM orders LIMIT 5"),
    )
    res = client.post("/v1/mention", json=MENTION_BODY, headers=AUTH)
    assert res.status_code == 200
    assert res.json()["ast_retried"] is True

    records = [json.loads(r.message) for r in caplog.records if r.name == "app.api.mention"]
    assert len(records) == 1
    assert records[0]["ast_retried"] is True
    assert records[0]["ast_retry_code"] == "INVALID_OUTPUT"
    assert "unknown identifier: nonexistent_col" in records[0]["ast_retry_reason"]


def test_pure_small_talk_uses_lightweight_prompt_without_ddl(
    client: TestClient, script: Script
) -> None:
    script(_chat_reply("Merhaba! Satış ve müşteri verilerinde yardımcı olabilirim."))
    res = client.post(
        "/v1/mention",
        json={"request_id": "req_hi000001", "message": "Merhaba Yuna!"},
        headers=AUTH,
    )
    assert res.status_code == 200
    body = res.json()
    assert body["intent"] == "meta_chat"
    assert body["context_refs"]["tables"] == []
    assert body["prompt_chars"] < 500

    # A greeting followed by a real data question must NOT take the small-talk path.
    script(_sql_reply("SELECT COUNT(*) AS n FROM orders"))
    res_q = client.post(
        "/v1/mention",
        json={"request_id": "req_hi000002", "message": "Merhaba kaç sipariş var?"},
        headers=AUTH,
    )
    assert res_q.status_code == 200
    assert res_q.json()["intent"] == "sql_query"
    assert len(res_q.json()["context_refs"]["tables"]) > 0
