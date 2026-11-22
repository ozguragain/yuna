"""The Turkish glossary, read once per process.

The loaders embed `term — definition`; the prompt shows the same pair back to the
model, so a term that retrieves is a term the model can explain.
"""

from __future__ import annotations

from pathlib import Path
from typing import Any

import yaml
from pydantic import BaseModel, ConfigDict, Field, ValidationError


class GlossaryError(Exception):
    """The glossary file is missing or malformed: a deploy error, not a request error."""


class Term(BaseModel):
    model_config = ConfigDict(extra="forbid", frozen=True)

    term: str = Field(min_length=1)
    definition: str = Field(min_length=1)
    aliases: tuple[str, ...] = ()
    tables: tuple[str, ...] = ()


class Glossary(BaseModel):
    model_config = ConfigDict(frozen=True)

    terms: tuple[Term, ...] = ()

    def __len__(self) -> int:
        return len(self.terms)

    def definition(self, term: str) -> str:
        for entry in self.terms:
            if entry.term == term:
                return entry.definition
        return ""


def load_glossary(path: Path) -> Glossary:
    try:
        raw: Any = yaml.safe_load(path.read_text(encoding="utf-8"))
    except FileNotFoundError:
        raise GlossaryError(f"{path}: not found; the image must ship data/glossary.yaml") from None
    except yaml.YAMLError as exc:
        raise GlossaryError(f"{path}: not YAML: {exc}") from exc
    try:
        glossary = Glossary.model_validate(raw)
    except ValidationError as exc:
        raise GlossaryError(f"{path}: {exc}") from exc
    seen: set[str] = set()
    for entry in glossary.terms:
        if entry.term in seen:
            raise GlossaryError(f"{path}: duplicate term {entry.term!r}")
        seen.add(entry.term)
    return glossary
