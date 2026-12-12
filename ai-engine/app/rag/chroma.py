"""ChromaDB access: one place that knows the URL shape and the vector space."""

from __future__ import annotations

from functools import lru_cache
from urllib.parse import urlsplit

import httpx
import chromadb
from chromadb.api import ClientAPI
from chromadb.config import Settings as ChromaSettings

from app.config import Settings
from app.rag.embed import DIM, MODEL_NAME

COLLECTIONS = ("ddl", "glossary", "examples")

# Cosine, not Chroma's default l2: the glossary threshold is an absolute cosine
# distance, and l2 is unbounded and model-dependent.
SPACE = "cosine"


@lru_cache(maxsize=1)
def shared_client(settings: Settings) -> ClientAPI:
    return client(settings)


def client(settings: Settings) -> ClientAPI:
    parts = urlsplit(settings.chroma_url)
    if parts.scheme not in ("http", "https") or not parts.hostname:
        raise ValueError(f"CHROMA_URL: {settings.chroma_url!r}: want http(s)://host:port")
    # HttpClient takes host/port/ssl, never a URL: passing one fails to connect
    # instead of raising.
    return chromadb.HttpClient(
        host=parts.hostname,
        port=parts.port or 8000,
        ssl=parts.scheme == "https",
        settings=ChromaSettings(anonymized_telemetry=False),
    )


def heartbeat(settings: Settings, *, timeout_s: float = 2.0) -> bool:
    """True when chroma answers.

    A plain GET, not `client.heartbeat()`: the chromadb session is built with
    timeout=None, so a wedged server would hang the health probe forever.
    """
    try:
        reply = httpx.get(f"{settings.chroma_url}/api/v2/heartbeat", timeout=timeout_s)
    except httpx.HTTPError:
        return False
    return reply.status_code == 200


def collection(client: ClientAPI, name: str):
    if name not in COLLECTIONS:
        raise ValueError(f"unknown collection: {name}")
    return client.get_or_create_collection(
        name=name,
        # No Chroma-side embedding: vectors are always passed explicitly, so the
        # writer and the reader cannot disagree about the model.
        embedding_function=None,
        metadata={
            "hnsw:space": SPACE,
            "space": SPACE,
            "embed_model": MODEL_NAME,
            "dim": DIM,
        },
    )
