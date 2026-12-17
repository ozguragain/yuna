"""GET /v1/schema: read-only catalog and fingerprint metadata."""

from __future__ import annotations

from pathlib import Path

from fastapi.testclient import TestClient

from app.rag.glossary import load_glossary
from app.rag.schema import load_dump
from tests.conftest import AUTH

FIXTURES = Path(__file__).with_name("fixtures")
DUMP = load_dump(FIXTURES / "schema_dump.json")
GLOSSARY = load_glossary(FIXTURES / "glossary.yaml")


def test_schema_requires_internal_token(client: TestClient) -> None:
    assert client.get("/v1/schema").status_code == 401
    assert client.get("/v1/schema", headers={"X-Internal-Token": "wrong"}).status_code == 401


def test_schema_returns_loaded_dump_and_glossary_metadata(client: TestClient) -> None:
    reply = client.get("/v1/schema", headers=AUTH)

    assert reply.status_code == 200
    body = reply.json()
    assert body["version"] == DUMP.version
    assert body["generated_at"] == DUMP.generated_at
    assert body["fingerprint"] == DUMP.fingerprint
    assert body["retrieval_mode"] == "flat"
    assert body["table_count"] == len(DUMP.tables)
    assert body["column_count"] == sum(len(t.columns) for t in DUMP.tables)
    assert body["glossary_terms_count"] == len(GLOSSARY)
    assert body["source"] == {
        "database": DUMP.source.database,
        "schema_name": DUMP.source.schema_name,
        "tool": DUMP.source.tool,
    }

    by_name = {t["name"]: t for t in body["tables"]}
    assert set(by_name) == {t.name for t in DUMP.tables}

    # Sensitive base columns excluded by 03_ai_views.sql must never appear.
    employees = by_name.get("employees")
    if employees is not None:
        emp_cols = {c["name"] for c in employees["columns"]}
        assert "salary" not in emp_cols
        assert "national_id" not in emp_cols

    # Foreign key metadata is preserved for read-only catalog inspection.
    orders = by_name["orders"]
    customer_fk = next(c["fk"] for c in orders["columns"] if c["name"] == "customer_id")
    assert customer_fk == {"table": "customers", "column": "id"}


def test_schema_is_strictly_read_only(client: TestClient) -> None:
    assert client.post("/v1/schema", headers=AUTH).status_code == 405
    assert client.delete("/v1/schema", headers=AUTH).status_code == 405
