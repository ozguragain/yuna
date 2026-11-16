"""The AI engine must be unable to reach Postgres (WEEK1 isolation rule).

A column grant only helps if the engine cannot bypass the views: no driver in the
image, and no import that could grow into one later.
"""

from __future__ import annotations

import ast
from collections.abc import Iterator
from pathlib import Path
from typing import Final

APP_ROOT: Final = Path(__file__).resolve().parents[1]
FORBIDDEN: Final = frozenset(
    {"psycopg", "psycopg2", "psycopg_pool", "asyncpg", "sqlalchemy", "pg8000", "psql"}
)


def _imports(source: Path) -> Iterator[str]:
    tree = ast.parse(source.read_text(encoding="utf-8"))
    for node in ast.walk(tree):
        if isinstance(node, ast.Import):
            for alias in node.names:
                yield alias.name.split(".")[0]
        elif isinstance(node, ast.ImportFrom) and node.module:
            yield node.module.split(".")[0]


def test_requirements_has_no_database_driver() -> None:
    requirements = (APP_ROOT / "requirements.txt").read_text(encoding="utf-8").lower()
    found = [name for name in FORBIDDEN if name in requirements]

    assert not found, f"database driver in requirements.txt: {found}"


def test_app_code_imports_no_database_driver() -> None:
    offenders: dict[str, list[str]] = {}
    for path in sorted((APP_ROOT / "app").rglob("*.py")):
        found = sorted(set(_imports(path)) & FORBIDDEN)
        if found:
            offenders[str(path.relative_to(APP_ROOT))] = found

    assert not offenders, f"database driver imported by app code: {offenders}"
