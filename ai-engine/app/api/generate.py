"""POST /v1/sql/generate: prompt -> LLM -> guard (with safe 1x micro-retry) -> SqlAnswer."""

from __future__ import annotations

import json
import logging
import time
from dataclasses import dataclass
from typing import Any, Final

from fastapi import APIRouter, Depends, Request

from app.api.deps import require_internal_token
from app.api.errors import ApiError, llm_failure
from app.llm.base import Completion, LLMClient, LLMError, Message
from app.rag.embed import embed
from app.rag.prompt import DEFAULT_LOCALE, build_messages, prompt_version, resolve_reference_date
from app.rag.retriever import RetrievalError, Retrieved, retrieve
from app.schemas import ContextRefs, GenerateRequest, GenerateResponse, ModelInfo
from app.sql_guard import Checked, GuardError, check_sql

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
    glossary = request.app.state.glossary
    locale = body.user_context.locale if body.user_context else DEFAULT_LOCALE

    try:
        retrieved = retrieve(
            body.question,
            mode=settings.retrieval_mode,
            top_k_examples=body.options.top_k_examples,
            dump=dump,
            settings=settings,
            glossary=glossary,
            locale=locale,
            chroma_client=getattr(request.app.state, "chroma_client", None),
            embedder=getattr(request.app.state, "embedder", embed),
        )
    except ApiError as exc:
        raise ApiError(exc.code, exc.message, body.request_id) from exc
    except RetrievalError as exc:
        # The index is unusable (foreign model, wrong space, stale fingerprint): degrade
        # consistently with MAX_FLAT_TABLES and local glossary.
        log.error("retrieval index unusable, degrading to canonical_full: %s", exc)
        if len(dump.tables) > settings.max_flat_tables:
            raise ApiError(
                "RETRIEVAL_UNAVAILABLE",
                f"retrieval index unusable and schema has {len(dump.tables)} tables "
                f"(MAX_FLAT_TABLES={settings.max_flat_tables})",
                body.request_id,
            ) from exc
        glossary_terms = sorted(entry.term for entry in glossary.terms_for_locale(locale))
        retrieved = Retrieved(
            tables=sorted(t.name for t in dump.tables),
            glossary=glossary_terms,
            examples=[],
            fallback=True,
        )

    ref_date = resolve_reference_date(settings.reference_date)
    ref_date_str = ref_date.isoformat()
    p_version = prompt_version(glossary, glossary_sql_hints=settings.glossary_sql_hints)
    min_dist = round(retrieved.min_distance, 4) if retrieved.min_distance is not None else None

    messages = build_messages(
        dump=dump,
        retrieved=retrieved,
        glossary=glossary,
        question=body.question,
        locale=locale,
        previous_attempt=body.previous_attempt,
        reference_date=ref_date,
        glossary_sql_hints=settings.glossary_sql_hints,
    )

    started = time.perf_counter()
    prompt_tokens: int | None = None
    cached_tokens: int | None = None
    cache_hit_ratio: float | None = None
    ast_retried = False
    is_retry = body.previous_attempt is not None
    retry_thinking = bool(
        is_retry and settings.llm_thinking_on_retry and settings.llm_thinking != "on"
    )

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
        "prompt_version": p_version,
        "reference_date": ref_date_str,
        "min_distance": min_dist,
        "prompt_tokens": None,
        "cached_tokens": None,
        "cache_hit_ratio": None,
        "ast_retried": False,
        "ast_retry_code": None,
        "ast_retry_reason": None,
        "retry_thinking": retry_thinking,
        "guard_unknown": 0,
    }

    def _record_usage(comp: Completion) -> None:
        nonlocal prompt_tokens, cached_tokens, cache_hit_ratio
        if comp.prompt_tokens is not None:
            prompt_tokens = (prompt_tokens or 0) + comp.prompt_tokens
        if comp.cached_tokens is not None:
            cached_tokens = (cached_tokens or 0) + comp.cached_tokens
        if prompt_tokens and cached_tokens is not None:
            cache_hit_ratio = round(min(cached_tokens / prompt_tokens, 1.0), 4)
        fields["prompt_tokens"] = prompt_tokens
        fields["cached_tokens"] = cached_tokens
        fields["cache_hit_ratio"] = cache_hit_ratio

    def _ask(prompt_messages: list[Message]) -> tuple[Completion, _Answer]:
        if retry_thinking:
            comp = client.complete(
                prompt_messages,
                json_mode=True,
                timeout_s=settings.llm_timeout_s,
                thinking="on",
                thinking_budget=settings.llm_thinking_retry_budget,
            )
        else:
            comp = client.complete(
                prompt_messages, json_mode=True, timeout_s=settings.llm_timeout_s
            )
        _record_usage(comp)
        fields["model"] = comp.model
        ans = _parse(comp.text, body.request_id)
        fields["can_answer"] = ans.can_answer
        fields["reason"] = ans.reason
        if not ans.can_answer:
            if (ans.reason or "").upper() == "OUT_OF_SCOPE":
                raise ApiError(
                    "OUT_OF_SCOPE",
                    ans.explanation or "this message is not a database query",
                    body.request_id,
                )
            raise ApiError(
                "NO_RELEVANT_SCHEMA",
                ans.explanation or "the question needs data outside the exposed schema",
                body.request_id,
            )
        return comp, ans

    def _validate(sql_text: str) -> Checked:
        return check_sql(
            sql_text,
            dump=dump,
            mode=settings.sql_guard_identifiers,
            allow_volatile_time_funcs=settings.allow_volatile_time_funcs,
        )

    try:
        completion, answer = _ask(messages)
        try:
            checked = _validate(answer.sql or "")
        except GuardError as exc:
            # Skip inner AST micro-retry when already serving a caller-driven retry
            # (`previous_attempt`) so total LLM calls stay strictly bounded.
            if not exc.retryable or is_retry:
                raise ApiError(exc.code, exc.message, body.request_id) from exc

            # At most one append-only micro-retry so the static [system, user] KV prefix
            # stays byte-identical. Security/policy violations never reach this branch.
            ast_retried = True
            fields["ast_retried"] = True
            fields["ast_retry_code"] = exc.code
            fields["ast_retry_reason"] = " ".join((exc.message or "").split())[:120]
            retry_messages: list[Message] = [
                *messages,
                {"role": "assistant", "content": completion.text},
                {
                    "role": "user",
                    "content": (
                        f"Your previous SQL failed validation ({exc.message}). "
                        "Fix only that error using only the tables and columns listed in "
                        "the schema above, and reply with the same JSON shape."
                    ),
                },
            ]
            completion, answer = _ask(retry_messages)
            try:
                checked = _validate(answer.sql or "")
            except GuardError as retry_exc:
                raise ApiError(retry_exc.code, retry_exc.message, body.request_id) from retry_exc

        latency_ms = int((time.perf_counter() - started) * 1000)
        fields["latency_ms"] = latency_ms
        sql = checked.sql
        fields["guard_unknown"] = len(checked.unknown)
        fields["sql_len"] = len(sql)

        return GenerateResponse(
            request_id=body.request_id,
            sql=sql,
            sql_tables=list(checked.tables),
            time_series_eligible=checked.time_series_eligible,
            primary_metric=checked.primary_metric,
            non_additive_columns=list(checked.non_additive_columns),
            explanation=answer.explanation[:EXPLANATION_MAX],
            model=ModelInfo(provider=client.name, name=completion.model or "unknown"),
            context_refs=ContextRefs(
                tables=retrieved.tables,
                glossary=retrieved.glossary,
                examples=retrieved.examples,
            ),
            retrieval_fallback=retrieved.fallback,
            prompt_chars=len(messages[0]["content"]),
            prompt_version=p_version,
            reference_date=ref_date_str,
            min_distance=min_dist,
            prompt_tokens=prompt_tokens,
            cached_tokens=cached_tokens,
            cache_hit_ratio=cache_hit_ratio,
            ast_retried=ast_retried,
            retry_thinking=retry_thinking,
            guard_unknown=len(checked.unknown),
            latency_ms=latency_ms,
        )
    except ApiError as exc:
        fields["latency_ms"] = int((time.perf_counter() - started) * 1000)
        fields["error"] = exc.code
        raise
    except LLMError as exc:
        fields["latency_ms"] = int((time.perf_counter() - started) * 1000)
        fields["error"] = exc.reason
        # The body carries the canonical id; the header is only a fallback.
        raise llm_failure(exc, body.request_id) from exc
    finally:
        # One line per attempt; the question and the SQL stay out of the log.
        log.info(json.dumps(fields, separators=(",", ":"), default=str))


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
