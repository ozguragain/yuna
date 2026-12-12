#!/usr/bin/env python3
"""Write one `ddl` document per table from the schema dump."""

from __future__ import annotations

import argparse
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from _ingest import metadata, target, upsert  # noqa: E402
from app.config import get_settings  # noqa: E402
from app.rag.chroma import shared_client  # noqa: E402
from app.rag.embed import DIM, MODEL_NAME, embed  # noqa: E402
from app.rag.schema import DumpError, load_dump, render_table  # noqa: E402


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--reset", action="store_true", help="drop and rebuild the ddl collection")
    parser.add_argument("--dump", type=Path, default=None)
    args = parser.parse_args(argv)

    settings = get_settings()
    dump_path = args.dump or settings.dump_path
    try:
        dump = load_dump(dump_path)
    except DumpError as exc:
        print(f"FAIL: {exc}", file=sys.stderr)
        return 1

    store = target(
        shared_client(settings),
        "ddl",
        reset=args.reset,
        extra_metadata={"schema_fingerprint": dump.fingerprint},
    )
    documents = [render_table(table) for table in dump.tables]
    count = upsert(
        store,
        ids=[f"ddl:{table.name}" for table in dump.tables],
        documents=documents,
        metadatas=[metadata(kind="ddl", tables=table.name) for table in dump.tables],
        embeddings=embed(documents),
        prune_prefix="ddl:",
    )

    if count != len(dump.tables):
        print(f"FAIL: ddl holds {count} documents, dump has {len(dump.tables)} tables", file=sys.stderr)
        return 1
    print(
        f"OK: ddl n={count} fingerprint={dump.fingerprint} "
        f"embed_model={MODEL_NAME} dim={DIM} space=cosine"
    )
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
