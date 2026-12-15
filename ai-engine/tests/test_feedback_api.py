"""POST /v1/feedback gates, Option A dedupe, schema hygiene, and seed-only ingest pruning."""

from __future__ import annotations

import hashlib
import math
import re
import sys
from pathlib import Path
from typing import Any

import chromadb
import pytest
from fastapi.testclient import TestClient

from app.main import app
from app.rag import retriever
from app.rag.chroma import SPACE, collection
from app.rag.embed import DIM, MODEL_NAME
from tests.conftest import AUTH, FIXTURES

SCRIPTS_DIR = Path(__file__).resolve().parents[1] / "scripts"
if str(SCRIPTS_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPTS_DIR))

import load_examples  # noqa: E402


@pytest.fixture(autouse=True)
def reset_breaker():
    retriever._reset_breaker()
    yield
    retriever._reset_breaker()


def _unit_vec(index: int) -> list[float]:
    vec = [0.0] * DIM
    vec[index % DIM] = 1.0
    return vec


def _embed_by_key(mapping: dict[str, list[float]]):
    def _embed(texts: list[str]) -> list[list[float]]:
        out: list[list[float]] = []
        for text in texts:
            if text in mapping:
                out.append(mapping[text])
            else:
                digest = hashlib.sha256(text.encode("utf-8")).digest()
                raw = [((digest[i % len(digest)] / 255.0) - 0.5) for i in range(DIM)]
                norm = math.sqrt(sum(v * v for v in raw)) or 1.0
                out.append([v / norm for v in raw])
        return out

    return _embed


@pytest.fixture
def chroma_client():
    c = chromadb.EphemeralClient()
    for name in ("ddl", "glossary", "examples"):
        try:
            c.delete_collection(name)
        except Exception:  # noqa: BLE001
            pass
    yield c
    for name in ("ddl", "glossary", "examples"):
        try:
            c.delete_collection(name)
        except Exception:  # noqa: BLE001
            pass


def _feedback_payload(**overrides: Any) -> dict[str, Any]:
    base: dict[str, Any] = {
        "request_id": "req_fb0001",
        "question": "2025 Haziran en çok satan 5 ürün?",
        "sql": (
            "SELECT p.name, SUM(oi.quantity) AS adet "
            "FROM ai.orders o "
            "JOIN order_items oi ON oi.order_id = o.id "
            "JOIN products p ON p.id = oi.product_id "
            "GROUP BY p.name ORDER BY adet DESC LIMIT 5"
        ),
        "verdict": "approved",
        "locale": "tr",
        "execution": {"success": True, "row_count": 5, "duration_ms": 42},
    }
    base.update(overrides)
    return base


def test_feedback_requires_internal_token(client: TestClient):
    res = client.post("/v1/feedback", json=_feedback_payload())
    assert res.status_code == 401
    assert res.json()["error"]["code"] == "UNAUTHORIZED"


def test_feedback_stores_approved_query_with_canonical_tables_and_fingerprint(
    client: TestClient, chroma_client
):
    app.state.chroma_client = chroma_client
    app.state.embedder = _embed_by_key({})

    res = client.post("/v1/feedback", headers=AUTH, json=_feedback_payload())
    assert res.status_code == 200
    body = res.json()
    assert body["stored"] is True
    assert re.match(r"^ex_fb[0-9a-f]{12}$", body["example_id"])

    col = collection(chroma_client, "examples")
    stored = col.get(ids=[body["example_id"]], include=["documents", "metadatas"])
    assert len(stored["ids"]) == 1
    meta = stored["metadatas"][0]
    assert meta["origin"] == "feedback"
    assert meta["lang"] == "tr"
    assert meta["source"] == "postgres"
    assert meta["tool"] == "postgres.query"
    assert meta["question"] == "2025 Haziran en çok satan 5 ürün?"
    assert meta["request_id"] == "req_fb0001"
    assert meta["created_at"]
    # `ai.` prefix stripped and canonical sorted table names stored.
    assert meta["tables"] == "order_items,orders,products"
    assert meta["schema_fingerprint"] == app.state.dump.fingerprint
    assert meta["embed_model"] == MODEL_NAME
    assert meta["dim"] == str(DIM)
    assert meta["space"] == SPACE
    assert stored["documents"][0].startswith("Q: 2025 Haziran en çok satan 5 ürün?\nSQL:\n")


@pytest.mark.parametrize(
    ("name", "overrides"),
    [
        ("rejected", {"verdict": "rejected", "execution": None}),
        ("rejected_bad_sql_still_200", {"verdict": "rejected", "sql": "DELETE FROM orders", "execution": None}),
        ("missing_execution", {"execution": None}),
        ("failed_execution", {"execution": {"success": False, "row_count": 0, "duration_ms": 10}}),
        ("zero_rows", {"execution": {"success": True, "row_count": 0, "duration_ms": 15}}),
        ("pii_redacted_email_in_q", {"question": "[REDACTED_EMAIL] müşterisinin siparişleri?"}),
        ("pii_redacted_tckn_in_q", {"question": "[REDACTED_TCKN] kimlikli müşteri?"}),
        ("pii_short_iban_in_q", {"question": "[IBAN_1] hesabının ödemeleri?"}),
        ("pii_placeholder_in_sql", {"sql": "SELECT id FROM orders WHERE status = '[REDACTED_PHONE]'"}),
    ],
)
def test_feedback_skips_non_indexable_verdicts_and_pii(
    client: TestClient, chroma_client, name: str, overrides: dict[str, Any]
):
    app.state.chroma_client = chroma_client
    app.state.embedder = _embed_by_key({})

    res = client.post("/v1/feedback", headers=AUTH, json=_feedback_payload(**overrides))
    assert res.status_code == 200, name
    assert res.json() == {"stored": False, "example_id": None}
    assert collection(chroma_client, "examples").count() == 0


@pytest.mark.parametrize(
    "bad_sql",
    [
        "DELETE FROM orders",
        "SELECT id FROM public.orders",
        "SELECT salary FROM customers",
        "SELECT id FROM orders WHERE order_date >= NOW()",
    ],
)
def test_feedback_rejects_poisoned_or_invalid_sql(client: TestClient, chroma_client, bad_sql: str):
    app.state.chroma_client = chroma_client
    app.state.embedder = _embed_by_key({})

    res = client.post("/v1/feedback", headers=AUTH, json=_feedback_payload(sql=bad_sql))
    assert res.status_code == 422
    assert res.json()["error"]["code"] == "INVALID_REQUEST"
    assert collection(chroma_client, "examples").count() == 0


def test_feedback_dedupe_updates_stale_feedback_and_never_overwrites_seed(
    client: TestClient, chroma_client
):
    q_seed = "2025 yılında toplam sipariş sayısı?"
    q_seed_near = "2025 yılındaki toplam sipariş adedi nedir?"
    q_fb_old = "Müşteri bazında sipariş tutarı?"
    q_fb_new = "Her müşterinin toplam sipariş tutarı?"

    # Identical unit vectors produce cosine distance 0.0 (<= 0.08 dedupe threshold).
    app.state.chroma_client = chroma_client
    app.state.embedder = _embed_by_key(
        {
            q_seed: _unit_vec(0),
            q_seed_near: _unit_vec(0),
            q_fb_old: _unit_vec(1),
            q_fb_new: _unit_vec(1),
        }
    )

    col = collection(chroma_client, "examples")
    col.upsert(
        ids=["ex_0001", "ex_fb000000000001"],
        documents=[
            f"Q: {q_seed}\nSQL:\nSELECT COUNT(*) FROM orders",
            f"Q: {q_fb_old}\nSQL:\nSELECT customer_id, SUM(total_amount) FROM orders GROUP BY customer_id",
        ],
        metadatas=[
            {
                "source": "postgres",
                "tool": "postgres.query",
                "kind": "example",
                "origin": "seed",
                "lang": "tr",
                "tables": "orders",
                "sql": "SELECT COUNT(*) FROM orders",
            },
            {
                "source": "postgres",
                "tool": "postgres.query",
                "kind": "example",
                "origin": "feedback",
                "lang": "tr",
                "tables": "orders",
                "schema_fingerprint": "old_fp_0000",
                "sql": "SELECT customer_id, SUM(total_amount) FROM orders GROUP BY customer_id",
            },
        ],
        embeddings=[_unit_vec(0), _unit_vec(1)],
    )

    # 1. Near-duplicate of a seed example must NOT overwrite seed or add a duplicate.
    res_seed = client.post(
        "/v1/feedback",
        headers=AUTH,
        json=_feedback_payload(question=q_seed_near, sql="SELECT COUNT(*) AS n FROM orders"),
    )
    assert res_seed.status_code == 200
    assert res_seed.json() == {"stored": False, "example_id": None}
    assert col.count() == 2
    assert col.get(ids=["ex_0001"], include=["metadatas"])["metadatas"][0]["origin"] == "seed"

    # 2. Near-duplicate of an existing (even stale-fingerprint) feedback refreshes it in place (Option A).
    new_sql = "SELECT c.full_name, SUM(o.total_amount) AS toplam FROM customers c JOIN orders o ON o.customer_id = c.id GROUP BY c.full_name"
    res_fb = client.post(
        "/v1/feedback",
        headers=AUTH,
        json=_feedback_payload(question=q_fb_new, sql=new_sql),
    )
    assert res_fb.status_code == 200
    assert res_fb.json() == {"stored": True, "example_id": "ex_fb000000000001"}
    assert col.count() == 2
    updated = col.get(ids=["ex_fb000000000001"], include=["metadatas"])["metadatas"][0]
    assert updated["schema_fingerprint"] == app.state.dump.fingerprint
    assert updated["tables"] == "customers,orders"
    assert updated["sql"] == new_sql


def test_feedback_returns_stored_false_when_chroma_is_unavailable(client: TestClient):
    class BrokenChroma:
        def get_or_create_collection(self, **kwargs):  # noqa: ANN003, ANN201
            raise ConnectionError("chroma down")

    app.state.chroma_client = BrokenChroma()
    app.state.embedder = _embed_by_key({})

    res = client.post("/v1/feedback", headers=AUTH, json=_feedback_payload())
    assert res.status_code == 200
    assert res.json() == {"stored": False, "example_id": None}


def test_load_examples_prunes_only_seed_and_preserves_feedback(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, chroma_client
):
    col = collection(chroma_client, "examples")
    # Pre-populate a stale seed doc (ex_0099) and a live feedback doc (ex_fb1234567890ab).
    col.upsert(
        ids=["ex_0099", "ex_fb1234567890ab"],
        documents=["stale seed", "live feedback"],
        metadatas=[
            {"source": "postgres", "origin": "seed", "lang": "tr"},
            {
                "source": "postgres",
                "origin": "feedback",
                "lang": "tr",
                "schema_fingerprint": "fp1",
                "tables": "orders",
            },
        ],
        embeddings=[_unit_vec(2), _unit_vec(3)],
    )

    seed_yaml = tmp_path / "seed_examples.yaml"
    seed_yaml.write_text(
        "examples:\n"
        "  - question: Toplam sipariş sayısı?\n"
        "    lang: tr\n"
        "    sql: SELECT COUNT(*) FROM ai.orders\n",
        encoding="utf-8",
    )

    monkeypatch.setenv("AI_INTERNAL_TOKEN", "t" * 32)
    monkeypatch.setenv("LLM_MODE", "fake")
    monkeypatch.setattr(load_examples, "shared_client", lambda _s: chroma_client)
    monkeypatch.setattr(load_examples, "embed", _embed_by_key({}))
    load_examples.get_settings.cache_clear()
    try:
        rc = load_examples.main(
            ["--examples", str(seed_yaml), "--dump", str(FIXTURES / "schema_dump.json")]
        )
    finally:
        load_examples.get_settings.cache_clear()

    assert rc == 0
    rows = col.get(include=["metadatas"])
    by_id = dict(zip(rows["ids"], rows["metadatas"]))
    assert set(by_id) == {"ex_0001", "ex_fb1234567890ab"}
    assert by_id["ex_0001"]["origin"] == "seed"
    assert by_id["ex_0001"]["tables"] == "orders"
    assert by_id["ex_fb1234567890ab"]["origin"] == "feedback"


def test_feedback_to_generate_learning_loop_and_fingerprint_isolation(
    monkeypatch: pytest.MonkeyPatch, chroma_client
):
    from app.config import get_settings
    from app.llm.fake import FakeClient

    q_approved = "En yüksek harcama yapan müşteriler hangileri?"
    q_paraphrase = "En çok harcama yapan müşteri listesi?"
    approved_sql = (
        "SELECT c.full_name, SUM(o.total_amount) AS toplam "
        "FROM customers c JOIN orders o ON o.customer_id = c.id "
        "GROUP BY c.full_name ORDER BY toplam DESC"
    )

    monkeypatch.setenv("LLM_MODE", "fake")
    monkeypatch.setenv("AI_INTERNAL_TOKEN", AUTH["X-Internal-Token"])
    monkeypatch.setenv("DUMP_PATH", str(FIXTURES / "schema_dump.json"))
    monkeypatch.setenv("GLOSSARY_PATH", str(FIXTURES / "glossary.yaml"))
    monkeypatch.setenv("RETRIEVAL_MODE", "full")
    monkeypatch.setattr("app.main.warmup_embedder", lambda: None)
    monkeypatch.setattr("app.main.validate_index", lambda _dump, _settings: None)
    get_settings.cache_clear()

    # Seed ddl and glossary in ephemeral Chroma so full-mode retrieve succeeds.
    ddl_col = collection(chroma_client, "ddl")
    gloss_col = collection(chroma_client, "glossary")
    collection(chroma_client, "examples")

    try:
        with TestClient(app) as full_client:
            dump = app.state.dump
            ddl_col.modify(
                metadata={
                    "space": SPACE,
                    "embed_model": MODEL_NAME,
                    "dim": DIM,
                    "schema_fingerprint": dump.fingerprint,
                }
            )
            ddl_col.upsert(
                ids=["ddl:orders", "ddl:customers"],
                documents=["orders", "customers"],
                metadatas=[
                    {"source": "postgres", "kind": "ddl", "tables": "orders"},
                    {"source": "postgres", "kind": "ddl", "tables": "customers"},
                ],
                embeddings=[_unit_vec(0), _unit_vec(0)],
            )
            gloss_col.upsert(
                ids=["glossary:1"],
                documents=["aktif müşteri — sipariş veren müşteri"],
                metadatas=[
                    {
                        "source": "postgres",
                        "kind": "glossary",
                        "lang": "tr",
                        "term": "aktif müşteri",
                        "tables": "customers,orders",
                    }
                ],
                embeddings=[_unit_vec(4)],
            )

            app.state.chroma_client = chroma_client
            app.state.embedder = _embed_by_key(
                {q_approved: _unit_vec(0), q_paraphrase: _unit_vec(0)}
            )
            fake_llm = FakeClient(
                get_settings(),
                script=[
                    f'{{"can_answer": true, "sql": "{approved_sql}", "explanation": "ok"}}',
                    f'{{"can_answer": true, "sql": "{approved_sql}", "explanation": "ok"}}',
                ],
            )
            app.state.llm = fake_llm

            # 1. Store approved query via POST /v1/feedback.
            fb_res = full_client.post(
                "/v1/feedback",
                headers=AUTH,
                json=_feedback_payload(question=q_approved, sql=approved_sql),
            )
            assert fb_res.status_code == 200
            example_id = fb_res.json()["example_id"]
            assert fb_res.json()["stored"] is True

            # 2. Ask paraphrase question -> approved example appears in context_refs and prompt.
            gen_res = full_client.post(
                "/v1/sql/generate",
                headers=AUTH,
                json={"request_id": "req_loop01", "question": q_paraphrase},
            )
            assert gen_res.status_code == 200
            gen_body = gen_res.json()
            assert example_id in gen_body["context_refs"]["examples"]
            assert "Examples:" in fake_llm.calls[0][0]["content"]
            assert q_approved in fake_llm.calls[0][0]["content"]

            # 3. Simulate schema evolution: stale-fingerprint feedback must NOT leak.
            ex_col = collection(chroma_client, "examples")
            stale_meta = dict(ex_col.get(ids=[example_id], include=["metadatas"])["metadatas"][0])
            stale_meta["schema_fingerprint"] = "sha256:old_schema"
            ex_col.update(ids=[example_id], metadatas=[stale_meta])

            gen_res2 = full_client.post(
                "/v1/sql/generate",
                headers=AUTH,
                json={"request_id": "req_loop02", "question": q_paraphrase},
            )
            assert gen_res2.status_code == 200
            assert gen_res2.json()["context_refs"]["examples"] == []
            assert "Examples:" not in fake_llm.calls[1][0]["content"]
    finally:
        get_settings.cache_clear()


def test_list_and_delete_feedback_endpoints(client: TestClient, chroma_client):
    app.state.chroma_client = chroma_client
    app.state.embedder = _embed_by_key({})

    # Auth required on both GET and DELETE.
    assert client.get("/v1/feedback").status_code == 401
    assert client.delete("/v1/feedback/ex_fb000000000001").status_code == 401

    col = collection(chroma_client, "examples")
    col.upsert(
        ids=["ex_0002", "ex_0001"],
        documents=[
            "Q: Aktif müşteri sayısı?\nSQL:\nSELECT COUNT(*) FROM customers",
            "Q: Toplam sipariş?\nSQL:\nSELECT COUNT(*) FROM orders",
        ],
        metadatas=[
            {
                "source": "postgres",
                "origin": "seed",
                "lang": "tr",
                "tables": "customers",
                "sql": "SELECT COUNT(*) FROM customers",
            },
            {
                "source": "postgres",
                "origin": "seed",
                "lang": "tr",
                "tables": "orders",
                "sql": "SELECT COUNT(*) FROM orders",
            },
        ],
        embeddings=[_unit_vec(10), _unit_vec(11)],
    )

    # Create two feedback entries via POST /v1/feedback so created_at/request_id/question are set.
    r1 = client.post(
        "/v1/feedback",
        headers=AUTH,
        json=_feedback_payload(
            request_id="req_fb0101",
            question="2025 Haziran en çok satan 5 ürün?",
        ),
    )
    r2 = client.post(
        "/v1/feedback",
        headers=AUTH,
        json=_feedback_payload(
            request_id="req_fb0102",
            question="İstanbul müşterilerinin toplam siparişi?",
            sql="SELECT COUNT(*) FROM orders",
        ),
    )
    assert r1.status_code == 200 and r2.status_code == 200
    fb1_id = r1.json()["example_id"]
    fb2_id = r2.json()["example_id"]

    # GET origin=all: returns all 4 items, dated feedback items ordered by created_at then seed by id.
    all_res = client.get("/v1/feedback", headers=AUTH)
    assert all_res.status_code == 200
    all_body = all_res.json()
    assert all_body["total"] == 4
    assert [it["example_id"] for it in all_body["items"]] == [fb1_id, fb2_id, "ex_0001", "ex_0002"]

    fb1_item = all_body["items"][0]
    assert fb1_item["origin"] == "feedback"
    assert fb1_item["request_id"] == "req_fb0101"
    assert fb1_item["question"] == "2025 Haziran en çok satan 5 ürün?"
    assert fb1_item["tables"] == ["order_items", "orders", "products"]
    assert fb1_item["created_at"]

    seed1_item = all_body["items"][2]
    assert seed1_item["origin"] == "seed"
    assert seed1_item["question"] == "Toplam sipariş?"
    assert seed1_item["tables"] == ["orders"]

    # GET origin=seed & origin=feedback filters.
    seed_res = client.get("/v1/feedback?origin=seed", headers=AUTH)
    assert seed_res.status_code == 200
    assert [it["example_id"] for it in seed_res.json()["items"]] == ["ex_0001", "ex_0002"]

    fb_res = client.get("/v1/feedback?origin=feedback", headers=AUTH)
    assert fb_res.status_code == 200
    assert [it["example_id"] for it in fb_res.json()["items"]] == [fb1_id, fb2_id]

    # Invalid origin rejected with 422 INVALID_REQUEST.
    bad_origin = client.get("/v1/feedback?origin=bogus", headers=AUTH)
    assert bad_origin.status_code == 422
    assert bad_origin.json()["error"]["code"] == "INVALID_REQUEST"

    # DELETE seed example is forbidden (422 INVALID_REQUEST) and leaves seed intact.
    del_seed = client.delete("/v1/feedback/ex_0001", headers=AUTH)
    assert del_seed.status_code == 422
    assert del_seed.json()["error"]["code"] == "INVALID_REQUEST"
    assert len(col.get(ids=["ex_0001"])["ids"]) == 1

    # DELETE feedback example succeeds (200) and removes it.
    del_fb = client.delete(f"/v1/feedback/{fb1_id}", headers=AUTH)
    assert del_fb.status_code == 200
    assert del_fb.json() == {"deleted": True, "example_id": fb1_id}
    assert col.get(ids=[fb1_id])["ids"] == []

    # DELETE missing example returns 404 NOT_FOUND.
    del_missing = client.delete(f"/v1/feedback/{fb1_id}", headers=AUTH)
    assert del_missing.status_code == 404
    assert del_missing.json()["error"]["code"] == "NOT_FOUND"

