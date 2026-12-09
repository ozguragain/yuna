#!/usr/bin/env python3
"""Write one `examples` document per few-shot pair in data/seed_examples.yaml."""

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


def read_examples(path: Path) -> list[dict]:
    raw = yaml.safe_load(path.read_text(encoding="utf-8")) or {}
    examples = raw.get("examples")
    if not isinstance(examples, list) or not examples:
        raise SystemExit(f"{path}: no examples")
    for index, entry in enumerate(examples, 1):
        missing = {"question", "sql"} - set(entry)
        if missing:
            raise SystemExit(f"{path}: example {index}: missing {sorted(missing)}")
    return examples


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--reset", action="store_true", help="drop and rebuild the examples collection")
    parser.add_argument("--examples", type=Path, default=None)
    args = parser.parse_args(argv)

    settings = get_settings()
    examples = read_examples(args.examples or settings.examples_path)
    store = target(shared_client(settings), "examples", reset=args.reset)

    # Embed ONLY the natural-language question; keep the formatted Q/SQL pair in documents
    # and the raw SQL in metadata so SQL syntax noise does not distort retrieval distances.
    questions = [entry["question"].strip() for entry in examples]
    documents = [
        f"Q: {entry['question'].strip()}\nSQL:\n{entry['sql'].strip().rstrip(';')}"
        for entry in examples
    ]
    count = upsert(
        store,
        ids=[f"ex_{index:04d}" for index in range(1, len(examples) + 1)],
        documents=documents,
        metadatas=[
            metadata(
                kind="example",
                origin="seed",
                lang=str(entry.get("lang") or "tr").lower(),
                extra={"sql": entry["sql"].strip().rstrip(";")},
            )
            for entry in examples
        ],
        embeddings=embed(questions),
        prune_prefix="ex_",
    )

    if count != len(examples):
        print(f"FAIL: examples holds {count}, file has {len(examples)}", file=sys.stderr)
        return 1
    print(f"OK: examples n={count} embed_model={MODEL_NAME} dim={DIM} space=cosine")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
