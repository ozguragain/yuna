"""Retrieval without a network: fake chroma, BM25+RRF, 2-hop BFS, breaker and drift."""

from __future__ import annotations

import time
from pathlib import Path
from typing import Any

import pytest

from app.api.errors import ApiError
from app.config import Settings
from app.rag import retriever
from app.rag.chroma import SPACE
from app.rag.embed import DIM, MODEL_NAME
from app.rag.glossary import Glossary, Term, load_glossary
from app.rag.retriever import MAX_TABLES, RetrievalError, retrieve, validate_index
from app.rag.schema import Column, Dump, ForeignKey, Source, Table, load_dump

FIXTURES = Path(__file__).with_name("fixtures")
REPO_ROOT = Path(__file__).resolve().parents[2]
ALL_TABLES = ["customers", "order_items", "orders", "products"]


@pytest.fixture(autouse=True)
def reset_breaker():
    retriever._reset_breaker()
    yield
    retriever._reset_breaker()


def settings(**overrides: Any) -> Settings:
    values: dict[str, Any] = {"ai_internal_token": "t" * 32, "llm_mode": "fake"}
    values.update(overrides)
    return Settings(**values)


def vector(texts: list[str]) -> list[list[float]]:
    return [[0.0] * DIM for _ in texts]


class FakeCollection:
    def __init__(
        self,
        hits: list[dict[str, Any]] | None = None,
        metadata: dict[str, Any] | None = None,
        *,
        fingerprint: str | None = None,
    ):
        self.hits = hits or []
        if metadata is None:
            meta: dict[str, Any] = {"embed_model": MODEL_NAME, "dim": DIM, "space": SPACE}
            if fingerprint is not None:
                meta["schema_fingerprint"] = fingerprint
            self.metadata = meta
        else:
            self.metadata = metadata
        self.calls: list[dict[str, Any]] = []

    def count(self) -> int:
        return len(self.hits)

    def query(self, *, query_embeddings, n_results, include, where=None):  # noqa: ANN001, ANN201
        self.calls.append({"n_results": n_results, "include": include, "where": where})
        hits = self.hits[:n_results]
        out: dict[str, Any] = {
            "ids": [[hit["id"] for hit in hits]],
            "distances": [[hit["distance"] for hit in hits]],
        }
        if "metadatas" in include:
            out["metadatas"] = [[hit["metadata"] for hit in hits]]
        if "documents" in include:
            out["documents"] = [[hit.get("document", "") for hit in hits]]
        return out


class FakeChroma:
    def __init__(self, stores: dict[str, Any]):
        self.stores = stores

    def get_or_create_collection(self, *, name, embedding_function=None, metadata=None):  # noqa: ANN001, ANN201
        if name not in self.stores:
            raise ConnectionError("chroma is down")
        return self.stores[name]


def ddl(table: str, distance: float) -> dict[str, Any]:
    return {"id": f"ddl:{table}", "metadata": {"kind": "ddl", "tables": table}, "distance": distance}


def term(name: str, tables: str, distance: float) -> dict[str, Any]:
    return {
        "id": f"glossary:{name}",
        "document": f"{name} — tanım",
        "metadata": {"kind": "glossary", "term": name, "tables": tables},
        "distance": distance,
    }


def example(number: int, distance: float) -> dict[str, Any]:
    return {
        "id": f"ex_{number:04d}",
        "document": f"Q: q{number}\nSQL:\nSELECT {number}",
        "metadata": {"kind": "example"},
        "distance": distance,
    }


def chroma(
    dump: Dump,
    *,
    ddl_hits: list[dict[str, Any]] | None = None,
    glossary_hits: list[dict[str, Any]] | None = None,
    example_hits: list[dict[str, Any]] | None = None,
    ddl_meta: dict[str, Any] | None = None,
) -> FakeChroma:
    return FakeChroma(
        {
            "ddl": FakeCollection(ddl_hits, ddl_meta, fingerprint=dump.fingerprint),
            "glossary": FakeCollection(glossary_hits),
            "examples": FakeCollection(example_hits),
        }
    )


@pytest.fixture
def dump():
    return load_dump(FIXTURES / "schema_dump.json")


@pytest.fixture
def glossary():
    return load_glossary(FIXTURES / "glossary.yaml")


def run(
    dump: Dump,
    *,
    question: str = "Haziran ayında en çok satan ürünler?",
    mode: str = "full",
    top_k_examples: int = 0,
    client: Any = None,
    glossary: Glossary | None = None,
    cfg: Settings | None = None,
    locale: str = "tr",
):
    return retrieve(
        question,
        mode=mode,
        top_k_examples=top_k_examples,
        dump=dump,
        settings=cfg or settings(),
        glossary=glossary,
        locale=locale,
        chroma_client=client or chroma(dump, ddl_hits=[ddl("orders", 0.2)]),
        embedder=vector,
    )


def test_flat_mode_returns_every_table_and_never_touches_chroma(dump, glossary):
    result = run(dump, mode="flat", client=FakeChroma({}), glossary=glossary)

    assert result.tables == ALL_TABLES
    assert result.glossary == []
    assert result.examples == []
    assert result.fallback is False


def test_canonical_full_returns_alphabetical_tables_and_local_glossary_without_chroma(dump, glossary):
    result = run(dump, mode="canonical_full", client=FakeChroma({}), glossary=glossary)

    assert result.tables == ALL_TABLES
    assert result.glossary == sorted(t.term for t in glossary.terms)
    assert result.examples == []
    assert result.fallback is False


def test_ddl_mode_closes_over_fk_parents_one_hop(dump):
    result = run(
        dump,
        question="xyz_no_lexical_hit",
        mode="ddl",
        client=chroma(dump, ddl_hits=[ddl("order_items", 0.31)]),
    )

    assert result.tables == ["order_items", "orders", "products"]
    assert result.glossary == []


def test_ddl_mode_skips_the_glossary_and_examples(dump):
    fake = chroma(
        dump,
        ddl_hits=[ddl("orders", 0.2)],
        glossary_hits=[term("aktif müşteri", "customers", 0.1)],
    )
    result = run(dump, question="xyz_no_lexical_hit", mode="ddl", top_k_examples=3, client=fake)

    assert fake.stores["glossary"].calls == []
    assert fake.stores["examples"].calls == []
    assert result.tables == ["orders", "customers"]


def test_glossary_mode_skips_the_examples_and_passes_where_filters(dump):
    fake = chroma(
        dump,
        ddl_hits=[ddl("orders", 0.2)],
        glossary_hits=[term("aktif müşteri", "customers", 0.1)],
        example_hits=[example(1, 0.2)],
    )
    result = run(dump, mode="ddl+glossary", top_k_examples=3, client=fake, locale="tr")

    assert fake.stores["examples"].calls == []
    assert result.examples == []
    assert fake.stores["ddl"].calls[0]["where"] == {"source": "postgres"}
    assert fake.stores["glossary"].calls[0]["where"] == {
        "$and": [{"source": "postgres"}, {"lang": "tr"}]
    }


def test_glossary_term_below_the_threshold_adds_its_tables(dump):
    result = run(
        dump,
        question="xyz_no_lexical_hit",
        mode="ddl+glossary",
        client=chroma(
            dump,
            ddl_hits=[ddl("orders", 0.2)],
            glossary_hits=[term("aktif müşteri", "products", 0.30)],
        ),
    )

    assert result.glossary == ["aktif müşteri"]
    assert "products" in result.tables


def test_glossary_term_above_the_threshold_is_dropped(dump):
    result = run(
        dump,
        question="xyz_no_lexical_hit",
        mode="ddl+glossary",
        client=chroma(
            dump,
            ddl_hits=[ddl("orders", 0.2)],
            glossary_hits=[term("alakasız terim", "products", 0.55)],
        ),
    )

    assert result.glossary == []
    assert result.tables == ["orders", "customers"]


def test_examples_above_max_distance_drop_to_zero_shot(dump):
    fake = chroma(
        dump,
        ddl_hits=[ddl("orders", 0.2)],
        example_hits=[example(1, 0.20), example(2, 0.65)],
    )
    result = run(
        dump,
        mode="full",
        top_k_examples=3,
        client=fake,
        cfg=settings(examples_max_distance=0.45),
    )

    assert result.examples == ["ex_0001"]
    assert len(result.example_docs) == 1
    assert fake.stores["examples"].calls[0]["where"] == {
        "$and": [
            {"source": "postgres"},
            {"lang": "tr"},
            {
                "$or": [
                    {"origin": "seed"},
                    {
                        "$and": [
                            {"origin": "feedback"},
                            {"schema_fingerprint": dump.fingerprint},
                        ]
                    },
                ]
            },
        ]
    }
    assert "metadatas" in fake.stores["examples"].calls[0]["include"]

    far_only = chroma(
        dump,
        ddl_hits=[ddl("orders", 0.2)],
        example_hits=[example(1, 0.70), example(2, 0.85)],
    )
    zero_shot = run(
        dump,
        mode="full",
        top_k_examples=3,
        client=far_only,
        cfg=settings(examples_max_distance=0.45),
    )
    assert zero_shot.examples == []
    assert zero_shot.example_docs == ()


def test_bm25_rrf_with_turkish_folding_lifts_lexically_matching_table_and_alias():
    full_dump = load_dump(REPO_ROOT / "data/schema_dump.json")
    full_glossary = load_glossary(REPO_ROOT / "data/glossary.yaml")
    # Dense search misses `shipments` completely, returning unrelated tables.
    fake = chroma(
        full_dump,
        ddl_hits=[
            ddl("orders", 0.30),
            ddl("customers", 0.35),
            ddl("payments", 0.40),
            ddl("categories", 0.45),
            ddl("employees", 0.50),
        ],
    )
    # ASCII Turkish query using glossary alias "kargo" / "gonderim"
    result = retrieve(
        "gecen ay en cok hangi kargo firmasiyla gonderim yaptik?",
        mode="ddl+glossary",
        top_k_examples=0,
        dump=full_dump,
        settings=settings(),
        glossary=full_glossary,
        chroma_client=fake,
        embedder=vector,
    )
    assert "shipments" in result.tables


def test_two_hop_undirected_fk_bfs_adds_bridge_tables():
    full_dump = load_dump(REPO_ROOT / "data/schema_dump.json")

    # Bridge 1: orders <-> order_items <-> products (1 intermediate table)
    closed1 = retriever._close_over(full_dump, ["orders", "products"])
    assert "order_items" in closed1

    # Bridge 2: suppliers <-> purchases <-> products <-> inventory (2 intermediate tables)
    closed2 = retriever._close_over(full_dump, ["suppliers", "inventory"])
    assert "purchases" in closed2
    assert "products" in closed2

    # Bridge 3: shipments <-> orders <-> customers (undirected child -> parent -> parent)
    closed3 = retriever._close_over(full_dump, ["shipments", "customers"])
    assert "orders" in closed3


def test_dead_chroma_falls_back_to_canonical_full_with_local_glossary(dump, glossary):
    result = run(dump, mode="ddl+glossary", client=FakeChroma({}), glossary=glossary)

    assert result.fallback is True
    assert result.tables == ALL_TABLES
    assert result.glossary == sorted(t.term for t in glossary.terms)


def test_dead_chroma_returns_503_when_table_count_exceeds_max_flat_tables(dump, glossary):
    with pytest.raises(ApiError) as caught:
        run(
            dump,
            mode="ddl+glossary",
            client=FakeChroma({}),
            glossary=glossary,
            cfg=settings(max_flat_tables=2),
        )
    assert caught.value.code == "RETRIEVAL_UNAVAILABLE"


def test_consecutive_failure_circuit_breaker_opens_after_three_failures(monkeypatch):
    calls = 0

    def failing() -> str:
        nonlocal calls
        calls += 1
        raise ConnectionError("chroma unreachable")

    # 1st and 2nd failures do NOT open the breaker; 3rd opens it.
    for expected_calls in (1, 2, 3):
        with pytest.raises(ConnectionError):
            retriever._bounded(failing)
        assert calls == expected_calls

    # 4th call fails fast without invoking the worker because breaker is open.
    with pytest.raises(retriever.RetrievalUnavailable, match="circuit breaker"):
        retriever._bounded(failing)
    assert calls == 3

    # A timeout also counts; resetting via success clears failure streak.
    retriever._reset_breaker()
    monkeypatch.setattr(retriever, "RETRIEVAL_TIMEOUT_S", 0.05)

    def slow() -> str:
        time.sleep(0.2)
        return "late"

    with pytest.raises(retriever.RetrievalUnavailable, match="timeout"):
        retriever._bounded(slow)
    assert retriever._consecutive_failures == 1
    assert retriever._bounded(lambda: "ok") == "ok"
    assert retriever._consecutive_failures == 0


def test_schema_fingerprint_drift_fails_validate_index_and_retrieve(dump):
    stale = chroma(
        dump,
        ddl_hits=[ddl("orders", 0.2)],
        glossary_hits=[term("aktif müşteri", "customers", 0.2)],
        example_hits=[example(1, 0.2)],
        ddl_meta={
            "embed_model": MODEL_NAME,
            "dim": DIM,
            "space": SPACE,
            "schema_fingerprint": "sha256:stale",
        },
    )
    with pytest.raises(RetrievalError, match="schema_fingerprint"):
        validate_index(dump, settings(), chroma_client=stale)
    with pytest.raises(RetrievalError, match="schema_fingerprint"):
        run(dump, mode="ddl", client=stale)


def test_an_empty_ddl_collection_is_an_error_not_a_fallback(dump):
    with pytest.raises(RetrievalError, match="make ingest"):
        run(dump, mode="full", client=chroma(dump))


def test_empty_examples_allowed_at_validate_and_zero_shot_in_full_mode(dump, glossary):
    from app.rag.prompt import build_messages

    empty_examples = chroma(
        dump,
        ddl_hits=[ddl("orders", 0.2)],
        glossary_hits=[term("aktif müşteri", "customers", 0.2)],
        example_hits=[],
    )
    # Boot validation must succeed when only `examples` is empty.
    validate_index(dump, settings(retrieval_mode="full"), chroma_client=empty_examples)

    result = run(dump, mode="full", top_k_examples=3, client=empty_examples, glossary=glossary)
    assert result.fallback is False
    assert result.examples == []
    assert result.example_docs == ()

    messages = build_messages(
        dump=dump,
        retrieved=result,
        glossary=glossary,
        question="Toplam sipariş?",
        locale="tr",
        previous_attempt=None,
    )
    assert "Examples:" not in messages[0]["content"]


def test_feedback_examples_filtered_by_schema_fingerprint_and_tables(dump):
    # FakeCollection ignores `where`, exercising Python `_example_hits` fail-closed defense.
    fake = chroma(
        dump,
        ddl_hits=[ddl("orders", 0.2)],
        example_hits=[
            {
                "id": "ex_0001",
                "distance": 0.15,
                "document": "Q: seed ok\nSQL:\nSELECT id FROM orders",
                "metadata": {"origin": "seed", "tables": "orders"},
            },
            {
                "id": "ex_0002",
                "distance": 0.10,
                "document": "Q: seed missing table\nSQL:\nSELECT id FROM dropped_table",
                "metadata": {"origin": "seed", "tables": "orders,dropped_table"},
            },
            {
                "id": "ex_fb_stale",
                "distance": 0.05,
                "document": "Q: stale fb\nSQL:\nSELECT id FROM orders",
                "metadata": {
                    "origin": "feedback",
                    "schema_fingerprint": "sha256:stale",
                    "tables": "orders",
                },
            },
            {
                "id": "ex_fb_fresh",
                "distance": 0.20,
                "document": "Q: fresh fb\nSQL:\nSELECT id FROM orders",
                "metadata": {
                    "origin": "feedback",
                    "schema_fingerprint": dump.fingerprint,
                    "tables": "orders",
                },
            },
        ],
    )
    result = run(
        dump,
        mode="full",
        top_k_examples=5,
        client=fake,
        cfg=settings(examples_max_distance=0.45),
    )
    assert result.examples == ["ex_0001", "ex_fb_fresh"]


def test_a_foreign_embedding_model_is_an_error(dump):
    client = chroma(
        dump,
        ddl_hits=[ddl("orders", 0.2)],
        ddl_meta={
            "embed_model": "all-MiniLM-L6-v2",
            "dim": 384,
            "space": SPACE,
            "schema_fingerprint": dump.fingerprint,
        },
    )
    with pytest.raises(RetrievalError, match="all-MiniLM-L6-v2"):
        run(dump, mode="full", client=client)


def test_an_l2_collection_is_an_error(dump):
    client = chroma(
        dump,
        ddl_hits=[ddl("orders", 0.2)],
        ddl_meta={
            "embed_model": MODEL_NAME,
            "dim": DIM,
            "space": "l2",
            "schema_fingerprint": dump.fingerprint,
        },
    )
    with pytest.raises(RetrievalError, match="space"):
        run(dump, mode="full", client=client)


def test_an_unknown_mode_is_a_programming_error(dump):
    with pytest.raises(ValueError, match="rag"):
        run(dump, mode="rag")


def test_the_table_cap_is_respected(dump):
    hits = [ddl(name, 0.1 * index) for index, name in enumerate(ALL_TABLES * 3)]
    result = run(dump, mode="ddl", client=chroma(dump, ddl_hits=hits))

    assert len(result.tables) == len(ALL_TABLES)
    assert len(result.tables) <= MAX_TABLES


def test_production_glossary_has_no_negative_traps_or_leakage():
    import re

    prod = load_glossary(REPO_ROOT / "data/glossary.yaml")
    schema_sql = (REPO_ROOT / "infra/postgres/01_schema.sql").read_text(encoding="utf-8")
    overlay = REPO_ROOT / "infra/postgres/05_holding_overlay.sql"
    if overlay.is_file():
        schema_sql += "\n" + overlay.read_text(encoding="utf-8")
    known_tables = {
        m.group(1).lower()
        for m in re.finditer(r"create\s+table\s+(?:if\s+not\s+exists\s+)?(\w+)\s*\(", schema_sql, re.I)
    }
    names = {t.term for t in prod.terms}
    assert "tedarikçi sözleşmesi" not in names
    assert "risk skoru" not in names
    assert "satışlar nasıl gidiyor" not in names
    for entry in prod.terms:
        assert "(2025)" not in entry.definition
        assert "bu soru cevaplanamaz" not in entry.definition.lower()
        assert entry.sql_hint == ""
        for table in entry.tables:
            assert table in known_tables, f"{entry.term!r} references unknown table {table!r}"


def test_auto_locale_queries_glossary_and_examples_without_lang_filter(dump):
    fake = chroma(
        dump,
        ddl_hits=[ddl("orders", 0.2)],
        glossary_hits=[term("aktif müşteri", "customers", 0.2)],
        example_hits=[example(1, 0.2)],
    )
    result = run(dump, mode="full", top_k_examples=2, client=fake, locale="auto")

    assert result.glossary == ["aktif müşteri"]
    assert result.examples == ["ex_0001"]
    assert fake.stores["glossary"].calls[0]["where"] == {"source": "postgres"}
    ex_where = fake.stores["examples"].calls[0]["where"]
    assert "$and" in ex_where
    assert {"lang": "auto"} not in ex_where["$and"]


def test_explicit_locale_falls_back_to_multilingual_search_when_lang_empty(dump):
    class _LangFilteredCollection(FakeCollection):
        def query(self, *, query_embeddings, n_results, include, where=None):  # noqa: ANN001
            # Simulate a TR-only collection: filtering for lang="en" returns 0 hits,
            # while the language-agnostic fallback returns the Turkish-indexed hit.
            if where and "$and" in where and {"lang": "en"} in where["$and"]:
                self.calls.append({"n_results": n_results, "include": include, "where": where})
                return {"ids": [[]], "distances": [[]], "metadatas": [[]], "documents": [[]]}
            return super().query(
                query_embeddings=query_embeddings,
                n_results=n_results,
                include=include,
                where=where,
            )

    fake = FakeChroma(
        {
            "ddl": FakeCollection([ddl("orders", 0.2)], fingerprint=dump.fingerprint),
            "glossary": _LangFilteredCollection([term("aktif müşteri", "customers", 0.22)]),
            "examples": _LangFilteredCollection([example(1, 0.25)]),
        }
    )
    result = run(dump, mode="full", top_k_examples=2, client=fake, locale="en")

    assert result.glossary == ["aktif müşteri"]
    assert result.examples == ["ex_0001"]
    # First tried lang="en", then fell back to multilingual query without lang filter.
    assert len(fake.stores["glossary"].calls) == 2
    assert fake.stores["glossary"].calls[1]["where"] == {"source": "postgres"}
    assert len(fake.stores["examples"].calls) == 2
