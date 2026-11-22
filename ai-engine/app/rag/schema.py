"""The dump contract shared with the Go `schemadump` tool.

The file is a catalog mirror: every field is something PostgreSQL knows. Derived
facts (does this table have a date column, which columns hold money) belong to the
prompt builder, so a producer change cannot silently change prompt semantics.
"""

from __future__ import annotations

import json
from pathlib import Path
from typing import Final

from pydantic import BaseModel, ConfigDict, Field, model_validator

CONTRACT_VERSION: Final = 1


class DumpError(Exception):
    """The file on disk does not honour the contract; boot must stop."""


class _Model(BaseModel):
    # extra="forbid" is what makes a producer adding a field a version bump, not a
    # silent contract drift.
    model_config = ConfigDict(extra="forbid", frozen=True)


class ForeignKey(_Model):
    table: str
    column: str


class Column(_Model):
    name: str
    type: str
    nullable: bool
    pk: bool = False
    fk: ForeignKey | None = None
    comment: str = ""


class Table(_Model):
    name: str
    comment: str = ""
    columns: list[Column]

    def column(self, name: str) -> Column | None:
        return next((c for c in self.columns if c.name == name), None)


class Source(_Model):
    model_config = ConfigDict(extra="forbid", frozen=True, populate_by_name=True)

    database: str
    schema_name: str = Field(default="", alias="schema")
    tool: str = ""


class Dump(_Model):
    version: int
    generated_at: str
    source: Source
    fingerprint: str
    tables: list[Table]

    @model_validator(mode="after")
    def _contract(self) -> Dump:
        if self.version != CONTRACT_VERSION:
            raise ValueError(f"version: {self.version}, expect {CONTRACT_VERSION}")
        names = [t.name for t in self.tables]
        duplicates = sorted({n for n in names if names.count(n) > 1})
        if duplicates:
            raise ValueError(f"tables: duplicate names {duplicates}")
        known = {t.name: t for t in self.tables}
        for table in self.tables:
            columns = [c.name for c in table.columns]
            if len(set(columns)) != len(columns):
                raise ValueError(f"{table.name}: duplicate column names")
            for column in table.columns:
                fk = column.fk
                if fk is None:
                    continue
                target = known.get(fk.table)
                if target is None:
                    raise ValueError(
                        f"{table.name}.{column.name}: fk target {fk.table} is not in the dump"
                    )
                if fk.column not in {c.name for c in target.columns}:
                    raise ValueError(
                        f"{table.name}.{column.name}: fk target {fk.table}.{fk.column} "
                        "is not a column of the dump"
                    )
        return self

    def table(self, name: str) -> Table | None:
        return next((t for t in self.tables if t.name == name), None)


def render_table(table: Table) -> str:
    """One table as the prompt and the index both see it: the same bytes."""
    lines = [f"{table.name} — {table.comment}" if table.comment else table.name]
    for column in table.columns:
        flags = []
        if column.pk:
            flags.append("pk")
        if not column.nullable:
            flags.append("not null")
        if column.fk is not None:
            flags.append(f"-> {column.fk.table}.{column.fk.column}")
        head = f"  {column.name} {column.type}"
        if flags:
            head += " " + " ".join(flags)
        if column.comment:
            head += f"  -- {column.comment}"
        lines.append(head)
    return "\n".join(lines)


def load_dump(path: Path) -> Dump:
    try:
        raw = json.loads(path.read_text())
    except FileNotFoundError:
        raise DumpError(f"{path}: missing; run `make dump-schema`") from None
    except json.JSONDecodeError as exc:
        raise DumpError(f"{path}: not JSON: {exc}") from None
    try:
        return Dump.model_validate(raw)
    except ValueError as exc:
        raise DumpError(f"{path}: {exc}") from None
