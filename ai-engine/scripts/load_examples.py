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
from app.rag.schema import DumpError, load_dump  # noqa: E402
from app.sql_guard import GuardError, check_sql  # noqa: E402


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
    parser.add_argument("--dump", type=Path, default=None)
    args = parser.parse_args(argv)

    settings = get_settings()
    try:
        dump = load_dump(args.dump or settings.dump_path)
    except DumpError as exc:
        print(f"FAIL: {exc}", file=sys.stderr)
        return 1

    examples = read_examples(args.examples or settings.examples_path)
    checked_entries = []
    for index, entry in enumerate(examples, 1):
        try:
            checked = check_sql(
                entry["sql"],
                dump=dump,
                mode="enforce",
                allow_volatile_time_funcs=settings.allow_volatile_time_funcs,
            )
        except GuardError as exc:
            print(f"FAIL: seed example {index}: {exc.message}", file=sys.stderr)
            return 1
        checked_entries.append((entry, checked))

    store = target(shared_client(settings), "examples", reset=args.reset)

    # Embed ONLY the natural-language question; keep the formatted Q/SQL pair in documents
    # and the raw SQL + canonical unqualified tables in metadata so SQL syntax noise does
    # not distort retrieval distances.
    questions = [entry["question"].strip() for entry, _ in checked_entries]
    documents = [
        f"Q: {entry['question'].strip()}\nSQL:\n{checked.sql}"
        for entry, checked in checked_entries
    ]
    total_count = upsert(
        store,
        ids=[f"ex_{index:04d}" for index in range(1, len(checked_entries) + 1)],
        documents=documents,
        metadatas=[
            metadata(
                kind="example",
                tables=",".join(checked.tables),
                origin="seed",
                lang=str(entry.get("lang") or "tr").lower(),
                extra={"sql": checked.sql},
            )
            for entry, checked in checked_entries
        ],
        embeddings=embed(questions),
        prune_where={"origin": "seed"},
    )

    seed_ids = (store.get(where={"origin": "seed"}, include=[]).get("ids") or [])
    seed_count = len(seed_ids)
    if seed_count != len(checked_entries):
        print(
            f"FAIL: examples holds {seed_count} seed docs, file has {len(checked_entries)}",
            file=sys.stderr,
        )
        return 1
    print(
        f"OK: examples seed={seed_count} total={total_count} "
        f"embed_model={MODEL_NAME} dim={DIM} space=cosine"
    )
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
