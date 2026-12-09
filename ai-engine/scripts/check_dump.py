#!/usr/bin/env python3
"""Fail when data/schema_dump.json drifts from the ai views.

Reads SQL files only: the engine never talks to Postgres. Counts are derived from
the dump, never hardcoded, so growing the schema does not turn this red.
"""

from __future__ import annotations

import argparse
import datetime as dt
import re
import sys
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(REPO_ROOT / "ai-engine"))

from app.rag.schema import CONTRACT_VERSION, Dump, DumpError, load_dump  # noqa: E402

DEFAULT_DUMP = REPO_ROOT / "data/schema_dump.json"
DEFAULT_SCHEMA = REPO_ROOT / "infra/postgres/01_schema.sql"
DEFAULT_VIEWS = REPO_ROOT / "infra/postgres/03_ai_views.sql"

_TABLE_RE = re.compile(r"create\s+table\s+(?:if\s+not\s+exists\s+)?(\w+)\s*\((.*?)\n\);", re.S | re.I)
_VIEW_RE = re.compile(r"create\s+or\s+replace\s+view\s+ai\.(\w+)\s+as\s+(.*?);", re.S | re.I)
_NOT_A_COLUMN = ("constraint", "primary", "unique", "check", "foreign")
_FINGERPRINT_RE = re.compile(r"^sha256:[0-9a-f]{64}$")


def _strip_comments(sql: str) -> str:
    # Comments carry commas and parens; the naive split would read them as columns.
    return re.sub(r"--[^\n]*", "", sql)


def _split_top_level(body: str) -> list[str]:
    parts: list[str] = []
    depth = 0
    current: list[str] = []
    for char in body:
        if char == "(":
            depth += 1
        elif char == ")":
            depth -= 1
        if char == "," and depth == 0:
            parts.append("".join(current))
            current = []
        else:
            current.append(char)
    parts.append("".join(current))
    return [part.strip() for part in parts if part.strip()]


def base_tables(sql: str) -> dict[str, list[str]]:
    tables: dict[str, list[str]] = {}
    for match in _TABLE_RE.finditer(_strip_comments(sql)):
        columns = []
        for part in _split_top_level(match.group(2)):
            head = part.split()[0].lower()
            if head in _NOT_A_COLUMN:
                continue
            if not re.fullmatch(r"[a-z_][a-z0-9_]*", head):
                raise RuntimeError(f"cannot parse columns of {match.group(1)}: {part[:60]!r}")
            columns.append(head)
        tables[match.group(1).lower()] = columns
    return tables


def ai_views(sql: str, base: dict[str, list[str]]) -> dict[str, list[str]]:
    views: dict[str, list[str]] = {}
    for match in _VIEW_RE.finditer(sql):
        name = match.group(1).lower()
        body = " ".join(match.group(2).split())
        # SELECT * expands at view creation, so the exposed set is the base table's.
        star = re.fullmatch(r"select\s+\*\s+from\s+(?:public\.)?(\w+)", body, re.I)
        if star:
            views[name] = list(base[star.group(1).lower()])
            continue
        select_list = re.sub(
            r"^select\s+", "", re.split(r"\bfrom\b", body, maxsplit=1, flags=re.I)[0], flags=re.I
        )
        views[name] = [part.split()[-1].lower() for part in _split_top_level(select_list)]
    return views


def check(dump: Dump, schema_sql: str, views_sql: str) -> list[str]:
    problems: list[str] = []
    base = base_tables(schema_sql)
    if not base:
        return ["01_schema.sql: no tables parsed"]
    views = ai_views(views_sql, base)
    if not views:
        return ["03_ai_views.sql: no ai views parsed"]

    if dump.version != CONTRACT_VERSION:
        problems.append(f"version: {dump.version}, want {CONTRACT_VERSION}")
    if not _FINGERPRINT_RE.match(dump.fingerprint):
        problems.append(f"fingerprint: {dump.fingerprint!r} is not sha256:<64 hex>")
    if dump.source.schema_name != "ai":
        problems.append(f"source.schema: {dump.source.schema_name!r}, want 'ai'")
    if dump.source.tool != "schemadump":
        problems.append(f"source.tool: {dump.source.tool!r}, want 'schemadump'")
    try:
        dt.datetime.fromisoformat(dump.generated_at.replace("Z", "+00:00"))
    except ValueError:
        problems.append(f"generated_at: {dump.generated_at!r} is not RFC3339")

    for table in dump.tables:
        for column in table.columns:
            # A primary key is NOT NULL; a dump saying otherwise read attnotnull backwards.
            if column.pk and column.nullable:
                problems.append(f"{table.name}.{column.name}: primary key marked nullable")

    dumped = {table.name: [column.name for column in table.columns] for table in dump.tables}
    for name in sorted(set(views) - set(dumped)):
        problems.append(f"missing from dump: {name}")
    for name in sorted(set(dumped) - set(views)):
        problems.append(f"not an ai view: {name}")
    for name in sorted(set(views) & set(dumped)):
        exposed, listed = set(views[name]), set(dumped[name])
        if not listed:
            problems.append(f"{name}: no columns")
        for column in sorted(exposed - listed):
            problems.append(f"{name}: view column missing from dump: {column}")
        for column in sorted(listed - exposed):
            problems.append(f"{name}: dump column not in view: {column}")

    # Hidden from every view, so they must not appear anywhere in the dump.
    exposed_names = {column for columns in views.values() for column in columns}
    hidden = {column for columns in base.values() for column in columns} - exposed_names
    for column in sorted(hidden):
        if any(column in columns for columns in dumped.values()):
            problems.append(f"dump leaks hidden column: {column}")

    return problems


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--dump", type=Path, default=DEFAULT_DUMP)
    parser.add_argument("--schema", type=Path, default=DEFAULT_SCHEMA)
    parser.add_argument("--views", type=Path, default=DEFAULT_VIEWS)
    parser.add_argument("--overlay", type=Path, default=None, help="optional additive overlay SQL")
    args = parser.parse_args(argv)

    try:
        dump = load_dump(args.dump)
    except DumpError as exc:
        print(f"FAIL: {exc}", file=sys.stderr)
        return 1

    schema_sql = args.schema.read_text(encoding="utf-8")
    views_sql = args.views.read_text(encoding="utf-8")
    if args.overlay is not None:
        overlay_sql = args.overlay.read_text(encoding="utf-8")
        schema_sql += "\n" + overlay_sql
        views_sql += "\n" + overlay_sql

    problems = check(dump, schema_sql, views_sql)
    if problems:
        print(f"FAIL: {args.dump.relative_to(REPO_ROOT)} is out of sync", file=sys.stderr)
        for problem in problems:
            print(f"  - {problem}", file=sys.stderr)
        return 1

    columns = sum(len(table.columns) for table in dump.tables)
    print(
        f"OK: {len(dump.tables)} tables, {columns} columns, "
        f"{dump.fingerprint[:19]}…, generated {dump.generated_at}"
    )
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
