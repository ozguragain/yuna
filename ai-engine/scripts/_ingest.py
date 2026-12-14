"""Shared plumbing for the index scripts: one metadata shape, one count check."""

from __future__ import annotations

from collections.abc import Sequence
from typing import Any

from chromadb.api import ClientAPI
from chromadb.api.models.Collection import Collection

from app.rag.chroma import COLLECTIONS, SPACE, collection
from app.rag.embed import DIM, MODEL_NAME


def metadata(
    *,
    kind: str,
    tables: str = "",
    origin: str | None = None,
    lang: str = "tr",
    extra: dict[str, str] | None = None,
) -> dict[str, str]:
    data = {
        "source": "postgres",
        "tool": "postgres.query",
        "kind": kind,
        "lang": lang,
        "embed_model": MODEL_NAME,
        "dim": str(DIM),
        "space": SPACE,
    }
    if tables:
        data["tables"] = tables
    if origin:
        data["origin"] = origin
    if extra:
        for k, v in extra.items():
            if v:
                data[k] = v
    return data


def target(
    client: ClientAPI,
    name: str,
    *,
    reset: bool,
    extra_metadata: dict[str, str] | None = None,
) -> Collection:
    if name not in COLLECTIONS:
        raise SystemExit(f"unknown collection: {name}")
    if reset:
        try:
            client.delete_collection(name)
        except Exception:  # noqa: BLE001 - absent collection is the normal case
            pass
    store = collection(client, name)
    if extra_metadata:
        # Chroma 1.5.x rejects modify() if any hnsw:* key is passed, even unchanged,
        # and replaces the metadata dict, so preserve `space` explicitly.
        merged = {
            k: v
            for k, v in (store.metadata or {}).items()
            if not k.startswith("hnsw:")
        }
        merged.setdefault("space", SPACE)
        merged.update(extra_metadata)
        store.modify(metadata=merged)
    return store


def upsert(
    store: Collection,
    *,
    ids: Sequence[str],
    documents: Sequence[str],
    metadatas: Sequence[dict[str, str]],
    embeddings: Sequence[Sequence[float]],
    prune_prefix: str | None = None,
    prune_where: dict[str, Any] | None = None,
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
    if prune_prefix is not None or prune_where is not None:
        keep = set(ids)
        existing = (
            store.get(where=prune_where, include=[])
            if prune_where is not None
            else store.get(include=[])
        )
        stale = [
            item_id
            for item_id in (existing.get("ids") or [])
            if item_id not in keep
            and (prune_prefix is None or item_id.startswith(prune_prefix))
        ]
        if stale:
            store.delete(ids=stale)
    return store.count()
