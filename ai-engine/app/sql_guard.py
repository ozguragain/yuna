"""Shape and identifier check on the model's SQL.

This is not a policy layer: permissions live in Postgres, so rejecting a column
here would be a second source of truth that drifts. What it does catch is the one
failure the flat baseline kept producing — a plausible column name that no table
has — and it catches it on the parse tree, not on a regex over string literals.
"""

from __future__ import annotations

import sqlglot
from sqlglot import exp
from sqlglot.errors import ParseError

from app.api.errors import ApiError
from app.rag.schema import Dump
from typing import Final

DIALECT: Final = "postgres"


class Checked:
    __slots__ = ("sql", "unknown")

    def __init__(self, sql: str, unknown: list[str]) -> None:
        self.sql = sql
        self.unknown = unknown


def check_sql(raw: str, *, dump: Dump | None = None, mode: str = "off") -> Checked:
    """Return the cleaned statement plus unknown identifiers, or raise INVALID_OUTPUT."""
    sql = _strip_fence(raw)
    if not sql:
        raise ApiError("INVALID_OUTPUT", "output is empty")
    try:
        statements = [s for s in sqlglot.parse(sql, dialect=DIALECT) if s is not None]
    except ParseError:
        # The parser message quotes the statement; keep the model's text off the wire.
        raise ApiError("INVALID_OUTPUT", "output is not valid SQL") from None
    if len(statements) != 1:
        raise ApiError("INVALID_OUTPUT", "output has more than one statement")
    tree = statements[0]
    if not isinstance(tree, exp.Query):
        raise ApiError("INVALID_OUTPUT", "output is not a single SELECT or WITH statement")

    unknown = _unknown(tree, dump) if dump is not None and mode != "off" else []
    if unknown and mode == "enforce":
        raise ApiError("INVALID_OUTPUT", f"unknown identifier: {', '.join(unknown[:3])}")
    return Checked(sql=sql.rstrip().rstrip(";").rstrip(), unknown=unknown)


def _unknown(tree: exp.Expression, dump: Dump) -> list[str]:
    known = {table.name: table for table in dump.tables}
    ctes = {cte.alias_or_name for cte in tree.find_all(exp.CTE)}
    aliases: dict[str, str] = {}
    unknown: list[str] = []

    for table in tree.find_all(exp.Table):
        name = table.name
        if name in ctes:
            continue
        if name not in known:
            unknown.append(name)
            continue
        aliases[table.alias_or_name] = name
        aliases.setdefault(name, name)

    columns = {name: {c.name for c in table.columns} for name, table in known.items()}
    for column in tree.find_all(exp.Column):
        qualifier = column.table
        if qualifier:
            target = aliases.get(qualifier)
            # A qualifier that resolves to nothing is a hallucinated alias.
            if target is None:
                unknown.append(qualifier)
            elif column.name not in columns[target]:
                unknown.append(f"{qualifier}.{column.name}")
        elif not any(column.name in names for names in columns.values()):
            unknown.append(column.name)
    return list(dict.fromkeys(unknown))


def _strip_fence(raw: str) -> str:
    # Models wrap SQL in a markdown fence even under json_mode; strip it instead of
    # rejecting, otherwise every second answer costs a retry.
    text = raw.strip()
    if text.startswith("```"):
        _, _, text = text.partition("\n")
    if "```" in text:
        text = text.rsplit("```", 1)[0]
    # Trailing semicolons are noise, not a second statement: sqlglot drops the empty
    # ones anyway, so stripping them keeps the returned text equal to what parsed.
    return text.strip().rstrip(";").rstrip()
