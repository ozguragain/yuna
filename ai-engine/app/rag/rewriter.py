"""Contextual Query Rewriter for multi-turn Slack threads (pre-retrieval).

Runs strictly AFTER Go PII redaction and BEFORE Chroma+BM25 retrieval, ONLY when
the thread has prior compressed SQL turns. Uses a single structured-JSON call
(`temperature=0`, `thinking="off"`) with compressed `(user_query, executed_sql,
used_tables)` history and degrades safely to fallback on any timeout/error.
"""

from __future__ import annotations

import json
import logging
import time
from collections.abc import Sequence
from dataclasses import dataclass
from datetime import date
from typing import Any, Final

from app.llm.base import LLMClient, LLMError, Message
from app.schemas import ThreadSQLTurn

log = logging.getLogger(__name__)

MAX_HISTORY_TURNS: Final = 3
MAX_SQL_CHARS: Final = 1200
MAX_STANDALONE_CHARS: Final = 1000
MAX_KEYWORDS: Final = 12
MAX_KEYWORD_CHARS: Final = 64

_REWRITER_SYSTEM_PROMPT: Final = """\
Conversational query rewriter for a multilingual enterprise analytics SQL assistant.
You receive:
1. Today's date (Europe/Istanbul).
2. The last 1-3 compressed turns from the SAME thread: each has (user_query, executed_sql, used_tables).
3. The user's latest message (already PII-redacted).

Output ONE JSON object and nothing else:
{"is_followup": true|false, "is_diagnostic": true|false, "standalone_query": "<self-contained query>", "keywords": ["<term>", ...]}

Rules:
1. Classify `is_followup`:
   - `true` if the latest message depends on prior turns (pronouns like "it/them/those/bunu/bunları/das", ellipsis like "what about last month?", "break it down by city", "peki geçen ay için?", "und für letzten Monat?", "top 3 only", "why did it drop?", "compare with April").
   - `false` if the latest message starts a completely unrelated topic/domain in the same thread (e.g. prior turn was product sales, new message asks about current warehouse stock or employee count). When `false`, NEVER leak terms, dates, or tables from prior turns into `standalone_query` or `keywords`.
2. Classify `is_diagnostic`:
   - `true` ONLY when `is_followup` is `true` AND the user asks WHY something happened or investigates a drop/spike/anomaly/root cause in ANY language (e.g. "why are sales low?", "neden düşük?", "warum sind die Verkäufe gesunken?", "pourquoi...", "¿por qué..."). Otherwise `false`.
3. Target language fidelity (CRITICAL):
   - ALWAYS write `standalone_query` strictly in the language of the LATEST user message, even if earlier turns in the thread were in a different language (e.g., Turn 1 Turkish -> Turn 2 English => `standalone_query` MUST be English; Turn 1 English -> Turn 2 German => MUST be German).
   - Resolve pronouns and ellipsis into a clean, self-contained query without translating away from the user's latest language.
4. Anchor-date resolution (CRITICAL):
   - If `is_followup` is `true` and the prior `executed_sql` has an explicit date/year filter (e.g. `2025-01-01` to `2025-02-01`), resolve incomplete or relative dates ("what about last month?", "peki geçen ay?", "und im Februar?", "compare with April") relative to that ACTIVE PERIOD in the prior SQL (e.g. prior = Jan 2025 -> "last month" = Dec 2024; "January sales" = Jan 2025), NOT Today's year.
   - Use Today's date ONLY when the user explicitly asks for "today / this month / this year / last 30 days / bugün / bu ay" or when no date filter exists in prior turns.
5. Metric and unit continuity (CRITICAL):
   - Inspect the prior `executed_sql`'s metric/aggregation: e.g. `SUM(oi.quantity)` = units sold / sales quantity, `SUM(o.total_amount)` or `SUM(oi.quantity * oi.unit_price)` = revenue / sales amount, `COUNT(DISTINCT o.id)` = order count.
   - Unless the user explicitly asks to switch metrics (e.g. "by revenue", "ciro bazında", "nach Umsatz"), ALWAYS preserve the active metric/unit in `standalone_query` (in the user's language) so retrieval keeps the right tables (e.g. keep units sold / `order_items` instead of drifting to revenue).
6. Non-SQL / meta preservation:
   - If the user asks to explain the prior SQL, summarize the current table, or sends small talk, keep `standalone_query` faithful to that intent without inventing new SQL filters or metrics.
7. `keywords`: 2 to 8 concise retrieval terms in the user's language PLUS concise English schema concepts when different (e.g. ["city", "customer", "quantity", "order_items", "2025-01"]) so BM25/schema retrieval matches English table/column names across all languages.
"""


@dataclass(frozen=True, slots=True)
class RewriteResult:
    is_followup: bool
    standalone_query: str
    keywords: tuple[str, ...]
    is_diagnostic: bool = False
    fallback: bool = False
    latency_ms: int = 0
    prompt_tokens: int | None = None
    cached_tokens: int | None = None


def build_rewrite_messages(
    *,
    message: str,
    history: Sequence[ThreadSQLTurn],
    reference_date: date,
) -> list[Message]:
    """Build compact prompt carrying only compressed (question, sql, tables) history."""
    trimmed = list(history)[-MAX_HISTORY_TURNS:]
    lines = [
        f"Today is {reference_date.isoformat()} (Europe/Istanbul).",
        "Compressed thread history (oldest to newest, metadata only):",
    ]
    for idx, turn in enumerate(trimmed, 1):
        tables = ", ".join(turn.tables) if turn.tables else "(unknown)"
        sql_compact = " ".join(turn.sql.split())
        if len(sql_compact) > MAX_SQL_CHARS:
            sql_compact = sql_compact[: MAX_SQL_CHARS - 1] + "…"
        lines.append(
            f"Turn {idx}:\n"
            f"  user_query: {turn.question.strip()}\n"
            f"  used_tables: {tables}\n"
            f"  executed_sql: {sql_compact}"
        )
    lines.append(f"\nLatest user message:\n{message.strip()}")
    return [
        {"role": "system", "content": _REWRITER_SYSTEM_PROMPT},
        {"role": "user", "content": "\n".join(lines)},
    ]


def _fallback_query(message: str, history: Sequence[ThreadSQLTurn]) -> str:
    msg = message.strip()
    if history:
        prev_q = history[-1].question.strip()
        if prev_q and prev_q.lower() != msg.lower():
            return f"{msg}\n{prev_q}"
    return msg


def _strip_json_fence(raw: str) -> str:
    text = raw.strip()
    if text.startswith("```"):
        _, _, text = text.partition("\n")
    if "```" in text:
        text = text.rsplit("```", 1)[0]
    return text.strip()


def _parse_rewrite(raw: str) -> tuple[bool, bool, str, tuple[str, ...]]:
    payload: Any = json.loads(_strip_json_fence(raw))
    if not isinstance(payload, dict):
        raise ValueError("rewrite output is not a JSON object")

    is_followup = payload.get("is_followup")
    if not isinstance(is_followup, bool):
        raise ValueError("rewrite output missing boolean is_followup")

    raw_diag = payload.get("is_diagnostic", False)
    if not isinstance(raw_diag, bool):
        raw_diag = False
    is_diagnostic = bool(is_followup and raw_diag)

    standalone = payload.get("standalone_query")
    if not isinstance(standalone, str) or not standalone.strip():
        raise ValueError("rewrite output missing non-empty standalone_query")
    standalone_clean = " ".join(standalone.strip().split())[:MAX_STANDALONE_CHARS]

    raw_keywords = payload.get("keywords", [])
    if raw_keywords is None:
        raw_keywords = []
    if not isinstance(raw_keywords, list):
        raise ValueError("rewrite output keywords must be a list")

    keywords: list[str] = []
    seen: set[str] = set()
    for item in raw_keywords:
        if not isinstance(item, str):
            continue
        cleaned = " ".join(item.strip().split())[:MAX_KEYWORD_CHARS]
        key = cleaned.lower()
        if cleaned and key not in seen:
            seen.add(key)
            keywords.append(cleaned)
        if len(keywords) >= MAX_KEYWORDS:
            break

    return is_followup, is_diagnostic, standalone_clean, tuple(keywords)


def rewrite_followup(
    *,
    client: LLMClient,
    message: str,
    history: Sequence[ThreadSQLTurn],
    reference_date: date,
    timeout_s: float,
    max_tokens: int = 256,
    model: str | None = None,
) -> RewriteResult:
    """Rewrite a threaded follow-up into a standalone retrieval query with safe fallback."""
    started = time.perf_counter()
    messages = build_rewrite_messages(
        message=message,
        history=history,
        reference_date=reference_date,
    )
    target_model = model.strip() if isinstance(model, str) and model.strip() else None

    try:
        comp = client.complete(
            messages,
            json_mode=True,
            timeout_s=timeout_s,
            thinking="off",
            max_tokens=max_tokens,
            model=target_model,
        )
        is_followup, is_diagnostic, standalone, keywords = _parse_rewrite(comp.text)
        latency_ms = int((time.perf_counter() - started) * 1000)
        return RewriteResult(
            is_followup=is_followup,
            is_diagnostic=is_diagnostic,
            standalone_query=standalone,
            keywords=keywords,
            fallback=False,
            latency_ms=latency_ms,
            prompt_tokens=comp.prompt_tokens,
            cached_tokens=comp.cached_tokens,
        )
    except (LLMError, json.JSONDecodeError, ValueError, TypeError) as exc:
        latency_ms = int((time.perf_counter() - started) * 1000)
        # Never log raw user text or SQL; only error class/reason.
        reason = exc.reason if isinstance(exc, LLMError) else type(exc).__name__
        log.warning("query rewriter fallback reason=%s latency_ms=%d", reason, latency_ms)
        return RewriteResult(
            is_followup=True,
            standalone_query=_fallback_query(message, history),
            keywords=(),
            fallback=True,
            latency_ms=latency_ms,
        )
