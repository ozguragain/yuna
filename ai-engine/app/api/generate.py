"""POST /v1/sql/generate: prompt -> LLM -> guard -> SqlAnswer."""

from __future__ import annotations

import json
import logging
import time
from dataclasses import dataclass
from typing import Any, Final
from fastapi import APIRouter, Depends, Request
from app.api.deps import require_internal_token
from app.api.errors import ApiError, llm_failure
from app.llm.base import LLMClient, LLMError
from app.rag.prompt import DEFAULT_LOCALE, build_messages
from app.rag.retriever import RetrievalError, Retrieved, retrieve
from app.schemas import ContextRefs, GenerateRequest, GenerateResponse, ModelInfo
from app.sql_guard import check_sql

log = logging.getLogger(__name__)

EXPLANATION_MAX: Final = 2000
REASON_MAX: Final = 64

router = APIRouter()


@dataclass(frozen=True, slots=True)
class _Answer:
    can_answer: bool
    sql: str | None
    reason: str | None
    explanation: str


@router.post("/v1/sql/generate", response_model=GenerateResponse)
def generate(
    request: Request,
    body: GenerateRequest,
    _: None = Depends(require_internal_token),
) -> GenerateResponse:
    settings = request.app.state.settings
    client: LLMClient = request.app.state.llm
    dump = request.app.state.dump
    locale = body.user_context.locale if body.user_context else DEFAULT_LOCALE

    try:
        retrieved = retrieve(
            body.question,
            mode=settings.retrieval_mode,
            top_k_examples=body.options.top_k_examples,
            dump=dump,
            settings=settings,
        )
    except RetrievalError as exc:
        # The index is unusable (foreign model, wrong space): the request still gets a
        # flat answer, and the log says why this row must not count as an arm.
        log.error("retrieval index unusable, using the flat schema: %s", exc)
        retrieved = Retrieved(tables=sorted(t.name for t in dump.tables), glossary=[], examples=[], fallback=True)

    messages = build_messages(  # prompt.py
        dump=dump,
        retrieved=retrieved,
        glossary=request.app.state.glossary,
        question=body.question,
        locale=locale,
        previous_attempt=body.previous_attempt,
    )

    started = time.perf_counter()
    latency_ms: int | None = None
    fields: dict[str, Any] = {
        "event": "generate",
        "request_id": body.request_id,
        "mode": client.name,
        "model": None,
        "can_answer": None,
        "reason": None,
        "latency_ms": None,
        "sql_len": 0,
        "retrieval_mode": settings.retrieval_mode,
        "retrieval_fallback": retrieved.fallback,
        "tables_n": len(retrieved.tables),
        "glossary_n": len(retrieved.glossary),
        "examples_n": len(retrieved.examples),
        "prompt_chars": len(messages[0]["content"]),
        "guard_unknown": 0,
    }
    try:
        completion = client.complete(
            messages, json_mode=True, timeout_s=settings.llm_timeout_s
        )
        latency_ms = int((time.perf_counter() - started) * 1000)
        fields["model"] = completion.model
        fields["latency_ms"] = latency_ms

        answer = _parse(completion.text, body.request_id)
        fields["can_answer"] = answer.can_answer
        fields["reason"] = answer.reason

        if not answer.can_answer:
            raise ApiError(
                "NO_RELEVANT_SCHEMA",
                answer.explanation
                or "the question needs data outside the exposed schema",
                body.request_id,
            )

        try:
            checked = check_sql(
                answer.sql or "", dump=dump, mode=settings.sql_guard_identifiers
            )  # sql_guard.py
        except ApiError as exc:
            raise ApiError(exc.code, exc.message, body.request_id) from exc
        sql = checked.sql
        fields["guard_unknown"] = len(checked.unknown)
        fields["sql_len"] = len(sql)

        return GenerateResponse(
            request_id=body.request_id,
            sql=sql,
            explanation=answer.explanation[:EXPLANATION_MAX],
            model=ModelInfo(provider=client.name, name=completion.model or "unknown"),
            context_refs=ContextRefs(
                tables=retrieved.tables,
                glossary=retrieved.glossary,
                examples=retrieved.examples,
            ),
            retrieval_fallback=retrieved.fallback,
            prompt_chars=len(messages[0]["content"]),
            latency_ms=latency_ms or 0,
        )
    except ApiError as exc:
        fields["error"] = exc.code
        raise
    except LLMError as exc:
        fields["error"] = exc.reason
        raise llm_failure(exc, body.request_id) from exc # The body carries the canonical id; the header is only a fallback.
    finally:
        log.info(json.dumps(fields, separators=(",", ":"), default=str)) # One line per attempt; the question and the SQL stay out of the log.


def _parse(text: str, request_id: str) -> _Answer:
    try:
        payload = json.loads(text)
    except json.JSONDecodeError:
        raise ApiError("INVALID_OUTPUT", "output is not JSON", request_id) from None
    if not isinstance(payload, dict):
        raise ApiError("INVALID_OUTPUT", "output is not a JSON object", request_id)

    can_answer = payload.get("can_answer")
    if not isinstance(can_answer, bool):
        raise ApiError("INVALID_OUTPUT", "output has no boolean can_answer", request_id)

    explanation = payload.get("explanation")
    explanation = explanation.strip() if isinstance(explanation, str) else ""

    if not can_answer:
        reason = payload.get("reason")
        reason = reason.strip()[:REASON_MAX] if isinstance(reason, str) and reason.strip() else "UNSPECIFIED"
        return _Answer(can_answer=False, sql=None, reason=reason, explanation=explanation)

    sql = payload.get("sql")
    if not isinstance(sql, str) or not sql.strip():
        raise ApiError("INVALID_OUTPUT", "output has no SQL", request_id)
    return _Answer(can_answer=True, sql=sql, reason=None, explanation=explanation)
