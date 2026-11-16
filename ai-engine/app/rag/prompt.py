"""Flat-schema prompt builder (WEEK2.md Day 3, D-7).

The skeleton is English because 7B-class models follow English instructions more
reliably and Turkish costs ~1.5-2x tokens; only `explanation` follows the locale.
"""

from __future__ import annotations

import logging
from functools import lru_cache
from pathlib import Path
from typing import Final

from app.llm.base import Message
from app.schemas import PreviousAttempt

log = logging.getLogger(__name__)

SCHEMA_PATH: Final = Path(__file__).with_name("schema_prompt.md")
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
6. If a previous attempt is given, fix only the reported error and keep the rest of the query.
"""

_ANSWER_SHAPE: Final = """\
Reply shapes:
{"can_answer": true, "sql": "<single statement>", "explanation": "<one sentence>"}
{"can_answer": false, "reason": "SCHEMA_MISSING", "explanation": "<one sentence>"}
"""


@lru_cache(maxsize=1)
def load_schema(path: Path = SCHEMA_PATH) -> str:
    return path.read_text(encoding="utf-8").strip()


def build_messages(
    *,
    schema: str,
    question: str,
    locale: str,
    previous_attempt: PreviousAttempt | None,
) -> list[Message]:
    return [
        {"role": "system", "content": _system(schema, locale, previous_attempt)},
        {"role": "user", "content": question},
    ]


def _system(schema: str, locale: str, previous_attempt: PreviousAttempt | None) -> str:
    parts = [
        "You write PostgreSQL for a read-only analytics schema.\n",
        f"Schema:\n{schema.strip()}\n",
        _RULES,
        f"Write `explanation` in {_language(locale)}.\n",
        _ANSWER_SHAPE,
    ]
    if previous_attempt is not None:
        parts.append(
            "Previous attempt:\n"
            f"SQL: {previous_attempt.sql.strip()}\n"
            f"Error: {previous_attempt.error.strip()}\n"
        )
    return "\n".join(parts)


def _language(locale: str) -> str:
    name = LOCALE_NAMES.get(locale.lower())
    if name is None:
        # An unknown tag is a caller bug, not a reason to reject the question.
        log.warning("unknown locale %r, falling back to %s", locale, DEFAULT_LOCALE)
        return LOCALE_NAMES[DEFAULT_LOCALE]
    return name
