"""Retrieval: ddl top-k → FK closure → glossary (thresholded) → few-shot."""

from __future__ import annotations

import logging
import threading
import time
from collections.abc import Callable, Sequence
from concurrent.futures import ThreadPoolExecutor
from concurrent.futures import TimeoutError as FuturesTimeout
from dataclasses import dataclass, field
from typing import Any, TypeVar

from chromadb.api import ClientAPI

from app.config import Settings
from app.rag.chroma import COLLECTIONS, SPACE, client, collection
from app.rag.embed import DIM, MODEL_NAME, embed
from app.rag.schema import Dump

log = logging.getLogger(__name__)

MODES = ("flat", "ddl", "ddl+glossary", "full")
DDL_TOP_K = 5
GLOSSARY_TOP_K = 5
# Upper bound on the schema block: ddl top-k plus closure plus glossary tables.
MAX_TABLES = 8
EXAMPLES_MAX = 5

# Calibrated on the calibration questions only (eval/calibration_split.md, and the
# distances recorded in eval/spike_retrieval.md): relevant terms landed at
# 0.231–0.462, the nearest noise terms at 0.438+. Cosine distance, 1 - similarity.
GLOSSARY_MAX_DISTANCE = 0.47

# chromadb 1.5.9 builds its httpx session with timeout=None, so a hung server
# would block the request forever. The call runs on a worker with this budget, and
# a recent timeout parks retrieval for a minute: at most one stuck thread, and a
# recovered server is picked up again without a restart.
RETRIEVAL_TIMEOUT_S = 2.0
RETRIEVAL_COOLDOWN_S = 60.0

T = TypeVar("T")


class RetrievalError(Exception):
    """The index cannot be trusted (empty, wrong model, wrong space)."""


class RetrievalUnavailable(Exception):
    """Chroma did not answer; the caller falls back to the flat schema."""


@dataclass(frozen=True)
class Retrieved:
    tables: list[str]
    glossary: list[str]
    examples: list[str]
    fallback: bool = False
    distances: dict[str, float] = field(default_factory=dict)
    # The prompt shows the examples verbatim; the ids stay for context_refs.
    example_docs: tuple[str, ...] = ()


_executor = ThreadPoolExecutor(max_workers=1, thread_name_prefix="chroma")
_state_lock = threading.Lock()
_retry_after = 0.0


def _bounded(call: Callable[[], T]) -> T:
    global _retry_after
    with _state_lock:
        if time.monotonic() < _retry_after:
            raise RetrievalUnavailable("chroma timed out recently")
        future = _executor.submit(call)
    try:
        return future.result(timeout=RETRIEVAL_TIMEOUT_S)
    except FuturesTimeout:
        with _state_lock:
            _retry_after = time.monotonic() + RETRIEVAL_COOLDOWN_S
        future.cancel()
        raise RetrievalUnavailable(f"chroma timeout after {RETRIEVAL_TIMEOUT_S}s") from None


def _check_index(stores: dict[str, Any]) -> None:
    for name, store in stores.items():
        meta = store.metadata or {}
        if meta.get("embed_model") != MODEL_NAME or str(meta.get("dim")) != str(DIM):
            raise RetrievalError(
                f"{name}: indexed with {meta.get('embed_model')}/{meta.get('dim')}, "
                f"this process embeds with {MODEL_NAME}/{DIM}; run `make ingest`"
            )
        # Chroma stores the space under its configuration key, whatever name the
        # creator used, so accept both spellings.
        space = meta.get("space") or meta.get("hnsw:space")
        if space != SPACE:
            raise RetrievalError(f"{name}: space {space!r}, want {SPACE!r}")


def _fetch(
    stores: dict[str, Any],
    vector: list[float],
    *,
    with_glossary: bool,
    examples_k: int,
) -> dict[str, Any]:
    def run() -> dict[str, Any]:
        out = {
            "ddl": stores["ddl"].query(
                query_embeddings=[vector],
                n_results=DDL_TOP_K,
                include=["metadatas", "distances"],
            )
        }
        if with_glossary:
            out["glossary"] = stores["glossary"].query(
                query_embeddings=[vector],
                n_results=GLOSSARY_TOP_K,
                include=["metadatas", "documents", "distances"],
            )
        if examples_k:
            out["examples"] = stores["examples"].query(
                query_embeddings=[vector],
                n_results=examples_k,
                include=["documents", "distances"],
            )
        return out

    return _bounded(run)


def _first(value: Any) -> list[Any]:
    rows = value or [[]]
    return rows[0] or []


def _glossary_hits(result: dict[str, Any]) -> tuple[list[str], list[str], dict[str, float]]:
    terms: list[str] = []
    tables: list[str] = []
    distances: dict[str, float] = {}
    for meta, distance, doc in zip(
        _first(result.get("metadatas")),
        _first(result.get("distances")),
        _first(result.get("documents")),
    ):
        if distance > GLOSSARY_MAX_DISTANCE:
            continue
        term = (doc or "").split(" — ")[0]
        terms.append(term)
        distances[term] = float(distance)
        tables.extend(part for part in (meta.get("tables") or "").split(",") if part)
    return terms, tables, distances


def _close_over(dump: Dump, selected: Sequence[str]) -> dict[str, float]:
    """Selected tables plus their FK parents, parents last: they are support."""
    known = {t.name for t in dump.tables}
    ranked: dict[str, float] = {name: 0.0 for name in selected if name in known}
    for name in list(ranked):
        table = dump.table(name)
        if table is None:
            continue
        for column in table.columns:
            if column.fk is not None and column.fk.table in known:
                ranked.setdefault(column.fk.table, 1.0)
    return ranked


def validate_index(
    dump: Dump, settings: Settings, *, chroma_client: ClientAPI | None = None
) -> None:
    """Boot-time gate: an untrusted or empty index is a deploy error, not a surprise."""
    del dump  # the dump only matters for the flat fallback

    def run() -> None:
        stores = {name: collection(chroma_client or client(settings), name) for name in COLLECTIONS}
        _check_index(stores)
        for name, store in stores.items():
            if store.count() == 0:
                raise RetrievalError(f"{name}: empty; run `make ingest`")

    _bounded(run)


def retrieve(
    question: str,
    *,
    mode: str,
    top_k_examples: int,
    dump: Dump,
    settings: Settings,
    chroma_client: ClientAPI | None = None,
    embedder: Callable[[Sequence[str]], list[list[float]]] = embed,
) -> Retrieved:
    if mode not in MODES:
        raise ValueError(f"mode: {mode!r}, want one of {MODES}")
    if mode == "flat":
        return Retrieved(tables=sorted(t.name for t in dump.tables), glossary=[], examples=[])

    with_glossary = mode != "ddl"
    # Only `full` carries few-shot: gating on glossary made ddl+glossary and full the
    # same arm, and the ablation then measured one thing twice under two labels.
    with_examples = mode == "full"
    examples_k = max(0, min(int(top_k_examples), EXAMPLES_MAX)) if with_examples else 0
    try:
        stores = {name: collection(chroma_client or client(settings), name) for name in COLLECTIONS}
        _check_index(stores)
        result = _fetch(
            stores,
            embedder([question])[0],
            with_glossary=with_glossary,
            examples_k=examples_k,
        )
        if not _first(result["ddl"].get("ids")):
            raise RetrievalError("ddl collection is empty; run `make ingest`")
        if examples_k and not _first(result.get("examples", {}).get("ids")):
            raise RetrievalError("examples collection is empty; run `make ingest`")
    except RetrievalError:
        raise
    except RetrievalUnavailable as exc:
        log.warning("retrieval unavailable, using the flat schema: %s", exc)
        return Retrieved(tables=sorted(t.name for t in dump.tables), glossary=[], examples=[], fallback=True)
    except Exception as exc:  # noqa: BLE001 - the index is an optimization, not a dependency
        log.warning("retrieval failed, using the flat schema: %s", exc, exc_info=True)
        return Retrieved(tables=sorted(t.name for t in dump.tables), glossary=[], examples=[], fallback=True)

    selected: list[str] = []
    distances: dict[str, float] = {}
    for meta, distance in zip(
        _first(result["ddl"].get("metadatas")), _first(result["ddl"].get("distances"))
    ):
        table = meta.get("tables", "")
        if table:
            selected.append(table)
            distances[table] = float(distance)

    terms: list[str] = []
    glossary_distances: dict[str, float] = {}
    if with_glossary:
        terms, extra_tables, glossary_distances = _glossary_hits(result.get("glossary") or {})
        selected.extend(extra_tables)

    ranked = _close_over(dump, selected)
    ordered = sorted(ranked, key=lambda name: (distances.get(name, ranked[name]), name))
    examples = list(_first(result.get("examples", {}).get("ids"))) if examples_k else []
    example_docs = tuple(_first(result.get("examples", {}).get("documents"))) if examples_k else ()
    return Retrieved(
        tables=ordered[:MAX_TABLES],
        glossary=terms,
        examples=examples,
        distances={**distances, **glossary_distances},
        example_docs=example_docs,
    )
