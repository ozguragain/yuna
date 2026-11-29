#!/usr/bin/env python3
"""Write one `glossary` document per business term in data/glossary.yaml."""

from __future__ import annotations

import argparse
import sys
from pathlib import Path

import yaml

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from _ingest import metadata, target, upsert  # noqa: E402
from app.config import get_settings  # noqa: E402
from app.rag.chroma import shared_client  # noqa: E402
from app.rag.embed import DIM, MODEL_NAME, embed  # noqa: E402

_TURKISH = str.maketrans("çğıöşüÇĞİÖŞÜ", "cgiosucgiosu")


def slug(term: str) -> str:
    return term.translate(_TURKISH).lower().replace(" ", "-")


def read_terms(path: Path) -> list[dict]:
    raw = yaml.safe_load(path.read_text(encoding="utf-8")) or {}
    terms = raw.get("terms")
    if not isinstance(terms, list) or not terms:
        raise SystemExit(f"{path}: no terms")
    seen: set[str] = set()
    for entry in terms:
        missing = {"term", "definition", "tables"} - set(entry)
        if missing:
            raise SystemExit(f"{path}: {entry}: missing {sorted(missing)}")
        key = slug(entry["term"])
        if key in seen:
            raise SystemExit(f"{path}: duplicate term slug {key}")
        seen.add(key)
    return terms


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--reset", action="store_true", help="drop and rebuild the glossary collection")
    parser.add_argument("--glossary", type=Path, default=None)
    args = parser.parse_args(argv)

    settings = get_settings()
    terms = read_terms(args.glossary or settings.glossary_path)
    store = target(shared_client(settings), "glossary", reset=args.reset)

    # The embedded text is "term — definition": the query is Turkish too, so both
    # sides land in the same space. Aliases stay human-only.
    documents = [f"{entry['term']} — {entry['definition']}" for entry in terms]
    count = upsert(
        store,
        ids=[f"glossary:{slug(entry['term'])}" for entry in terms],
        documents=documents,
        metadatas=[
            metadata(kind="glossary", tables=",".join(entry["tables"])) for entry in terms
        ],
        embeddings=embed(documents),
    )

    if count != len(terms):
        print(f"FAIL: glossary holds {count} documents, file has {len(terms)}", file=sys.stderr)
        return 1
    print(f"OK: glossary n={count} embed_model={MODEL_NAME} dim={DIM} space=cosine")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
