"""Retrieval without a network: a fake chroma and a fake embedder."""

from __future__ import annotations

from pathlib import Path
from typing import Any

import pytest

from app.config import Settings
from app.rag import retriever
from app.rag.chroma import SPACE
from app.rag.embed import DIM, MODEL_NAME
from app.rag.retriever import MAX_TABLES, RetrievalError, retrieve
from app.rag.schema import load_dump

FIXTURES = Path(__file__).with_name("fixtures")
ALL_TABLES = ["customers", "order_items", "orders", "products"]


def settings(**overrides: Any) -> Settings:
    values: dict[str, Any] = {"ai_internal_token": "t" * 32, "llm_mode": "fake"}
    values.update(overrides)
    return Settings(**values)


def vector(texts: list[str]) -> list[list[float]]:
    return [[0.0] * DIM for _ in texts]


class FakeCollection:
    def __init__(self, hits: list[dict[str, Any]] | None = None, metadata: dict[str, Any] | None = None):
        self.hits = hits or []
        self.metadata = (
            {"embed_model": MODEL_NAME, "dim": DIM, "space": SPACE}
            if metadata is None
            else metadata
        )
        self.calls: list[dict[str, Any]] = []

    def query(self, *, query_embeddings, n_results, include):  # noqa: ANN001, ANN201
        self.calls.append({"n_results": n_results, "include": include})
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
        "metadata": {"kind": "glossary", "tables": tables},
        "distance": distance,
    }


def example(number: int, distance: float) -> dict[str, Any]:
    return {"id": f"ex_{number:04d}", "metadata": {"kind": "example"}, "distance": distance}


def chroma(
    *,
    ddl_hits: list[dict[str, Any]] | None = None,
    glossary_hits: list[dict[str, Any]] | None = None,
    example_hits: list[dict[str, Any]] | None = None,
    ddl_meta: dict[str, Any] | None = None,
) -> FakeChroma:
    return FakeChroma(
        {
            "ddl": FakeCollection(ddl_hits, ddl_meta),
            "glossary": FakeCollection(glossary_hits),
            "examples": FakeCollection(example_hits),
        }
    )


@pytest.fixture
def dump():
    return load_dump(FIXTURES / "schema_dump.json")


def run(dump, *, mode="full", top_k_examples=0, client=None):  # noqa: ANN001, ANN201
    return retrieve(
        "Haziran ayında en çok satan ürünler?",
        mode=mode,
        top_k_examples=top_k_examples,
        dump=dump,
        settings=settings(),
        chroma_client=client or chroma(ddl_hits=[ddl("orders", 0.2)]),
        embedder=vector,
    )


def test_flat_mode_returns_every_table_and_never_touches_chroma(dump):
    result = run(dump, mode="flat", client=FakeChroma({}))

    assert result.tables == ALL_TABLES
    assert result.glossary == []
    assert result.examples == []
    assert result.fallback is False


def test_ddl_mode_closes_over_fk_parents_one_hop(dump):
    result = run(dump, mode="ddl", client=chroma(ddl_hits=[ddl("order_items", 0.31)]))

    assert result.tables == ["order_items", "orders", "products"]
    assert result.glossary == []


def test_ddl_mode_skips_the_glossary_and_examples(dump):
    fake = chroma(ddl_hits=[ddl("orders", 0.2)], glossary_hits=[term("aktif müşteri", "customers", 0.1)])
    result = run(dump, mode="ddl", top_k_examples=3, client=fake)

    assert fake.stores["glossary"].calls == []
    assert fake.stores["examples"].calls == []
    assert result.tables == ["orders", "customers"]


def test_glossary_mode_skips_the_examples(dump):
    # ddl+glossary and full must differ: gating examples on "has a glossary" made the
    # two arms byte-identical, and the ablation measured the same prompt twice.
    fake = chroma(
        ddl_hits=[ddl("orders", 0.2)],
        glossary_hits=[term("aktif müşteri", "customers", 0.1)],
        example_hits=[example(1, 0.2)],
    )
    result = run(dump, mode="ddl+glossary", top_k_examples=3, client=fake)

    assert fake.stores["examples"].calls == []
    assert result.examples == []


def test_glossary_term_below_the_threshold_adds_its_tables(dump):
    result = run(
        dump,
        mode="ddl+glossary",
        client=chroma(
            ddl_hits=[ddl("orders", 0.2)],
            glossary_hits=[term("aktif müşteri", "products", 0.30)],
        ),
    )

    assert result.glossary == ["aktif müşteri"]
    assert "products" in result.tables


def test_glossary_term_above_the_threshold_is_dropped(dump):
    result = run(
        dump,
        mode="ddl+glossary",
        client=chroma(
            ddl_hits=[ddl("orders", 0.2)],
            glossary_hits=[term("tedarikçi sözleşmesi", "products", 0.55)],
        ),
    )

    assert result.glossary == []
    assert result.tables == ["orders", "customers"]


def test_glossary_tables_outside_the_dump_are_ignored(dump):
    result = run(
        dump,
        mode="full",
        client=chroma(
            ddl_hits=[ddl("orders", 0.2)],
            glossary_hits=[term("teslim edilen sipariş", "shipments,orders", 0.2)],
        ),
    )

    assert result.tables == ["orders", "customers"]


def test_examples_are_clamped_to_the_available_seeds(dump):
    fake = chroma(
        ddl_hits=[ddl("orders", 0.2)],
        example_hits=[example(1, 0.1), example(2, 0.2)],
    )
    result = run(dump, mode="full", top_k_examples=99, client=fake)

    assert fake.stores["examples"].calls[0]["n_results"] == retriever.EXAMPLES_MAX
    assert result.examples == ["ex_0001", "ex_0002"]


def test_zero_examples_means_no_examples_query(dump):
    fake = chroma(ddl_hits=[ddl("orders", 0.2)])
    result = run(dump, mode="full", top_k_examples=0, client=fake)

    assert fake.stores["examples"].calls == []
    assert result.examples == []


def test_a_dead_chroma_falls_back_to_the_flat_schema(dump):
    result = run(dump, mode="full", client=FakeChroma({}))

    assert result.fallback is True
    assert result.tables == ALL_TABLES
    assert result.glossary == []


def test_an_empty_ddl_collection_is_an_error_not_a_fallback(dump):
    with pytest.raises(RetrievalError, match="make ingest"):
        run(dump, mode="full", client=chroma())


def test_a_foreign_embedding_model_is_an_error(dump):
    client = chroma(
        ddl_hits=[ddl("orders", 0.2)],
        ddl_meta={"embed_model": "all-MiniLM-L6-v2", "dim": 384, "space": SPACE},
    )
    with pytest.raises(RetrievalError, match="all-MiniLM-L6-v2"):
        run(dump, mode="full", client=client)


def test_an_l2_collection_is_an_error(dump):
    client = chroma(
        ddl_hits=[ddl("orders", 0.2)],
        ddl_meta={"embed_model": MODEL_NAME, "dim": DIM, "space": "l2"},
    )
    with pytest.raises(RetrievalError, match="space"):
        run(dump, mode="full", client=client)


def test_an_unknown_mode_is_a_programming_error(dump):
    with pytest.raises(ValueError, match="rag"):
        run(dump, mode="rag")


def test_the_table_cap_is_respected(dump):
    hits = [ddl(name, 0.1 * index) for index, name in enumerate(ALL_TABLES * 3)]
    result = run(dump, mode="ddl", client=chroma(ddl_hits=hits))

    assert len(result.tables) == len(ALL_TABLES)
    assert len(result.tables) <= MAX_TABLES
