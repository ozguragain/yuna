"""Hybrid retrieval: BM25 + Dense RRF -> 2-hop undirected FK BFS -> glossary -> few-shot."""

from __future__ import annotations

import logging
import math
import re
import threading
import time
from collections import Counter, defaultdict, deque
from collections.abc import Callable, Sequence
from concurrent.futures import ThreadPoolExecutor
from concurrent.futures import TimeoutError as FuturesTimeout
from dataclasses import dataclass, field
from typing import Any, TypeVar

from chromadb.api import ClientAPI

from app.api.errors import ApiError
from app.config import Settings
from app.rag.chroma import COLLECTIONS, SPACE, client, collection
from app.rag.embed import DIM, MODEL_NAME, embed
from app.rag.glossary import Glossary
from app.rag.schema import Dump

log = logging.getLogger(__name__)

MODES = ("flat", "canonical_full", "ddl", "ddl+glossary", "full")
NO_CHROMA_MODES = ("flat", "canonical_full")
DDL_TOP_K = 5
DDL_CANDIDATES_K = 10
GLOSSARY_TOP_K = 5
# Upper bound on the schema block: RRF top-k plus 2-hop bridges, FK parents and glossary tables.
MAX_TABLES = 8
EXAMPLES_MAX = 5
RRF_K = 60
MAX_BRIDGE_INTERMEDIATE = 2  # up to 2 intermediate tables (path length <= 3 edges)

# Calibrated on the calibration questions only (eval/calibration_split.md):
# cosine distance = 1 - similarity.
GLOSSARY_MAX_DISTANCE = 0.47

# chromadb 1.5.9 builds its httpx session with timeout=None, so a hung server
# would block the request forever. Concurrency is bounded to 4 workers, and the
# circuit breaker opens only after N consecutive timeouts/failures.
RETRIEVAL_TIMEOUT_S = 2.0
RETRIEVAL_COOLDOWN_S = 60.0
RETRIEVAL_BREAKER_THRESHOLD = 3
RETRIEVAL_MAX_WORKERS = 4

_TR_FOLD = str.maketrans("çğıöşüÇĞİÖŞÜI", "cgiosucgiosui")
_TOKEN_RE = re.compile(r"[a-z0-9]+")

T = TypeVar("T")


class RetrievalError(Exception):
    """The index cannot be trusted (empty, wrong model, wrong space, stale fingerprint)."""


class RetrievalUnavailable(Exception):
    """Chroma did not answer; caller degrades to canonical_full or returns 503."""


@dataclass(frozen=True)
class Retrieved:
    tables: list[str]
    glossary: list[str]
    examples: list[str]
    fallback: bool = False
    distances: dict[str, float] = field(default_factory=dict)
    min_distance: float | None = None
    # The prompt shows the examples verbatim; the ids stay for context_refs.
    example_docs: tuple[str, ...] = ()


_executor = ThreadPoolExecutor(max_workers=RETRIEVAL_MAX_WORKERS, thread_name_prefix="chroma")
_state_lock = threading.Lock()
_retry_after = 0.0
_consecutive_failures = 0


def _reset_breaker() -> None:
    """Test helper: reset circuit breaker state cleanly between unit tests."""
    global _retry_after, _consecutive_failures
    with _state_lock:
        _retry_after = 0.0
        _consecutive_failures = 0


def _record_failure() -> None:
    global _retry_after, _consecutive_failures
    with _state_lock:
        _consecutive_failures += 1
        if _consecutive_failures >= RETRIEVAL_BREAKER_THRESHOLD:
            _retry_after = time.monotonic() + RETRIEVAL_COOLDOWN_S


def _record_success() -> None:
    global _retry_after, _consecutive_failures
    with _state_lock:
        _consecutive_failures = 0
        _retry_after = 0.0


def _bounded(call: Callable[[], T]) -> T:
    with _state_lock:
        if time.monotonic() < _retry_after:
            raise RetrievalUnavailable("chroma circuit breaker is open")
        future = _executor.submit(call)
    try:
        result = future.result(timeout=RETRIEVAL_TIMEOUT_S)
    except FuturesTimeout:
        _record_failure()
        future.cancel()
        raise RetrievalUnavailable(f"chroma timeout after {RETRIEVAL_TIMEOUT_S}s") from None
    except RetrievalError:
        raise
    except Exception:
        _record_failure()
        raise
    _record_success()
    return result


def _tokenize_tr(text: str) -> list[str]:
    folded = text.translate(_TR_FOLD).lower()
    raw = _TOKEN_RE.findall(folded)
    tokens: list[str] = []
    for tok in raw:
        tokens.append(tok)
        if "_" in tok:
            tokens.extend(part for part in tok.split("_") if part)
    return tokens


class _BM25Index:
    """Lightweight in-memory Okapi BM25 over table DDL + glossary aliases."""

    def __init__(self, docs: dict[str, list[str]], *, k1: float = 1.5, b: float = 0.75) -> None:
        self._k1 = k1
        self._b = b
        self._doc_tfs: dict[str, Counter[str]] = {name: Counter(toks) for name, toks in docs.items()}
        self._doc_lens: dict[str, int] = {name: len(toks) for name, toks in docs.items()}
        self._n = len(docs)
        self._avgdl = (sum(self._doc_lens.values()) / self._n) if self._n else 1.0
        df: Counter[str] = Counter()
        for tf in self._doc_tfs.values():
            for tok in tf:
                df[tok] += 1
        self._idf: dict[str, float] = {
            tok: math.log(1.0 + (self._n - freq + 0.5) / (freq + 0.5))
            for tok, freq in df.items()
        }

    def rank(self, query: str) -> list[str]:
        q_tokens = _tokenize_tr(query)
        if not q_tokens or not self._n:
            return []
        scored: list[tuple[float, str]] = []
        for name, tf in self._doc_tfs.items():
            dl = self._doc_lens[name] or 1
            score = 0.0
            for tok in q_tokens:
                freq = tf.get(tok, 0)
                if freq == 0:
                    continue
                idf = self._idf.get(tok, 0.0)
                denom = freq + self._k1 * (1.0 - self._b + self._b * (dl / self._avgdl))
                score += idf * (freq * (self._k1 + 1.0)) / denom
            if score > 0.0:
                scored.append((score, name))
        scored.sort(key=lambda item: (-item[0], item[1]))
        return [name for _, name in scored]


def _bm25_table_ranks(
    question: str,
    dump: Dump,
    glossary: Glossary | None,
    *,
    include_glossary: bool,
) -> list[str]:
    docs: dict[str, list[str]] = {}
    glossary_tokens: dict[str, list[str]] = defaultdict(list)
    if include_glossary and glossary is not None:
        for entry in glossary.terms:
            text = " ".join([entry.term, *entry.aliases, entry.definition])
            toks = _tokenize_tr(text)
            for table_name in entry.tables:
                glossary_tokens[table_name].extend(toks)

    for table in dump.tables:
        parts = [table.name, table.name.replace("_", " "), table.comment]
        for col in table.columns:
            parts.append(col.name)
            parts.append(col.name.replace("_", " "))
            if col.comment:
                parts.append(col.comment)
        toks = _tokenize_tr(" ".join(parts))
        toks.extend(glossary_tokens.get(table.name, ()))
        docs[table.name] = toks

    return _BM25Index(docs).rank(question)


def _rrf_fuse(dense_tables: Sequence[str], lexical_tables: Sequence[str], *, k: int = RRF_K) -> list[str]:
    scores: dict[str, float] = defaultdict(float)
    for rank, name in enumerate(dense_tables, 1):
        scores[name] += 1.0 / (k + rank)
    for rank, name in enumerate(lexical_tables, 1):
        scores[name] += 1.0 / (k + rank)
    return sorted(scores, key=lambda name: (-scores[name], name))


def _check_index(stores: dict[str, Any], *, dump: Dump | None = None) -> None:
    for name, store in stores.items():
        meta = store.metadata or {}
        if meta.get("embed_model") != MODEL_NAME or str(meta.get("dim")) != str(DIM):
            raise RetrievalError(
                f"{name}: indexed with {meta.get('embed_model')}/{meta.get('dim')}, "
                f"this process embeds with {MODEL_NAME}/{DIM}; run `make ingest`"
            )
        space = meta.get("space") or meta.get("hnsw:space")
        if space != SPACE:
            raise RetrievalError(f"{name}: space {space!r}, want {SPACE!r}")
        if name == "ddl" and dump is not None:
            indexed_fp = meta.get("schema_fingerprint")
            if indexed_fp != dump.fingerprint:
                raise RetrievalError(
                    f"ddl: schema_fingerprint {indexed_fp!r} does not match dump "
                    f"{dump.fingerprint!r}; run `make ingest`"
                )


def _base_locale(locale: str) -> str:
    cleaned = (locale or "tr").strip().lower()
    if cleaned == "auto":
        return "auto"
    return cleaned.split("-")[0]


def _query_collection(store: Any, *, where: dict[str, Any] | None = None, **kwargs: Any) -> dict[str, Any]:
    if where is None:
        return store.query(**kwargs)
    try:
        return store.query(where=where, **kwargs)
    except TypeError:
        return store.query(**kwargs)


def _fetch(
    stores: dict[str, Any],
    vector: list[float],
    *,
    ddl_k: int,
    with_glossary: bool,
    examples_k: int,
    locale: str,
    dump_fingerprint: str,
) -> dict[str, Any]:
    lang = _base_locale(locale)
    filter_by_lang = lang != "auto"

    def _glossary_where(use_lang: bool) -> dict[str, Any]:
        if use_lang:
            return {"$and": [{"source": "postgres"}, {"lang": lang}]}
        return {"source": "postgres"}

    def _examples_where(use_lang: bool) -> dict[str, Any]:
        clauses: list[dict[str, Any]] = [{"source": "postgres"}]
        if use_lang:
            clauses.append({"lang": lang})
        clauses.append(
            {
                "$or": [
                    {"origin": "seed"},
                    {
                        "$and": [
                            {"origin": "feedback"},
                            {"schema_fingerprint": dump_fingerprint},
                        ]
                    },
                ]
            }
        )
        return {"$and": clauses}

    def run() -> dict[str, Any]:
        out: dict[str, Any] = {
            "ddl": _query_collection(
                stores["ddl"],
                query_embeddings=[vector],
                n_results=ddl_k,
                include=["metadatas", "distances"],
                where={"source": "postgres"},
            )
        }
        if with_glossary:
            res_glossary = _query_collection(
                stores["glossary"],
                query_embeddings=[vector],
                n_results=GLOSSARY_TOP_K,
                include=["metadatas", "documents", "distances"],
                where=_glossary_where(filter_by_lang),
            )
            # Multilingual fallback: if explicit locale (e.g. "en") has no indexed
            # glossary terms yet, query across all languages via multilingual embeddings.
            if filter_by_lang and not _first(res_glossary.get("ids")):
                res_glossary = _query_collection(
                    stores["glossary"],
                    query_embeddings=[vector],
                    n_results=GLOSSARY_TOP_K,
                    include=["metadatas", "documents", "distances"],
                    where=_glossary_where(False),
                )
            out["glossary"] = res_glossary
        if examples_k:
            examples_store = stores["examples"]
            if examples_store.count() > 0:
                res_examples = _query_collection(
                    examples_store,
                    query_embeddings=[vector],
                    n_results=examples_k,
                    include=["documents", "distances", "metadatas"],
                    where=_examples_where(filter_by_lang),
                )
                if filter_by_lang and not _first(res_examples.get("ids")):
                    res_examples = _query_collection(
                        examples_store,
                        query_embeddings=[vector],
                        n_results=examples_k,
                        include=["documents", "distances", "metadatas"],
                        where=_examples_where(False),
                    )
                out["examples"] = res_examples
            else:
                out["examples"] = {
                    "ids": [[]],
                    "documents": [[]],
                    "distances": [[]],
                    "metadatas": [[]],
                }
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
        meta = meta or {}
        # Prefer explicit canonical term metadata; fall back to parsing legacy doc format.
        term = str(meta.get("term") or "").strip()
        if not term:
            head = (doc or "").split(" — ")[0]
            term = head.split(" (")[0].strip()
        if not term:
            continue
        terms.append(term)
        distances[term] = float(distance)
        tables.extend(part for part in (meta.get("tables") or "").split(",") if part)
    return terms, tables, distances


def _example_hits(
    result: dict[str, Any], *, max_distance: float, dump: Dump | None = None
) -> tuple[list[str], tuple[str, ...]]:
    raw_ids = _first(result.get("ids"))
    raw_docs = _first(result.get("documents"))
    raw_dists = _first(result.get("distances"))
    raw_metas = _first(result.get("metadatas"))
    if not raw_metas:
        raw_metas = [None] * len(raw_ids)
    known_tables = {t.name for t in dump.tables} if dump is not None else None
    ids: list[str] = []
    docs: list[str] = []
    for ex_id, doc, distance, meta in zip(raw_ids, raw_docs, raw_dists, raw_metas):
        if distance is not None and float(distance) > max_distance:
            continue
        meta = meta or {}
        if dump is not None:
            if (
                meta.get("origin") == "feedback"
                and meta.get("schema_fingerprint") != dump.fingerprint
            ):
                continue
            raw_tables = str(meta.get("tables") or "").strip()
            if raw_tables and known_tables is not None:
                ex_tables = [part.strip() for part in raw_tables.split(",") if part.strip()]
                if any(t not in known_tables for t in ex_tables):
                    continue
        ids.append(str(ex_id))
        docs.append(str(doc))
    return ids, tuple(docs)


def _undirected_fk_graph(dump: Dump) -> dict[str, set[str]]:
    known = {t.name for t in dump.tables}
    graph: dict[str, set[str]] = {name: set() for name in known}
    for table in dump.tables:
        for col in table.columns:
            if col.fk is not None and col.fk.table in known and col.fk.table != table.name:
                graph[table.name].add(col.fk.table)
                graph[col.fk.table].add(table.name)
    return graph


def _shortest_bridge_nodes(
    graph: dict[str, set[str]], start: str, goal: str, *, max_intermediate: int = MAX_BRIDGE_INTERMEDIATE
) -> list[str]:
    """Return intermediate nodes along a shortest undirected path (up to max_intermediate hops)."""
    if start == goal or goal in graph.get(start, ()):
        return []
    max_edges = max_intermediate + 1
    queue: deque[tuple[str, list[str]]] = deque([(start, [start])])
    visited = {start}
    while queue:
        node, path = queue.popleft()
        if len(path) - 1 >= max_edges:
            continue
        for nxt in sorted(graph.get(node, ())):
            if nxt == goal:
                return path[1:]  # intermediate nodes only
            if nxt not in visited:
                visited.add(nxt)
                queue.append((nxt, [*path, nxt]))
    return []


def _close_over(
    dump: Dump,
    selected: Sequence[str],
    *,
    carry_over: Sequence[str] = (),
) -> dict[str, float]:
    """Complete selected tables with 2-hop undirected FK bridges and direct FK parents.

    Priority tiers:
     -0.5 -> carried-over tables from prior thread turn (schema carry-over, never evicted)
      0.0 -> seed tables (from RRF + glossary)
      0.5 -> shortest-path undirected FK bridge tables between pairs of seeds (<= 2 intermediate hops)
      1.0 -> direct FK parents (child -> parent) for schema completeness
    """
    known = {t.name for t in dump.tables}
    carried = [name for name in dict.fromkeys(carry_over) if name in known]
    ranked: dict[str, float] = {name: -0.5 for name in carried}
    seeds = [name for name in dict.fromkeys([*carried, *selected]) if name in known]
    for name in seeds:
        ranked.setdefault(name, 0.0)

    graph = _undirected_fk_graph(dump)
    for i, src in enumerate(seeds):
        for dst in seeds[i + 1 :]:
            for bridge in _shortest_bridge_nodes(graph, src, dst):
                ranked.setdefault(bridge, 0.5)

    for name in list(ranked):
        table = dump.table(name)
        if table is None:
            continue
        for column in table.columns:
            if column.fk is not None and column.fk.table in known:
                ranked.setdefault(column.fk.table, 1.0)
    return ranked


def _canonical_full(
    dump: Dump, glossary: Glossary | None, *, locale: str, fallback: bool
) -> Retrieved:
    dump_tables = {t.name for t in dump.tables}
    terms = (
        sorted(
            entry.term
            for entry in glossary.terms_for_locale(locale)
            if not entry.tables or any(t in dump_tables for t in entry.tables)
        )
        if glossary
        else []
    )
    return Retrieved(
        tables=sorted(dump_tables),
        glossary=terms,
        examples=[],
        fallback=fallback,
    )


def _degrade_or_raise(
    dump: Dump, glossary: Glossary | None, settings: Settings, *, locale: str, reason: str
) -> Retrieved:
    if len(dump.tables) > settings.max_flat_tables:
        raise ApiError(
            "RETRIEVAL_UNAVAILABLE",
            f"retrieval unavailable ({reason}) and schema has {len(dump.tables)} tables "
            f"(MAX_FLAT_TABLES={settings.max_flat_tables})",
        )
    return _canonical_full(dump, glossary, locale=locale, fallback=True)


def validate_index(
    dump: Dump, settings: Settings, *, chroma_client: ClientAPI | None = None
) -> None:
    """Boot-time gate: an untrusted, empty, or stale-fingerprint index fails startup."""

    def run() -> None:
        stores = {name: collection(chroma_client or client(settings), name) for name in COLLECTIONS}
        _check_index(stores, dump=dump)
        for name, store in stores.items():
            # `examples` may start empty (zero-shot) before seeds or feedback are added.
            if name != "examples" and store.count() == 0:
                raise RetrievalError(f"{name}: empty; run `make ingest`")

    try:
        _bounded(run)
    except (RetrievalError, RetrievalUnavailable):
        raise
    except Exception as exc:
        raise RetrievalUnavailable(str(exc)) from exc


def retrieve(
    question: str,
    *,
    mode: str,
    top_k_examples: int,
    dump: Dump,
    settings: Settings,
    glossary: Glossary | None = None,
    locale: str = "tr",
    chroma_client: ClientAPI | None = None,
    embedder: Callable[[Sequence[str]], list[list[float]]] = embed,
    lexical_query: str | None = None,
    carry_over_tables: Sequence[str] = (),
) -> Retrieved:
    if mode not in MODES:
        raise ValueError(f"mode: {mode!r}, want one of {MODES}")
    if mode == "flat":
        return Retrieved(tables=sorted(t.name for t in dump.tables), glossary=[], examples=[])
    if mode == "canonical_full":
        return _canonical_full(dump, glossary, locale=locale, fallback=False)

    with_glossary = mode != "ddl"
    with_examples = mode == "full"
    examples_k = max(0, min(int(top_k_examples), EXAMPLES_MAX)) if with_examples else 0
    ddl_k = max(1, min(len(dump.tables), DDL_CANDIDATES_K))

    try:
        stores = {name: collection(chroma_client or client(settings), name) for name in COLLECTIONS}
        _check_index(stores, dump=dump)
        result = _fetch(
            stores,
            embedder([question])[0],
            ddl_k=ddl_k,
            with_glossary=with_glossary,
            examples_k=examples_k,
            locale=locale,
            dump_fingerprint=dump.fingerprint,
        )
        if not _first(result["ddl"].get("ids")):
            raise RetrievalError("ddl collection is empty; run `make ingest`")
    except (RetrievalError, ApiError):
        raise
    except RetrievalUnavailable as exc:
        log.warning("retrieval unavailable, degrading to canonical_full: %s", exc)
        return _degrade_or_raise(dump, glossary, settings, locale=locale, reason=str(exc))
    except Exception as exc:  # noqa: BLE001 - chroma is an optimization, not a hard dependency
        log.warning("retrieval failed, degrading to canonical_full: %s", exc, exc_info=True)
        return _degrade_or_raise(dump, glossary, settings, locale=locale, reason=type(exc).__name__)

    dense_tables: list[str] = []
    distances: dict[str, float] = {}
    for meta, distance in zip(
        _first(result["ddl"].get("metadatas")), _first(result["ddl"].get("distances"))
    ):
        table = (meta or {}).get("tables", "")
        if table:
            dense_tables.append(table)
            distances[table] = float(distance)

    lexical_tables = _bm25_table_ranks(
        lexical_query or question, dump, glossary, include_glossary=with_glossary
    )
    fused_tables = _rrf_fuse(dense_tables, lexical_tables)[:DDL_TOP_K]
    rrf_rank = {name: idx for idx, name in enumerate(fused_tables)}

    selected: list[str] = list(fused_tables)
    terms: list[str] = []
    glossary_distances: dict[str, float] = {}
    if with_glossary:
        terms, extra_tables, glossary_distances = _glossary_hits(result.get("glossary") or {})
        selected.extend(extra_tables)

    ranked = _close_over(dump, selected, carry_over=carry_over_tables)
    known = {t.name for t in dump.tables}
    carried_count = len({t for t in carry_over_tables if t in known})
    table_cap = max(MAX_TABLES, carried_count + 3) if carried_count else MAX_TABLES
    # Preserve carried/seed/bridge/parent tiers; within seeds prefer RRF rank then dense distance.
    ordered = sorted(
        ranked,
        key=lambda name: (
            ranked[name],
            rrf_rank.get(name, DDL_TOP_K + 1),
            distances.get(name, 1.0),
            name,
        ),
    )

    examples: list[str] = []
    example_docs: tuple[str, ...] = ()
    if examples_k:
        examples, example_docs = _example_hits(
            result.get("examples") or {},
            max_distance=settings.examples_max_distance,
            dump=dump,
        )

    all_distances = {**distances, **glossary_distances}
    min_dist = round(min(all_distances.values()), 4) if all_distances else None

    return Retrieved(
        tables=ordered[:table_cap],
        glossary=terms,
        examples=examples,
        distances=all_distances,
        min_distance=min_dist,
        example_docs=example_docs,
    )
