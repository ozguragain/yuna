"""Prompt builder: KV-cache-friendly static prefix followed by dynamic suffix.

Static prefix (cache region):
    role + rules + answer shape + language + canonical glossary + canonical tables + date hints
Dynamic suffix (after cache boundary):
    Today is YYYY-MM-DD (Europe/Istanbul) + dynamic few-shot examples + previous attempt

The skeleton is English because 7B-class models follow English instructions more
reliably and Turkish costs ~1.5-2x tokens; only `explanation` follows the locale.
"""

from __future__ import annotations

import hashlib
import logging
from datetime import date, datetime
from typing import Final
from zoneinfo import ZoneInfo

from app.llm.base import Message
from app.rag.glossary import Glossary
from app.rag.retriever import Retrieved
from app.rag.schema import Column, Dump, Table, render_table
from app.schemas import PreviousAttempt

log = logging.getLogger(__name__)

DEFAULT_LOCALE: Final = "tr"
ISTANBUL_TZ: Final = ZoneInfo("Europe/Istanbul")

# Only these get a language name; anything else falls back instead of failing the request.
LOCALE_NAMES: Final[dict[str, str]] = {"tr": "Turkish", "en": "English"}

_ROLE: Final = "You write PostgreSQL for a read-only analytics schema.\n"

_RULES: Final = """\
Rules:
1. Reply with exactly one JSON object and nothing around it.
2. The SQL must be a single statement starting with SELECT or WITH. Never INSERT, UPDATE, DELETE, or DDL.
3. Use unqualified table names (`orders`, not `public.orders`). search_path exposes the ai schema only, so a qualified name fails with permission denied.
4. Reject non-analytics messages: if the input is a greeting, small talk, personal statement/feeling, joke, or general chat not asking about company data or the tables below (e.g. "Merhaba", "Hi", "Hello", "Nasılsın?", "How are you?", "Bugün çok mutluyum", "Teşekkürler"), ALWAYS set can_answer=false with reason OUT_OF_SCOPE and a polite one-sentence note that you only answer company data analytics questions. Never invent a default or fallback query (such as COUNT(*) on customers or orders) for non-data messages.
5. Counting rows or entities ("how many ...", "kaç ... var", total count) and broad business performance questions ("satışlarımız nasıl gidiyor?") ARE answerable against the matching tables; NEVER set can_answer=false for a counting question just because there is no count column. Set can_answer=false with reason SCHEMA_MISSING when a data question needs a specific attribute or measure not listed below. Never invent a column or a value.
6. Filter date and timestamp intervals with explicit half-open DATE literals (>= DATE 'YYYY-MM-DD' AND < DATE 'YYYY-MM-DD'), never BETWEEN, now(), or CURRENT_DATE. Resolve relative dates (this month, last month, this quarter, last 30 days, this year) from Today below.
7. If the question compares or maximizes a measure (pay, wage, cost, score, rating) and no column listed below holds that measure, set can_answer=false with reason SCHEMA_MISSING. Never rank by a different column instead.
8. When aggregating financial or volume metrics on transactional tables that expose lifecycle status values, exclude cancelled, failed, or voided states unless the question asks for them, and note that filter in `explanation`.
9. If the question includes extra attributes or [REDACTED_*] placeholders alongside a valid identifying column present in the schema, filter by the valid schema column instead of rejecting.
10. If a previous attempt is given, fix only the reported error and keep the rest of the query.
"""

_ANSWER_SHAPE: Final = """\
Reply shapes:
{"can_answer": true, "sql": "<single statement>", "explanation": "<one sentence>"}
{"can_answer": false, "reason": "SCHEMA_MISSING", "explanation": "<one sentence>"}
{"can_answer": false, "reason": "OUT_OF_SCOPE", "explanation": "<one sentence>"}
"""


def resolve_reference_date(reference_date: date | None = None) -> date:
    """Return the configured reference date or today's date in Europe/Istanbul."""
    return reference_date or datetime.now(ISTANBUL_TZ).date()


def prompt_version(glossary: Glossary, *, glossary_sql_hints: bool = False) -> str:
    """Stable 12-hex fingerprint of static prompt rules + canonical glossary."""
    hasher = hashlib.sha256()
    hasher.update(_ROLE.encode("utf-8"))
    hasher.update(_RULES.encode("utf-8"))
    hasher.update(_ANSWER_SHAPE.encode("utf-8"))
    hasher.update(f"sql_hints={int(glossary_sql_hints)}\n".encode("utf-8"))
    for entry in sorted(glossary.terms, key=lambda item: item.term):
        line = f"{entry.lang}|{entry.term}|{entry.definition}"
        if glossary_sql_hints and entry.sql_hint:
            line += f"|{entry.sql_hint}"
        hasher.update((line + "\n").encode("utf-8"))
    return hasher.hexdigest()[:12]


def build_messages(
    *,
    dump: Dump,
    retrieved: Retrieved,
    glossary: Glossary,
    question: str,
    locale: str,
    previous_attempt: PreviousAttempt | None,
    reference_date: date | None = None,
    glossary_sql_hints: bool = False,
) -> list[Message]:
    selected = sorted(
        (table for name in retrieved.tables if (table := dump.table(name)) is not None),
        key=lambda table: table.name,
    )
    ref_date = resolve_reference_date(reference_date)
    return [
        {
            "role": "system",
            "content": _system(
                dump,
                selected,
                retrieved,
                glossary,
                locale,
                previous_attempt,
                ref_date=ref_date,
                glossary_sql_hints=glossary_sql_hints,
            ),
        },
        {"role": "user", "content": question},
    ]


def _system(
    dump: Dump,
    selected: list[Table],
    retrieved: Retrieved,
    glossary: Glossary,
    locale: str,
    previous_attempt: PreviousAttempt | None,
    *,
    ref_date: date,
    glossary_sql_hints: bool,
) -> str:
    # 1. Static prefix (KV/prefix cache region): rules, shape, language, canonical glossary,
    #    canonical (alphabetical) tables, and deterministic date hints.
    parts: list[str] = [
        _ROLE,
        _RULES,
        _ANSWER_SHAPE,
        f"Write `explanation` in {_language(locale)}.\n",
    ]
    if retrieved.glossary:
        lines: list[str] = []
        for term in sorted(retrieved.glossary):
            line = f"- {term}: {glossary.definition(term)}"
            if glossary_sql_hints:
                hint = glossary.sql_hint(term)
                if hint:
                    line += f" (SQL hint: {hint})"
            lines.append(line)
        parts.append("Turkish business terms:\n" + "\n".join(lines) + "\n")

    parts.extend(
        [
            f"Schema: {len(selected)} of {len(dump.tables)} tables. Only the tables below "
            "exist; any other table name is unavailable.\n",
            "\n\n".join(render_table(table) for table in selected) + "\n",
        ]
    )
    hints = _date_hints(selected)
    if hints:
        parts.append("\n".join(hints) + "\n")

    # 2. Dynamic suffix (after cache boundary): reference date, dynamic few-shot, retry error.
    parts.append(f"Today is {ref_date.isoformat()} (Europe/Istanbul).\n")
    if retrieved.example_docs:
        parts.append("Examples:\n\n" + "\n\n".join(retrieved.example_docs) + "\n")
    if previous_attempt is not None:
        parts.append(
            "Previous attempt:\n"
            f"SQL: {previous_attempt.sql.strip()}\n"
            f"Error: {previous_attempt.error.strip()}\n"
        )
    return "\n".join(parts)


def _date_hints(selected: list[Table]) -> list[str]:
    """Say where the date column is, when the table asked about has none.

    Derived from the dump so a new table cannot be forgotten; the flat baseline
    lost two questions to a missing join, not to a missing column.
    """
    hints: list[str] = []
    for table in selected:
        if any(_is_date(column) for column in table.columns):
            continue
        parents = _dated_parents(table, selected)
        if parents:
            hints.append(
                f"{table.name} has no date column; filter dates on {parents[0]}."
            )
    return hints


def _is_date(column: Column) -> bool:
    return column.type.startswith(("date", "timestamp"))


def _dated_parents(table: Table, selected: list[Table]) -> list[str]:
    by_name = {candidate.name: candidate for candidate in selected}
    found: list[str] = []
    for column in table.columns:
        if column.fk is None or column.fk.table in found:
            continue
        parent = by_name.get(column.fk.table)
        if parent is not None and any(_is_date(candidate) for candidate in parent.columns):
            found.append(parent.name)
    return found


def _language(locale: str) -> str:
    name = LOCALE_NAMES.get(locale.lower())
    if name is None:
        # An unknown tag is a caller bug, not a reason to reject the question.
        log.warning("unknown locale %r, falling back to %s", locale, DEFAULT_LOCALE)
        return LOCALE_NAMES[DEFAULT_LOCALE]
    return name
