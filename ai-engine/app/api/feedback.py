"""POST /v1/feedback: gate, deduplicate, and index approved queries into `examples`."""

from __future__ import annotations

import hashlib
import json
import logging
import re
import time
from typing import Any, Final

from fastapi import APIRouter, Depends, Request

from app.api.deps import require_internal_token
from app.api.errors import ApiError
from app.rag.chroma import SPACE, client as chroma_client_factory, collection
from app.rag.embed import DIM, MODEL_NAME, embed
from app.rag.retriever import RetrievalUnavailable, _base_locale, _bounded, _first, _query_collection
from app.schemas import FeedbackRequest, FeedbackResponse
from app.sql_guard import GuardError, check_sql

log = logging.getLogger(__name__)

# Matches both Go internal/redact placeholders ([REDACTED_EMAIL], ...) and short forms ([EMAIL_1], ...).
_PII_PLACEHOLDER_RE: Final = re.compile(
    r"\[(?:REDACTED_)?(?:EMAIL|TCKN|IBAN|PHONE|CARD)(?:_[A-Za-z0-9]+)?\]",
    re.IGNORECASE,
)
_DEDUP_CANDIDATES: Final = 3

router = APIRouter()


def _has_pii_placeholder(text: str) -> bool:
    return bool(_PII_PLACEHOLDER_RE.search(text))


def _normalize_question(question: str) -> str:
    return " ".join(question.strip().lower().split())


def _deterministic_feedback_id(lang: str, question: str) -> str:
    digest = hashlib.sha256(f"{lang}\n{_normalize_question(question)}".encode("utf-8")).hexdigest()
    return f"ex_fb{digest[:12]}"


def _check_collection_meta(store: Any) -> bool:
    meta = store.metadata or {}
    space = meta.get("space") or meta.get("hnsw:space")
    return (
        meta.get("embed_model") == MODEL_NAME
        and str(meta.get("dim")) == str(DIM)
        and space == SPACE
    )


@router.post("/v1/feedback", response_model=FeedbackResponse)
def feedback(
    request: Request,
    body: FeedbackRequest,
    _: None = Depends(require_internal_token),
) -> FeedbackResponse:
    settings = request.app.state.settings
    dump = request.app.state.dump
    lang = _base_locale(body.locale)
    started = time.perf_counter()

    fields: dict[str, Any] = {
        "event": "feedback",
        "request_id": body.request_id,
        "verdict": body.verdict,
        "stored": False,
        "action": None,
        "skip_reason": None,
        "example_id": None,
        "lang": lang,
        "tables_n": 0,
        "row_count": body.execution.row_count if body.execution else None,
        "duration_ms": body.execution.duration_ms if body.execution else None,
        "latency_ms": None,
    }

    def _skip(reason: str) -> FeedbackResponse:
        fields["skip_reason"] = reason
        return FeedbackResponse(stored=False, example_id=None)

    try:
        if body.verdict != "approved":
            return _skip("rejected")

        if body.execution is None or not body.execution.success:
            return _skip("execution_failed")

        if body.execution.row_count <= 0:
            return _skip("zero_rows")

        if _has_pii_placeholder(body.question) or _has_pii_placeholder(body.sql):
            return _skip("pii_placeholder")

        try:
            checked = check_sql(
                body.sql,
                dump=dump,
                mode="enforce",
                allow_volatile_time_funcs=settings.allow_volatile_time_funcs,
            )
        except GuardError as exc:
            fields["skip_reason"] = "sql_guard"
            raise ApiError("INVALID_REQUEST", exc.message, body.request_id) from exc

        fields["tables_n"] = len(checked.tables)
        question_clean = body.question.strip()
        embedder = getattr(request.app.state, "embedder", embed)
        chroma_override = getattr(request.app.state, "chroma_client", None)

        def _write() -> tuple[bool, str | None, str | None, str | None]:
            c = chroma_override or chroma_client_factory(settings)
            store = collection(c, "examples")
            if not _check_collection_meta(store):
                return False, None, None, "index_mismatch"

            vector = list(embedder([question_clean])[0])
            target_id = _deterministic_feedback_id(lang, question_clean)
            action = "inserted"

            count = store.count()
            if count > 0:
                nearest = _query_collection(
                    store,
                    query_embeddings=[vector],
                    n_results=min(_DEDUP_CANDIDATES, count),
                    include=["metadatas", "distances"],
                    where={"$and": [{"source": "postgres"}, {"lang": lang}]},
                )
                matched_feedback_id: str | None = None
                for ex_id, meta, distance in zip(
                    _first(nearest.get("ids")),
                    _first(nearest.get("metadatas")),
                    _first(nearest.get("distances")),
                ):
                    if distance is None or float(distance) > settings.feedback_dedup_distance:
                        continue
                    origin = (meta or {}).get("origin")
                    if origin == "seed":
                        return False, None, None, "near_duplicate_seed"
                    if origin == "feedback" and matched_feedback_id is None:
                        matched_feedback_id = str(ex_id)
                if matched_feedback_id is not None:
                    # Option A: refresh existing feedback in place (including stale fingerprints).
                    target_id = matched_feedback_id
                    action = "updated"

            doc_meta: dict[str, str] = {
                "source": "postgres",
                "tool": "postgres.query",
                "kind": "example",
                "origin": "feedback",
                "lang": lang,
                "sql": checked.sql,
                "schema_fingerprint": dump.fingerprint,
                "embed_model": MODEL_NAME,
                "dim": str(DIM),
                "space": SPACE,
            }
            if checked.tables:
                doc_meta["tables"] = ",".join(checked.tables)

            store.upsert(
                ids=[target_id],
                documents=[f"Q: {question_clean}\nSQL:\n{checked.sql}"],
                metadatas=[doc_meta],
                embeddings=[vector],
            )
            return True, target_id, action, None

        try:
            stored, example_id, action, skip_reason = _bounded(_write)
        except RetrievalUnavailable as exc:
            log.warning("feedback chroma unavailable req_id=%s: %s", body.request_id, exc)
            return _skip("chroma_unavailable")
        except Exception as exc:  # noqa: BLE001 - feedback is best-effort
            log.warning("feedback chroma write failed req_id=%s: %s", body.request_id, exc)
            return _skip("chroma_unavailable")

        if not stored:
            return _skip(skip_reason or "skipped")

        fields["stored"] = True
        fields["action"] = action
        fields["example_id"] = example_id
        return FeedbackResponse(stored=True, example_id=example_id)
    finally:
        fields["latency_ms"] = int((time.perf_counter() - started) * 1000)
        # Structured log only: never emit raw question, SQL, or PII.
        log.info(json.dumps(fields, separators=(",", ":"), default=str))
