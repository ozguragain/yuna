"""POST /v1/mention: single-pass @Yuna intent routing (sql_query + meta_chat)."""

from __future__ import annotations

import json
import logging
import re
import time
from dataclasses import dataclass
from typing import Any, Final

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
from app.rag.rewriter import rewrite_followup
from app.schemas import (
    ContextRefs,
    MentionIntent,
    MentionRequest,
    MentionResponse,
    ModelInfo,
    PriorReport,
    ThreadSQLTurn,
)
from app.sql_guard import (
    Checked,
    GuardError,
    check_sql,
    extract_tables,
    is_effectively_same_sql,
)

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

_PURE_SMALL_TALK_RE: Final = re.compile(
    r"(?i)^\s*(?:"
    r"merhaba|selam(?:lar)?|günaydın|iyi\s+(?:günler|akşamlar|geceler)|"
    r"hi|hello|hey|good\s+(?:morning|afternoon|evening)|"
    r"teşekkür(?:ler|\s+ederim)?|sağ\s*ol(?:un)?|thanks?|thank\s+you|thx"
    r")(?:\s+yuna)?[\s!.,?~]*$"
)


def is_pure_small_talk(message: str) -> bool:
    """Return True only when the entire message is a standalone greeting/thanks."""
    return bool(_PURE_SMALL_TALK_RE.match(message or ""))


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


def _build_history_turns(body: MentionRequest, dump: Any) -> list[ThreadSQLTurn]:
    """Return compressed chronological (question, sql, tables) history for the thread."""
    if body.thread_history:
        turns: list[ThreadSQLTurn] = []
        for turn in body.thread_history:
            tables = list(turn.tables) if turn.tables else list(extract_tables(turn.sql, dump))
            turns.append(ThreadSQLTurn(question=turn.question, sql=turn.sql, tables=tables))
        return turns
    if body.prior_report is not None:
        tables = (
            list(body.prior_report.tables)
            if body.prior_report.tables
            else list(extract_tables(body.prior_report.sql, dump))
        )
        return [
            ThreadSQLTurn(
                question=body.prior_report.question,
                sql=body.prior_report.sql,
                tables=tables,
            )
        ]
    return []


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

    started = time.perf_counter()
    ref_date = resolve_reference_date(settings.reference_date)
    ref_date_str = ref_date.isoformat()
    is_retry = body.previous_attempt is not None

    history_turns = _build_history_turns(body, dump)
    prev_used_tables: tuple[str, ...] = (
        tuple(history_turns[-1].tables) if history_turns else ()
    )

    rewritten = False
    is_followup: bool | None = None
    is_diagnostic = False
    rewrite_fallback = False
    rewrite_latency_ms = 0
    standalone_query = ""
    rewrite_keywords: list[str] = []
    search_query = body.message
    lexical_query: str | None = None
    carry_over_tables: tuple[str, ...] = ()

    if is_retry and body.previous_attempt is not None:
        # Never spend an extra rewriter LLM call on retry, and never lose retrieval
        # grounding: reuse preserved rewrite_context or fall back to prior + attempt tables.
        attempt_tables = extract_tables(body.previous_attempt.sql, dump)
        if body.rewrite_context is not None:
            rewritten = True
            is_followup = body.rewrite_context.is_followup
            is_diagnostic = body.rewrite_context.is_diagnostic
            standalone_query = body.rewrite_context.standalone_query
            rewrite_keywords = list(body.rewrite_context.keywords)
            search_query = standalone_query
            lexical_query = (
                " ".join([standalone_query, *rewrite_keywords]).strip()
                if rewrite_keywords
                else standalone_query
            )
            carried = list(prev_used_tables) if is_followup else []
            carried.extend(attempt_tables)
            carry_over_tables = tuple(dict.fromkeys(carried))
        else:
            if history_turns:
                is_followup = True
                search_query = f"{body.message}\n{history_turns[-1].question}"
            carry_over_tables = tuple(dict.fromkeys([*prev_used_tables, *attempt_tables]))
    elif history_turns:
        if settings.rewriter_enabled:
            rw = rewrite_followup(
                client=client,
                message=body.message,
                history=history_turns,
                reference_date=ref_date,
                timeout_s=settings.rewriter_timeout_s,
                max_tokens=settings.rewriter_max_tokens,
                model=settings.rewriter_model or None,
            )
            rewritten = not rw.fallback
            rewrite_fallback = rw.fallback
            rewrite_latency_ms = rw.latency_ms
            is_followup = rw.is_followup
            is_diagnostic = rw.is_diagnostic
            standalone_query = rw.standalone_query
            rewrite_keywords = list(rw.keywords)
            search_query = rw.standalone_query
            lexical_query = (
                " ".join([rw.standalone_query, *rw.keywords]).strip()
                if rw.keywords
                else rw.standalone_query
            )
            carry_over_tables = prev_used_tables if rw.is_followup else ()
        else:
            is_followup = True
            search_query = f"{body.message}\n{history_turns[-1].question}"
            carry_over_tables = prev_used_tables

    effective_prior_report: PriorReport | None = None
    if body.prior_report is not None and is_followup is not False:
        if body.prior_report.tables or not prev_used_tables:
            effective_prior_report = body.prior_report
        else:
            effective_prior_report = body.prior_report.model_copy(
                update={"tables": list(prev_used_tables)}
            )
    elif history_turns and is_followup is True and body.prior_report is None:
        last = history_turns[-1]
        effective_prior_report = PriorReport(
            question=last.question,
            sql=last.sql,
            tables=list(last.tables),
            row_count=0,
        )

    diagnostic = bool(effective_prior_report is not None and is_diagnostic)
    small_talk = (
        effective_prior_report is None
        and not is_retry
        and not history_turns
        and is_pure_small_talk(body.message)
    )

    if small_talk:
        retrieved = Retrieved(tables=[], glossary=[], examples=[], fallback=False)
    else:
        try:
            retrieved = retrieve(
                search_query,
                mode=settings.retrieval_mode,
                top_k_examples=body.options.top_k_examples,
                dump=dump,
                settings=settings,
                glossary=glossary,
                locale=locale,
                chroma_client=getattr(request.app.state, "chroma_client", None),
                embedder=getattr(request.app.state, "embedder", embed),
                lexical_query=lexical_query,
                carry_over_tables=carry_over_tables,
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

    p_version = prompt_version(glossary, glossary_sql_hints=settings.glossary_sql_hints)
    min_dist = round(retrieved.min_distance, 4) if retrieved.min_distance is not None else None

    if small_talk:
        lang = "Turkish" if locale.lower().startswith("tr") else "English"
        messages: list[Message] = [
            {
                "role": "system",
                "content": (
                    f"You are Yuna, an enterprise SQL & data analytics assistant. "
                    f"Reply warmly and briefly (1-2 sentences) in {lang}, mentioning that you "
                    f"can answer questions on business data (orders, customers, products, sales) "
                    f"without revealing internal database table or column names. "
                    f'Return JSON only: {{"intent": "meta_chat", "reply": "<short reply>"}}'
                ),
            },
            {"role": "user", "content": body.message.strip()},
        ]
    else:
        messages = build_mention_messages(
            dump=dump,
            retrieved=retrieved,
            glossary=glossary,
            message=body.message,
            locale=locale,
            prior_report=effective_prior_report,
            thread_turns=body.thread_turns,
            thread_history=history_turns if is_followup is not False else None,
            standalone_query=standalone_query if is_followup is True else None,
            is_followup=is_followup,
            is_diagnostic=diagnostic,
            previous_attempt=body.previous_attempt,
            reference_date=ref_date,
            glossary_sql_hints=settings.glossary_sql_hints,
        )

    prompt_tokens: int | None = None
    cached_tokens: int | None = None
    cache_hit_ratio: float | None = None
    ast_retried = False
    same_sql_retry = False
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
        "rewritten": rewritten,
        "is_followup": is_followup,
        "rewrite_fallback": rewrite_fallback,
        "rewrite_latency_ms": rewrite_latency_ms,
        "carry_over_tables_n": len(carry_over_tables),
        "is_diagnostic": diagnostic,
        "mode": client.name,
        "model": None,
        "intent": None,
        "has_prior_report": effective_prior_report is not None,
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
        "ast_retry_code": None,
        "ast_retry_reason": None,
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

    def _call(
        prompt_messages: list[Message],
        *,
        escalate_thinking: bool = False,
    ) -> tuple[Completion, _MentionAnswer]:
        if retry_thinking or escalate_thinking:
            comp = client.complete(
                prompt_messages,
                json_mode=True,
                timeout_s=settings.llm_timeout_s,
                thinking="on",
                thinking_budget=settings.llm_thinking_retry_budget,
            )
        else:
            comp = client.complete(
                prompt_messages,
                json_mode=True,
                timeout_s=settings.llm_timeout_s,
                thinking="off" if small_talk else None,
                max_tokens=200 if small_talk else None,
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
            if effective_prior_report is None:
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
                    rewritten=rewritten,
                    is_followup=is_followup,
                    is_diagnostic=diagnostic,
                    rewrite_fallback=rewrite_fallback,
                    standalone_query=standalone_query,
                    rewrite_keywords=rewrite_keywords,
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
                rewritten=rewritten,
                is_followup=is_followup,
                is_diagnostic=diagnostic,
                rewrite_fallback=rewrite_fallback,
                standalone_query=standalone_query,
                rewrite_keywords=rewrite_keywords,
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
                prior_sql=effective_prior_report.sql if effective_prior_report is not None else None,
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
                rewritten=rewritten,
                is_followup=is_followup,
                is_diagnostic=diagnostic,
                rewrite_fallback=rewrite_fallback,
                standalone_query=standalone_query,
                rewrite_keywords=rewrite_keywords,
                latency_ms=latency_ms,
            )

        try:
            checked = _validate(answer.sql or "")
        except GuardError as exc:
            if not exc.retryable or is_retry:
                raise ApiError(exc.code, exc.message, body.request_id) from exc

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
            effective_prior_report is not None
            and not is_retry
            and not is_explicit_refresh(body.message)
            and is_effectively_same_sql(checked.sql, effective_prior_report.sql)
        ):
            same_sql_retry = True
            fields["same_sql_retry"] = True
            diag_escalate = bool(
                settings.llm_thinking_on_retry and settings.llm_thinking != "on"
            )
            diag_instruction = (
                "The SQL you generated repeats the prior published report (same query or alias-only rename). "
                "Do NOT repeat the prior summary query. Enrich or group the target segment using relevant "
                "dimension tables from the retrieved schema (e.g. product, category, customer, city, channel) "
                "and row-grain metrics. NEVER attach table-wide or period-wide scalar constants to every row "
                "via CROSS JOIN or uncorrelated scalar subqueries, include cancellation/return rates only if "
                "explicitly asked or varying per row, prefer weighted average (total amount / total quantity) "
                "over unweighted unit-price AVG, and round averages/rates with ROUND((...)::numeric, 2), "
                "using the same sql_query JSON shape."
            )
            diag_messages: list[Message] = [
                *messages,
                {"role": "assistant", "content": completion.text},
                {"role": "user", "content": diag_instruction},
            ]
            completion, answer = _call(diag_messages, escalate_thinking=diag_escalate)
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
            time_series_eligible=checked.time_series_eligible,
            primary_metric=checked.primary_metric,
            non_additive_columns=list(checked.non_additive_columns),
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
            rewritten=rewritten,
            is_followup=is_followup,
            is_diagnostic=diagnostic,
            rewrite_fallback=rewrite_fallback,
            standalone_query=standalone_query,
            rewrite_keywords=rewrite_keywords,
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
