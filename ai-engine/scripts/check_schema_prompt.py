#!/usr/bin/env python3
"""Fail when schema_prompt.md drifts from the ai views (WEEK2.md D-6).

Reads SQL files only: the engine never talks to Postgres (plan.md invariant).
"""

from __future__ import annotations

import argparse
import re
import sys
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[2]
DEFAULT_SCHEMA = REPO_ROOT / "infra/postgres/01_schema.sql"
DEFAULT_VIEWS = REPO_ROOT / "infra/postgres/03_ai_views.sql"
DEFAULT_PROMPT = REPO_ROOT / "ai-engine/app/rag/schema_prompt.md"

_TABLE_RE = re.compile(r"create\s+table\s+(\w+)\s*\((.*?)\n\);", re.S | re.I)
_VIEW_RE = re.compile(r"create\s+or\s+replace\s+view\s+ai\.(\w+)\s+as\s+(.*?);", re.S | re.I)
_SECTION_RE = re.compile(r"^##\s+(\w+)\s+\((\d+)\s+columns?\)\s*$", re.M)
_COLUMN_RE = re.compile(r"^-\s+(\w+)\s+\(", re.M)

# Table-level clauses that share the column list but name no column.
_NOT_A_COLUMN = ("constraint", "primary", "unique", "check", "foreign")


def _strip_comments(sql: str) -> str:
    # Comments carry commas and parens ("-- sabit seed, now() yok"); the naive split
    # reads them as column definitions.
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
        select_list = re.sub(r"^select\s+", "", re.split(r"\bfrom\b", body, maxsplit=1, flags=re.I)[0], flags=re.I)
        views[name] = [part.split()[-1].lower() for part in _split_top_level(select_list)]
    return views


def prompt_sections(text: str) -> tuple[dict[str, list[str]], list[str]]:
    sections: dict[str, list[str]] = {}
    problems: list[str] = []
    matches = list(_SECTION_RE.finditer(text))
    for index, match in enumerate(matches):
        end = matches[index + 1].start() if index + 1 < len(matches) else len(text)
        columns = [column.lower() for column in _COLUMN_RE.findall(text[match.end():end])]
        declared = int(match.group(2))
        if declared != len(columns):
            problems.append(
                f"{match.group(1)}: header says {declared} columns, lists {len(columns)}"
            )
        sections[match.group(1).lower()] = columns
    return sections, problems


def check(schema_sql: str, views_sql: str, prompt: str) -> list[str]:
    base = base_tables(schema_sql)
    if not base:
        return ["01_schema.sql: no tables parsed"]

    views = ai_views(views_sql, base)
    if not views:
        return ["03_ai_views.sql: no ai views parsed"]

    sections, problems = prompt_sections(prompt)

    for name in sorted(set(views) - set(sections)):
        problems.append(f"missing from prompt: {name}")
    for name in sorted(set(sections) - set(views)):
        problems.append(f"not an ai view: {name}")

    for name in sorted(set(views) & set(sections)):
        exposed, listed = set(views[name]), set(sections[name])
        for column in sorted(exposed - listed):
            problems.append(f"{name}: view column missing from prompt: {column}")
        for column in sorted(listed - exposed):
            problems.append(f"{name}: prompt column not in view: {column}")

    # Names hidden from every view: the prompt must not mention them at all.
    exposed_names = {column for columns in views.values() for column in columns}
    hidden = {column for columns in base.values() for column in columns} - exposed_names
    for column in sorted(hidden):
        if re.search(rf"(?<![A-Za-z0-9_]){re.escape(column)}(?![A-Za-z0-9_])", prompt):
            problems.append(f"prompt leaks hidden column: {column}")

    return problems


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--schema", type=Path, default=DEFAULT_SCHEMA)
    parser.add_argument("--views", type=Path, default=DEFAULT_VIEWS)
    parser.add_argument("--prompt", type=Path, default=DEFAULT_PROMPT)
    args = parser.parse_args(argv)

    problems = check(
        args.schema.read_text(encoding="utf-8"),
        args.views.read_text(encoding="utf-8"),
        args.prompt.read_text(encoding="utf-8"),
    )
    if problems:
        print("FAIL: schema_prompt.md is out of sync", file=sys.stderr)
        for problem in problems:
            print(f"  - {problem}", file=sys.stderr)
        return 1

    views = ai_views(args.views.read_text(encoding="utf-8"), base_tables(args.schema.read_text(encoding="utf-8")))
    print(f"OK: {len(views)} views, {sum(len(c) for c in views.values())} columns match")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
