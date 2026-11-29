"""Shared plumbing for the index scripts: one metadata shape, one count check."""

from __future__ import annotations

from collections.abc import Sequence

from chromadb.api import ClientAPI
from chromadb.api.models.Collection import Collection

from app.rag.chroma import COLLECTIONS, SPACE, collection
from app.rag.embed import DIM, MODEL_NAME


def metadata(*, kind: str, tables: str = "", origin: str | None = None) -> dict[str, str]:
    data = {
        "source": "postgres",
        "tool": "postgres.query",
        "kind": kind,
        "lang": "tr",
        "embed_model": MODEL_NAME,
        "dim": str(DIM),
        "space": SPACE,
    }
    if tables:
        data["tables"] = tables
    if origin:
        data["origin"] = origin
    return data


def target(client: ClientAPI, name: str, *, reset: bool) -> Collection:
    if name not in COLLECTIONS:
        raise SystemExit(f"unknown collection: {name}")
    if reset:
        try:
            client.delete_collection(name)
        except Exception:  # noqa: BLE001 - absent collection is the normal case
            pass
    return collection(client, name)


def upsert(
    store: Collection,
    *,
    ids: Sequence[str],
    documents: Sequence[str],
    metadatas: Sequence[dict[str, str]],
    embeddings: Sequence[Sequence[float]],
) -> int:
    if not (len(ids) == len(documents) == len(metadatas) == len(embeddings)):
        raise SystemExit("ingest: ids, documents, metadatas and embeddings disagree")
    if not ids:
        raise SystemExit("ingest: nothing to write")
    store.upsert(
        ids=list(ids),
        documents=list(documents),
        metadatas=list(metadatas),
        embeddings=[list(vector) for vector in embeddings],
    )
    return store.count()
