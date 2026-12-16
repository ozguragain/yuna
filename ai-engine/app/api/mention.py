"""POST /v1/mention: single-pass @Yuna intent routing (sql_query + meta_chat)."""

from __future__ import annotations

import json
import logging
import re
import time
from dataclasses import dataclass
from typing import Any, Final, Literal

from fastapi import APIRouter, Depends, Request

from app.api.deps import require_internal_token
from app.api.errors import ApiError, llm_failure
from app.llm.base import Completion, LLMClient, LLMError, Message
from app.rag.embed import embed
from app.rag.prompt import (
    DEFAULT_LOCALE,
    build_mention_messages,
    prompt_version,
    resolve_reference_date,
)
from app.rag.retriever import RetrievalError, Retrieved, retrieve
from app.schemas import ContextRefs, MentionIntent, MentionRequest, MentionResponse, ModelInfo
from app.sql_guard import Checked, GuardError, check_sql, is_same_sql

log = logging.getLogger(__name__)

EXPLANATION_MAX: Final = 2000
REPLY_MAX: Final = 2000
_SAFE_SCHEMA_FALLBACK: Final[dict[str, str]] = {
    "tr": (
        "Müşteri, sipariş, ürün ve satış verilerini analiz edebilirim. "
        "Örneğin 'Son 30 günde en çok satan 5 ürün hangisi?' veya "
        "'Bu yıl toplam kaç sipariş verildi?' diye sorabilirsin."
    ),
    "en": (
        "I can analyze customer, order, product, and sales data. "
        "Try asking 'Which 5 products sold most in the last 30 days?' or "
        "'How many orders were placed this year?'"
    ),
}

_NO_PRIOR_ANALYZE_FALLBACK: Final[dict[str, str]] = {
    "tr": (
        "Bu thread'de yorumlayabileceğim yayınlanmış bir rapor bulunmuyor. "
        "Önce `/query` veya `@Yuna` ile bir sorgu çalıştırıp paylaşabilirsin."
    ),
    "en": (
        "There is no published report in this thread to analyze yet. "
        "Run and share a query with `/query` or `@Yuna` first."
    ),
}

_EXPLICIT_REFRESH_RE: Final = re.compile(
    r"(?i)(?:"
    r"\btekrar\s+çalıştır\b"
    r"|\byeniden\s+çalıştır\b"
    r"|\byenile\b"
    r"|\bgüncelle\b"
    r"|\btazele\b"
    r"|\brefresh\b"
    r"|\bre-?run\b"
    r"|\brun\s+again\b"
    r")"
)


def is_explicit_refresh(message: str) -> bool:
    """Return True when the user explicitly asks to re-run/refresh the prior query."""
    return bool(_EXPLICIT_REFRESH_RE.search(message or ""))


router = APIRouter()


def _matched_table_names(text: str, table_names: list[str]) -> set[str]:
    found: set[str] = set()
    for name in table_names:
        if re.search(rf"\b{re.escape(name)}\b", text, re.IGNORECASE):
            found.add(name.lower())
    return found


def _guard_meta_chat_schema_leak(
    reply_text: str,
    *,
    table_names: list[str],
    prior_sql: str | None,
    locale: str,
) -> tuple[str, bool]:
    """Deterministically block unprompted raw table dumps in meta_chat replies."""
    matched = _matched_table_names(reply_text, table_names)
    if not matched:
        return reply_text, False

    if prior_sql is None:
        leaked = len(matched) >= 2 or any("_" in name for name in matched)
    else:
        allowed_from_prior = _matched_table_names(prior_sql, table_names)
        extra = matched - allowed_from_prior
        leaked = len(extra) >= 3

    if not leaked:
        return reply_text, False

    lang = (locale or DEFAULT_LOCALE).lower().split("-")[0]
    return _SAFE_SCHEMA_FALLBACK.get(lang, _SAFE_SCHEMA_FALLBACK["tr"]), True


@dataclass(frozen=True, slots=True)
class _MentionAnswer:
    intent: MentionIntent
    sql: str | None
    explanation: str
    reply: str


@router.post("/v1/mention", response_model=MentionResponse)
def mention(
    request: Request,
    body: MentionRequest,
    _: None = Depends(require_internal_token),
) -> MentionResponse:
    settings = request.app.state.settings
    client: LLMClient = request.app.state.llm
    dump = request.app.state.dump
    glossary = request.app.state.glossary
    locale = body.user_context.locale if body.user_context else DEFAULT_LOCALE

    retrieval_query = body.message
    if body.prior_report is not None:
        retrieval_query = f"{body.message}\n{body.prior_report.question}"

    try:
        retrieved = retrieve(
            retrieval_query,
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

    messages = build_mention_messages(
        dump=dump,
        retrieved=retrieved,
        glossary=glossary,
        message=body.message,
        locale=locale,
        prior_report=body.prior_report,
        thread_turns=body.thread_turns,
        previous_attempt=body.previous_attempt,
        reference_date=ref_date,
        glossary_sql_hints=settings.glossary_sql_hints,
    )

    started = time.perf_counter()
    prompt_tokens: int | None = None
    cached_tokens: int | None = None
    cache_hit_ratio: float | None = None
    ast_retried = False
    same_sql_retry = False
    is_retry = body.previous_attempt is not None
    retry_thinking = bool(
        is_retry and settings.llm_thinking_on_retry and settings.llm_thinking != "on"
    )

    fields: dict[str, Any] = {
        "event": "mention",
        "request_id": body.request_id,
        "analysis_mode": "none",
        "llm_egress": settings.llm_mode == "external_api",
        "numeric_guard_ok": True,
        "fallback_reason": "none",
        "same_sql_retry": False,
        "mode": client.name,
        "model": None,
        "intent": None,
        "has_prior_report": body.prior_report is not None,
        "thread_turns_n": len(body.thread_turns),
        "latency_ms": None,
        "sql_len": 0,
        "reply_len": 0,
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
        "retry_thinking": retry_thinking,
        "guard_unknown": 0,
        "schema_leak_guarded": False,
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

    def _call(prompt_messages: list[Message]) -> tuple[Completion, _MentionAnswer]:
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
        ans = _parse_mention(comp.text, body.request_id)
        fields["intent"] = ans.intent
        return comp, ans

    def _validate(sql_text: str) -> Checked:
        return check_sql(
            sql_text,
            dump=dump,
            mode=settings.sql_guard_identifiers,
            allow_volatile_time_funcs=settings.allow_volatile_time_funcs,
        )

    try:
        completion, answer = _call(messages)

        if answer.intent == "analyze_result":
            if is_retry:
                raise ApiError(
                    "INVALID_OUTPUT",
                    "retry with previous_attempt must return sql_query",
                    body.request_id,
                )
            latency_ms = int((time.perf_counter() - started) * 1000)
            fields["latency_ms"] = latency_ms
            if body.prior_report is None:
                lang = (locale or DEFAULT_LOCALE).lower().split("-")[0]
                fallback_reply = _NO_PRIOR_ANALYZE_FALLBACK.get(
                    lang, _NO_PRIOR_ANALYZE_FALLBACK["tr"]
                )
                fields["intent"] = "meta_chat"
                fields["reply_len"] = len(fallback_reply)
                return MentionResponse(
                    request_id=body.request_id,
                    intent="meta_chat",
                    sql=None,
                    sql_tables=[],
                    explanation="",
                    reply=fallback_reply,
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
                    ast_retried=False,
                    same_sql_retry=False,
                    retry_thinking=retry_thinking,
                    guard_unknown=0,
                    latency_ms=latency_ms,
                )
            return MentionResponse(
                request_id=body.request_id,
                intent="analyze_result",
                sql=None,
                sql_tables=[],
                explanation="",
                reply="",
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
                ast_retried=False,
                same_sql_retry=False,
                retry_thinking=retry_thinking,
                guard_unknown=0,
                latency_ms=latency_ms,
            )

        if answer.intent == "meta_chat":
            if is_retry:
                raise ApiError(
                    "INVALID_OUTPUT",
                    "retry with previous_attempt must return sql_query",
                    body.request_id,
                )
            latency_ms = int((time.perf_counter() - started) * 1000)
            reply_text, leaked = _guard_meta_chat_schema_leak(
                answer.reply[:REPLY_MAX],
                table_names=[t.name for t in dump.tables],
                prior_sql=body.prior_report.sql if body.prior_report is not None else None,
                locale=locale,
            )
            fields["schema_leak_guarded"] = leaked
            fields["latency_ms"] = latency_ms
            fields["reply_len"] = len(reply_text)
            return MentionResponse(
                request_id=body.request_id,
                intent="meta_chat",
                sql=None,
                sql_tables=[],
                explanation="",
                reply=reply_text,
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
                ast_retried=False,
                retry_thinking=retry_thinking,
                guard_unknown=0,
                latency_ms=latency_ms,
            )

        try:
            checked = _validate(answer.sql or "")
        except GuardError as exc:
            if not exc.retryable or is_retry:
                raise ApiError(exc.code, exc.message, body.request_id) from exc

            ast_retried = True
            fields["ast_retried"] = True
            retry_messages: list[Message] = [
                *messages,
                {"role": "assistant", "content": completion.text},
                {
                    "role": "user",
                    "content": (
                        f"Your previous SQL failed validation ({exc.message}). "
                        "Fix only that error using only the tables and columns listed in "
                        "the schema above, and reply with the same sql_query JSON shape."
                    ),
                },
            ]
            completion, answer = _call(retry_messages)
            if answer.intent != "sql_query":
                raise ApiError(
                    "INVALID_OUTPUT",
                    "AST retry must return sql_query",
                    body.request_id,
                ) from None
            try:
                checked = _validate(answer.sql or "")
            except GuardError as retry_exc:
                raise ApiError(retry_exc.code, retry_exc.message, body.request_id) from retry_exc

        if (
            body.prior_report is not None
            and not is_retry
            and not is_explicit_refresh(body.message)
            and is_same_sql(checked.sql, body.prior_report.sql)
        ):
            same_sql_retry = True
            fields["same_sql_retry"] = True
            diag_messages: list[Message] = [
                *messages,
                {"role": "assistant", "content": completion.text},
                {
                    "role": "user",
                    "content": (
                        "The SQL you generated is identical to the prior published report. "
                        "Do not repeat the same query; add a diagnostic breakdown or "
                        "comparison metric (e.g. order count, average basket/unit price, "
                        "cancellation/return rate, unique customers/products, or prior-period "
                        "comparison) that answers the user's question, using the same sql_query JSON shape."
                    ),
                },
            ]
            completion, answer = _call(diag_messages)
            if answer.intent != "sql_query":
                raise ApiError(
                    "INVALID_OUTPUT",
                    "same-SQL diagnostic retry must return sql_query",
                    body.request_id,
                ) from None
            try:
                checked = _validate(answer.sql or "")
            except GuardError as diag_exc:
                raise ApiError(diag_exc.code, diag_exc.message, body.request_id) from diag_exc

        latency_ms = int((time.perf_counter() - started) * 1000)
        sql = checked.sql
        fields["latency_ms"] = latency_ms
        fields["guard_unknown"] = len(checked.unknown)
        fields["sql_len"] = len(sql)

        return MentionResponse(
            request_id=body.request_id,
            intent="sql_query",
            sql=sql,
            sql_tables=list(checked.tables),
            explanation=answer.explanation[:EXPLANATION_MAX],
            reply="",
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
            same_sql_retry=same_sql_retry,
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
        raise llm_failure(exc, body.request_id) from exc
    finally:
        # One line per attempt; message, SQL, reply, and PII stay out of the log.
        log.info(json.dumps(fields, separators=(",", ":"), default=str))


def _parse_mention(text: str, request_id: str) -> _MentionAnswer:
    try:
        payload = json.loads(text)
    except json.JSONDecodeError:
        raise ApiError("INVALID_OUTPUT", "output is not JSON", request_id) from None
    if not isinstance(payload, dict):
        raise ApiError("INVALID_OUTPUT", "output is not a JSON object", request_id)

    intent = payload.get("intent")
    if intent not in ("sql_query", "meta_chat", "analyze_result"):
        raise ApiError("INVALID_OUTPUT", "output has invalid or missing intent", request_id)

    if intent == "analyze_result":
        return _MentionAnswer(intent="analyze_result", sql=None, explanation="", reply="")

    if intent == "meta_chat":
        reply = payload.get("reply")
        if not isinstance(reply, str) or not reply.strip():
            raise ApiError("INVALID_OUTPUT", "meta_chat output has no reply", request_id)
        return _MentionAnswer(intent="meta_chat", sql=None, explanation="", reply=reply.strip())

    sql = payload.get("sql")
    if not isinstance(sql, str) or not sql.strip():
        raise ApiError("INVALID_OUTPUT", "sql_query output has no SQL", request_id)
    explanation = payload.get("explanation")
    explanation = explanation.strip() if isinstance(explanation, str) else ""
    return _MentionAnswer(intent="sql_query", sql=sql, explanation=explanation, reply="")
