"""POST /v1/sql/generate: one test per response path in ERROR_STATUS."""

from __future__ import annotations

from fastapi.testclient import TestClient

from app.llm.base import LLMError

from conftest import AUTH, BODY, Script


def _answer(sql: str) -> str:
    return f'{{"can_answer": true, "sql": "{sql}", "explanation": "ok"}}'


def test_generates_sql(client: TestClient) -> None:
    reply = client.post("/v1/sql/generate", json=BODY, headers=AUTH)

    assert reply.status_code == 200
    body = reply.json()
    assert body["sql"] == "SELECT 1 AS ok"
    assert body["request_id"] == BODY["request_id"]
    assert body["model"] == {"provider": "fake", "name": "fake"}
    assert body["latency_ms"] >= 0
    assert set(body["context_refs"]) == {"glossary", "tables", "examples"}
    # RETRIEVAL_MODE=flat in the tests: every table is in scope, nothing is retrieved.
    assert body["context_refs"]["tables"] == ["customers", "order_items", "orders", "products"]
    assert body["context_refs"]["glossary"] == []


def test_rejects_question_outside_schema(client: TestClient, script: Script) -> None:
    script('{"can_answer": false, "reason": "SCHEMA_MISSING", "explanation": "Verilen şemada maaş bilgisi yok."}')

    reply = client.post("/v1/sql/generate", json=BODY, headers=AUTH)

    assert reply.status_code == 422
    body = reply.json()
    assert body["error"]["code"] == "NO_RELEVANT_SCHEMA"
    assert body["error"]["message"] == "Verilen şemada maaş bilgisi yok."
    assert body["request_id"] == BODY["request_id"]


def test_rejects_non_json_model_output(client: TestClient, script: Script) -> None:
    script("sorry, I cannot help with that")

    reply = client.post("/v1/sql/generate", json=BODY, headers=AUTH)

    assert reply.status_code == 502
    assert reply.json()["error"] == {
        "code": "INVALID_OUTPUT",
        "message": "output is not JSON",
    }


def test_rejects_write_statement(client: TestClient, script: Script) -> None:
    script(_answer("DROP TABLE orders"))

    reply = client.post("/v1/sql/generate", json=BODY, headers=AUTH)

    assert reply.status_code == 502
    assert "single SELECT or WITH" in reply.json()["error"]["message"]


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


def test_a_hallucinated_column_still_returns_200_in_log_mode(client: TestClient, script: Script) -> None:
    script(_answer("SELECT oi.order_date FROM order_items oi"))

    reply = client.post("/v1/sql/generate", json=BODY, headers=AUTH)

    assert reply.status_code == 200
    assert reply.json()["sql"] == "SELECT oi.order_date FROM order_items oi"
