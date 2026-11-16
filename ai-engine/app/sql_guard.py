"""Shape-only SQL check (WEEK2.md Day 3).

This is not a policy layer: permissions live in Postgres, so a column whitelist here
would be a second source of truth that drifts. Only malformed model output is rejected.
"""

from __future__ import annotations

import re
from typing import Final

from app.api.errors import ApiError

_STATEMENT_START: Final = re.compile(r"^(?:WITH|SELECT)\b", re.IGNORECASE)


def check_sql(raw: str) -> str:
    """Return the cleaned statement or raise INVALID_OUTPUT (502)."""
    sql = _strip_fence(raw)
    if sql.endswith(";"):
        sql = sql[:-1].rstrip()
    if not sql:
        raise ApiError("INVALID_OUTPUT", "output is empty")
    # A trailing semicolon is allowed, an embedded one never is. Comments that
    # contain ';' are rejected too: parsing SQL to tell them apart is the DB's job.
    if ";" in sql:
        raise ApiError("INVALID_OUTPUT", "output has more than one statement")
    if not _STATEMENT_START.match(sql):
        raise ApiError("INVALID_OUTPUT", "output is not a single SELECT or WITH statement")
    return sql


def _strip_fence(raw: str) -> str:
    # Models wrap SQL in a markdown fence even under json_mode; strip it instead of
    # rejecting, otherwise every second answer costs a retry.
    text = raw.strip()
    if text.startswith("```"):
        _, _, text = text.partition("\n")
    if "```" in text:
        text = text.rsplit("```", 1)[0]
    return text.strip()
