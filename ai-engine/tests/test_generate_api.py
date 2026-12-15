"""POST /v1/sql/generate: response paths, AST micro-retry boundary, and zero-PII telemetry."""

from __future__ import annotations

import json
import logging

import pytest
from fastapi.testclient import TestClient

from app.config import get_settings
from app.llm.base import Completion, LLMError
from app.main import app

from conftest import AUTH, BODY, Script


def _answer(sql: str) -> str:
    return json.dumps({"can_answer": True, "sql": sql, "explanation": "ok"})


def test_generates_sql_with_telemetry(client: TestClient, script: Script, caplog) -> None:
    script(
        Completion(
            text=_answer("SELECT id FROM orders"),
            provider="fake",
            model="fake-model",
            prompt_tokens=1000,
            cached_tokens=800,
            completion_tokens=40,
        )
    )
    with caplog.at_level(logging.INFO, logger="app.api.generate"):
        reply = client.post("/v1/sql/generate", json=BODY, headers=AUTH)

    assert reply.status_code == 200
    body = reply.json()
    assert body["sql"] == "SELECT id FROM orders"
    assert body["sql_tables"] == ["orders"]
    assert body["request_id"] == BODY["request_id"]
    assert body["model"] == {"provider": "fake", "name": "fake-model"}
    assert body["latency_ms"] >= 0
    assert set(body["context_refs"]) == {"glossary", "tables", "examples"}
    # RETRIEVAL_MODE=flat in the tests: every table is in scope, nothing is retrieved.
    assert body["context_refs"]["tables"] == ["customers", "order_items", "orders", "products"]
    assert body["context_refs"]["glossary"] == []
    assert len(body["prompt_version"]) == 12
    assert len(body["reference_date"]) == 10
    assert body["prompt_tokens"] == 1000
    assert body["cached_tokens"] == 800
    assert body["cache_hit_ratio"] == 0.8
    assert body["ast_retried"] is False
    assert body["guard_unknown"] == 0

    # Zero PII / zero SQL in structured log line.
    gen_records = [r for r in caplog.records if r.name == "app.api.generate"]
    assert len(gen_records) == 1
    raw_log = gen_records[0].message
    log_record = json.loads(raw_log)
    assert log_record["prompt_version"] == body["prompt_version"]
    assert log_record["reference_date"] == body["reference_date"]
    assert log_record["cache_hit_ratio"] == 0.8
    assert log_record["ast_retried"] is False
    assert "SELECT id FROM orders" not in raw_log
    assert BODY["question"] not in raw_log


def test_rejects_question_outside_schema(client: TestClient, script: Script) -> None:
    script('{"can_answer": false, "reason": "SCHEMA_MISSING", "explanation": "Verilen şemada maaş bilgisi yok."}')

    reply = client.post("/v1/sql/generate", json=BODY, headers=AUTH)

    assert reply.status_code == 422
    body = reply.json()
    assert body["error"]["code"] == "NO_RELEVANT_SCHEMA"
    assert body["error"]["message"] == "Verilen şemada maaş bilgisi yok."
    assert body["request_id"] == BODY["request_id"]


def test_rejects_out_of_scope_with_dedicated_code(client: TestClient, script: Script) -> None:
    script('{"can_answer": false, "reason": "OUT_OF_SCOPE", "explanation": "Yalnızca şirket verilerini sorgulayabilirim."}')

    reply = client.post(
        "/v1/sql/generate",
        json={**BODY, "question": "Merhaba Yuna!"},
        headers=AUTH,
    )

    assert reply.status_code == 422
    body = reply.json()
    assert body["error"]["code"] == "OUT_OF_SCOPE"
    assert body["error"]["message"] == "Yalnızca şirket verilerini sorgulayabilirim."
    assert body["request_id"] == BODY["request_id"]


def test_generates_canonical_sql_tables_for_join(client: TestClient, script: Script) -> None:
    script(
        _answer(
            "SELECT o.id, p.name FROM orders o "
            "JOIN order_items oi ON oi.order_id = o.id "
            "JOIN products p ON p.id = oi.product_id"
        )
    )

    reply = client.post("/v1/sql/generate", json=BODY, headers=AUTH)

    assert reply.status_code == 200
    assert reply.json()["sql_tables"] == ["order_items", "orders", "products"]


def test_rejects_non_json_model_output(client: TestClient, script: Script) -> None:
    script("sorry, I cannot help with that")

    reply = client.post("/v1/sql/generate", json=BODY, headers=AUTH)

    assert reply.status_code == 502
    assert reply.json()["error"] == {
        "code": "INVALID_OUTPUT",
        "message": "output is not JSON",
    }


@pytest.mark.parametrize(
    "bad_sql",
    [
        "DROP TABLE orders",
        "SELECT 1; SELECT 2",
        "SELECT * FROM pg_shadow",
        "SELECT pg_sleep(5)",
        "SELECT * FROM orders WHERE order_date >= CURRENT_DATE",
    ],
)
def test_security_violations_never_retry(
    client: TestClient, script: Script, bad_sql: str
) -> None:
    fake = script(_answer(bad_sql), _answer("SELECT id FROM orders"))

    reply = client.post("/v1/sql/generate", json=BODY, headers=AUTH)

    assert reply.status_code == 502
    assert reply.json()["error"]["code"] == "INVALID_OUTPUT"
    # Critical security boundary: never grant a second LLM call on injection/policy violations.
    assert len(fake.calls) == 1


def test_unknown_column_triggers_one_append_only_micro_retry(
    client: TestClient, script: Script
) -> None:
    fake = script(
        Completion(
            text=_answer("SELECT oi.order_date FROM order_items oi"),
            provider="fake",
            model="fake",
            prompt_tokens=900,
            cached_tokens=700,
        ),
        Completion(
            text=_answer("SELECT o.order_date FROM orders o"),
            provider="fake",
            model="fake",
            prompt_tokens=1000,
            cached_tokens=900,
        ),
    )

    reply = client.post("/v1/sql/generate", json=BODY, headers=AUTH)

    assert reply.status_code == 200
    body = reply.json()
    assert body["sql"] == "SELECT o.order_date FROM orders o"
    assert body["ast_retried"] is True
    assert body["guard_unknown"] == 0
    assert body["prompt_tokens"] == 1900
    assert body["cached_tokens"] == 1600
    assert len(fake.calls) == 2
    # Append-only retry preserves the [system, user] prefix byte-for-byte for KV cache.
    assert fake.calls[1][:2] == fake.calls[0]
    assert [m["role"] for m in fake.calls[1]] == ["system", "user", "assistant", "user"]
    assert "oi.order_date" in fake.calls[1][3]["content"]


def test_syntax_error_triggers_one_micro_retry_and_caps_at_one(
    client: TestClient, script: Script
) -> None:
    # First attempt fails syntax, second attempt still fails -> 502 after exactly 2 calls.
    fake = script(_answer("SELECT FROM WHERE (("), _answer("SELECT FROM WHERE (("))

    reply = client.post("/v1/sql/generate", json=BODY, headers=AUTH)

    assert reply.status_code == 502
    assert reply.json()["error"]["code"] == "INVALID_OUTPUT"
    assert len(fake.calls) == 2


def test_maps_unavailable_upstream_to_503(client: TestClient, script: Script) -> None:
    # The boot probe passed, so the upstream died after startup: 503, not a boot failure.
    script(LLMError("LLM_UNAVAILABLE", "connect", "connection refused"))

    reply = client.post("/v1/sql/generate", json=BODY, headers=AUTH)

    assert reply.status_code == 503
    body = reply.json()
    assert body["error"] == {"code": "LLM_UNAVAILABLE", "message": "LLM connect"}
    assert body["request_id"] == BODY["request_id"]


def test_maps_timeout_to_504(client: TestClient, script: Script) -> None:
    script(LLMError("LLM_TIMEOUT", "timeout", "read timed out"))

    reply = client.post("/v1/sql/generate", json=BODY, headers=AUTH)

    assert reply.status_code == 504
    body = reply.json()
    assert body["error"] == {"code": "LLM_TIMEOUT", "message": "LLM timeout"}
    # The body id wins over the header: Slack correlates on it.
    assert body["request_id"] == BODY["request_id"]


def test_requires_internal_token(client: TestClient) -> None:
    assert client.post("/v1/sql/generate", json=BODY).status_code == 401

    reply = client.post("/v1/sql/generate", json=BODY, headers={"X-Internal-Token": "wrong"})
    assert reply.status_code == 401
    assert reply.json()["error"]["code"] == "UNAUTHORIZED"


def test_validates_request_body(client: TestClient) -> None:
    reply = client.post("/v1/sql/generate", json={**BODY, "question": "ab"}, headers=AUTH)

    assert reply.status_code == 422
    body = reply.json()
    assert body["error"]["code"] == "INVALID_REQUEST"
    assert body["error"]["message"].startswith("body.question:")


def test_a_hallucinated_column_still_returns_200_in_log_mode(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    monkeypatch.setenv("LLM_MODE", "fake")
    monkeypatch.setenv("AI_INTERNAL_TOKEN", AUTH["X-Internal-Token"])
    monkeypatch.setenv("DUMP_PATH", "tests/fixtures/schema_dump.json")
    monkeypatch.setenv("GLOSSARY_PATH", "tests/fixtures/glossary.yaml")
    monkeypatch.setenv("RETRIEVAL_MODE", "flat")
    monkeypatch.setenv("SQL_GUARD_IDENTIFIERS", "log")
    get_settings.cache_clear()
    try:
        with TestClient(app) as log_client:
            from app.llm.fake import FakeClient

            app.state.llm = FakeClient(
                get_settings(), script=[_answer("SELECT oi.order_date FROM order_items oi")]
            )
            reply = log_client.post("/v1/sql/generate", json=BODY, headers=AUTH)
    finally:
        get_settings.cache_clear()

    assert reply.status_code == 200
    assert reply.json()["sql"] == "SELECT oi.order_date FROM order_items oi"
    assert reply.json()["guard_unknown"] == 1
    assert reply.json()["ast_retried"] is False


def test_default_retrieval_mode_is_full() -> None:
    from app.config import Settings

    cfg = Settings(ai_internal_token=AUTH["X-Internal-Token"], llm_mode="fake")
    assert cfg.retrieval_mode == "full"
    assert cfg.llm_thinking_on_retry is True
    assert cfg.llm_thinking_retry_budget == 256
    assert cfg.feedback_dedup_distance == 0.08


def test_previous_attempt_enables_retry_thinking_and_skips_ast_micro_retry(
    client: TestClient, script: Script
) -> None:
    # 1. Normal first attempt: no thinking escalation.
    fake = script(_answer("SELECT id FROM orders"))
    first = client.post("/v1/sql/generate", json=BODY, headers=AUTH)
    assert first.status_code == 200
    assert first.json()["retry_thinking"] is False
    assert fake.call_options == [{"json_mode": True, "thinking": None, "thinking_budget": None}]

    # 2. Caller retry with previous_attempt: escalates thinking with budget 256.
    fake_retry = script(_answer("SELECT id FROM orders"))
    retry_body = {
        **BODY,
        "previous_attempt": {
            "sql": "SELECT bad_col FROM orders",
            "error": 'PostgreSQL 42703: column "bad_col" does not exist',
        },
    }
    second = client.post("/v1/sql/generate", json=retry_body, headers=AUTH)
    assert second.status_code == 200
    assert second.json()["retry_thinking"] is True
    assert fake_retry.call_options == [
        {"json_mode": True, "thinking": "on", "thinking_budget": 256}
    ]

    # 3. Caller retry that still fails AST identifier check does NOT trigger inner AST micro-retry.
    fake_bounded = script(
        _answer("SELECT oi.order_date FROM order_items oi"),
        _answer("SELECT o.order_date FROM orders o"),
    )
    third = client.post("/v1/sql/generate", json=retry_body, headers=AUTH)
    assert third.status_code == 502
    assert third.json()["error"]["code"] == "INVALID_OUTPUT"
    assert len(fake_bounded.calls) == 1

