"""The only embedder: fastembed, multilingual, ONNX, computed in-process."""

from __future__ import annotations

from collections.abc import Sequence
from functools import lru_cache

# Chosen and measured in eval/spike_retrieval.md; a different model means a
# different vector space, so the indexed collections must be rebuilt too.
MODEL_NAME = "sentence-transformers/paraphrase-multilingual-MiniLM-L12-v2"
DIM = 384


@lru_cache(maxsize=1)
def _model():
    # Imported lazily: loading the ONNX session costs seconds and no request or
    # unit test should pay it just by importing the package.
    from fastembed import TextEmbedding

    return TextEmbedding(MODEL_NAME)


def embed(texts: Sequence[str]) -> list[list[float]]:
    if not texts:
        return []
    return [[float(value) for value in vector] for vector in _model().embed(list(texts))]


def warmup() -> None:
    """Eagerly load and warm up the ONNX embedding session at service boot."""
    embed(["warmup"])
