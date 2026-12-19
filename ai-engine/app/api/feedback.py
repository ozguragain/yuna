"""Feedback API: POST/GET/DELETE /v1/feedback over the Chroma `examples` collection."""

from __future__ import annotations

import hashlib
import json
import logging
import re
import time
from datetime import UTC, datetime
from typing import Any, Final, Literal

from fastapi import APIRouter, Depends, Query, Request

from app.api.deps import require_internal_token
from app.api.errors import ApiError
from app.rag.chroma import SPACE, client as chroma_client_factory, collection
from app.rag.embed import DIM, MODEL_NAME, embed
from app.rag.lang import detect_language
from app.rag.retriever import RetrievalUnavailable, _base_locale, _bounded, _first, _query_collection
from app.schemas import (
    FeedbackDeleteResponse,
    FeedbackItem,
    FeedbackListResponse,
    FeedbackRequest,
    FeedbackResponse,
)
from app.sql_guard import GuardError, check_sql

log = logging.getLogger(__name__)

# Matches both Go internal/redact placeholders ([REDACTED_EMAIL], ...) and short forms ([EMAIL_1], ...).
_PII_PLACEHOLDER_RE: Final = re.compile(
    r"\[(?:REDACTED_)?(?:EMAIL|TCKN|IBAN|PHONE|CARD)(?:_[A-Za-z0-9]+)?\]",
    re.IGNORECASE,
)
_DEDUP_CANDIDATES: Final = 3

router = APIRouter()


def _resolve_feedback_lang(locale: str, question: str) -> str:
    lang = _base_locale(locale)
    if lang != "auto":
        return lang
    return detect_language(question) or "en"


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
    lang = _resolve_feedback_lang(body.locale, body.question)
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
                "question": question_clean,
                "sql": checked.sql,
                "request_id": body.request_id,
                "created_at": datetime.now(UTC).isoformat(),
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


def _extract_question(meta: dict[str, Any], document: str | None) -> str:
    raw_q = meta.get("question")
    if isinstance(raw_q, str) and raw_q.strip():
        return raw_q.strip()
    if isinstance(document, str) and document.startswith("Q: "):
        head, _, _ = document.partition("\nSQL:\n")
        return head[3:].strip()
    return ""


def _extract_sql(meta: dict[str, Any], document: str | None) -> str:
    raw_sql = meta.get("sql")
    if isinstance(raw_sql, str) and raw_sql.strip():
        return raw_sql.strip()
    if isinstance(document, str) and "\nSQL:\n" in document:
        _, _, tail = document.partition("\nSQL:\n")
        return tail.strip()
    return ""


def _parse_tables(raw: Any) -> list[str]:
    if not isinstance(raw, str) or not raw.strip():
        return []
    return [part.strip() for part in raw.split(",") if part.strip()]


@router.get("/v1/feedback", response_model=FeedbackListResponse)
def list_feedback(
    request: Request,
    origin: Literal["all", "seed", "feedback"] = Query(default="all"),
    _: None = Depends(require_internal_token),
) -> FeedbackListResponse:
    settings = request.app.state.settings
    chroma_override = getattr(request.app.state, "chroma_client", None)

    def _read() -> list[FeedbackItem]:
        c = chroma_override or chroma_client_factory(settings)
        store = collection(c, "examples")
        kwargs: dict[str, Any] = {"include": ["documents", "metadatas"]}
        if origin != "all":
            kwargs["where"] = {"origin": origin}
        rows = store.get(**kwargs)

        ids = rows.get("ids") or []
        docs = rows.get("documents") or [None] * len(ids)
        metas = rows.get("metadatas") or [None] * len(ids)

        items: list[FeedbackItem] = []
        for ex_id, doc, raw_meta in zip(ids, docs, metas):
            meta = raw_meta if isinstance(raw_meta, dict) else {}
            items.append(
                FeedbackItem(
                    example_id=str(ex_id),
                    origin=str(meta.get("origin") or ""),
                    lang=str(meta.get("lang") or ""),
                    question=_extract_question(meta, doc),
                    sql=_extract_sql(meta, doc),
                    tables=_parse_tables(meta.get("tables")),
                    schema_fingerprint=str(meta.get("schema_fingerprint") or ""),
                    request_id=str(meta.get("request_id") or ""),
                    created_at=str(meta.get("created_at") or ""),
                )
            )
        items.sort(key=lambda item: (item.created_at or item.example_id, item.example_id))
        return items

    try:
        items = _bounded(_read)
    except RetrievalUnavailable as exc:
        raise ApiError("RETRIEVAL_UNAVAILABLE", "chroma unavailable") from exc
    except Exception as exc:  # noqa: BLE001
        log.warning("feedback list chroma read failed: %s", exc)
        raise ApiError("RETRIEVAL_UNAVAILABLE", "chroma unavailable") from exc

    return FeedbackListResponse(items=items, total=len(items))


@router.delete("/v1/feedback/{example_id}", response_model=FeedbackDeleteResponse)
def delete_feedback(
    request: Request,
    example_id: str,
    _: None = Depends(require_internal_token),
) -> FeedbackDeleteResponse:
    settings = request.app.state.settings
    chroma_override = getattr(request.app.state, "chroma_client", None)
    started = time.perf_counter()
    log_fields: dict[str, Any] = {
        "event": "feedback_delete",
        "example_id": example_id,
        "deleted": False,
        "error": None,
        "latency_ms": None,
    }

    def _delete() -> str:
        c = chroma_override or chroma_client_factory(settings)
        store = collection(c, "examples")
        existing = store.get(ids=[example_id], include=["metadatas"])
        ids = existing.get("ids") or []
        if not ids:
            return "not_found"
        metas = existing.get("metadatas") or [{}]
        meta = metas[0] if isinstance(metas[0], dict) else {}
        if meta.get("origin") != "feedback":
            return "not_feedback"
        store.delete(ids=[example_id])
        return "deleted"

    try:
        outcome = _bounded(_delete)
        if outcome == "not_found":
            raise ApiError("NOT_FOUND", f"feedback example '{example_id}' not found")
        if outcome == "not_feedback":
            raise ApiError(
                "INVALID_REQUEST",
                "only feedback examples can be deleted; seed examples are protected",
            )

        log_fields["deleted"] = True
        return FeedbackDeleteResponse(deleted=True, example_id=example_id)
    except ApiError as exc:
        log_fields["error"] = exc.code
        raise
    except RetrievalUnavailable as exc:
        log_fields["error"] = "RETRIEVAL_UNAVAILABLE"
        raise ApiError("RETRIEVAL_UNAVAILABLE", "chroma unavailable") from exc
    except Exception as exc:  # noqa: BLE001
        log.warning("feedback delete chroma failed example_id=%s: %s", example_id, exc)
        log_fields["error"] = "RETRIEVAL_UNAVAILABLE"
        raise ApiError("RETRIEVAL_UNAVAILABLE", "chroma unavailable") from exc
    finally:
        log_fields["latency_ms"] = int((time.perf_counter() - started) * 1000)
        log.info(json.dumps(log_fields, separators=(",", ":"), default=str))
