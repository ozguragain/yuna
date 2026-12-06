"""Prompt builder: dump text, glossary and few-shot, in that order.

The skeleton is English because 7B-class models follow English instructions more
reliably and Turkish costs ~1.5-2x tokens; only `explanation` follows the locale.
"""

from __future__ import annotations

import logging
from typing import Final

from app.llm.base import Message
from app.rag.glossary import Glossary
from app.rag.retriever import Retrieved
from app.rag.schema import Column, Dump, Table, render_table
from app.schemas import PreviousAttempt

log = logging.getLogger(__name__)

DEFAULT_LOCALE: Final = "tr"

# Only these get a language name; anything else falls back instead of failing the request.
LOCALE_NAMES: Final[dict[str, str]] = {"tr": "Turkish", "en": "English"}

_RULES: Final = """\
Rules:
1. Reply with exactly one JSON object and nothing around it.
2. The SQL must be a single statement starting with SELECT or WITH. Never INSERT, UPDATE, DELETE, or DDL.
3. Use unqualified table names (`orders`, not `public.orders`). search_path exposes the ai schema only, so a qualified name fails with permission denied.
4. If the question needs a column that is not listed above, set can_answer=false with reason SCHEMA_MISSING. Never invent a column or a value.
5. Use the date range the question states; never now() or CURRENT_DATE. The data is a fixed seed.
6. If the question compares or maximizes a measure (pay, wage, cost, score, rating) and no column listed above holds that measure, set can_answer=false with reason SCHEMA_MISSING. Never rank by a different column instead.
7. If a previous attempt is given, fix only the reported error and keep the rest of the query.
"""

_ANSWER_SHAPE: Final = """\
Reply shapes:
{"can_answer": true, "sql": "<single statement>", "explanation": "<one sentence>"}
{"can_answer": false, "reason": "SCHEMA_MISSING", "explanation": "<one sentence>"}
"""


def build_messages(
    *,
    dump: Dump,
    retrieved: Retrieved,
    glossary: Glossary,
    question: str,
    locale: str,
    previous_attempt: PreviousAttempt | None,
) -> list[Message]:
    selected = [table for name in retrieved.tables if (table := dump.table(name)) is not None]
    return [
        {"role": "system", "content": _system(dump, selected, retrieved, glossary, locale, previous_attempt)},
        {"role": "user", "content": question},
    ]


def _system(
    dump: Dump,
    selected: list[Table],
    retrieved: Retrieved,
    glossary: Glossary,
    locale: str,
    previous_attempt: PreviousAttempt | None,
) -> str:
    parts: list[str] = [
        "You write PostgreSQL for a read-only analytics schema.\n",
        f"Schema: {len(selected)} of {len(dump.tables)} tables. Only the tables below "
        "exist; any other table name is unavailable.\n",
        "\n\n".join(render_table(table) for table in selected) + "\n",
    ]
    hints = _date_hints(selected)
    if hints:
        parts.append("\n".join(hints) + "\n")
    if retrieved.glossary:
        parts.append(
            "Turkish business terms:\n"
            + "\n".join(f"- {term}: {glossary.definition(term)}" for term in retrieved.glossary)
            + "\n"
        )
    if retrieved.example_docs:
        parts.append("Examples:\n\n" + "\n\n".join(retrieved.example_docs) + "\n")
    parts.extend(
        [
            _RULES,
            f"Write `explanation` in {_language(locale)}.\n",
            _ANSWER_SHAPE,
        ]
    )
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
