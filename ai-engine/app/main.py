"""Process wiring: one settings object and one LLM client per process."""

from __future__ import annotations

import logging
from collections.abc import AsyncGenerator
from contextlib import asynccontextmanager

from fastapi import FastAPI

from app.api.analyze import router as analyze_router
from app.api.errors import register_error_handlers
from app.api.feedback import router as feedback_router
from app.api.generate import router as generate_router
from app.api.health import router as health_router
from app.api.mention import router as mention_router
from app.api.schema import router as schema_router
from app.config import get_settings
from app.llm.base import LLMError, build_client
from app.rag.embed import warmup as warmup_embedder
from app.rag.glossary import load_glossary
from app.rag.retriever import NO_CHROMA_MODES, RetrievalUnavailable, validate_index
from app.rag.schema import load_dump

# uvicorn only configures its own loggers; without this the JSON request lines in
# app/api/* land on a WARNING-level root logger and never reach docker logs.
logging.basicConfig(level=logging.INFO, format="%(levelname)s %(name)s %(message)s")

log = logging.getLogger(__name__)


@asynccontextmanager
async def lifespan(app: FastAPI) -> AsyncGenerator[None, None]:
    settings = get_settings()
    # Read once per process: the file is written by `make dump-schema`, and a
    # missing or stale dump is a deploy error, not a per-request surprise.
    dump = load_dump(settings.dump_path)
    glossary = load_glossary(settings.glossary_path)
    client = build_client(settings)
    try:
        client.probe(settings.llm_probe_timeout_s)
    except LLMError as exc:
        client.close()
        # A target that cannot serve is a deploy error: fail the boot instead of
        # answering every question with a silent 503.
        raise RuntimeError(f"LLM self-test failed ({exc.reason}): {exc}") from exc

    app.state.settings = settings
    app.state.llm = client
    app.state.dump = dump
    app.state.glossary = glossary
    log.info("dump ready: tables=%d fingerprint=%s", len(dump.tables), dump.fingerprint)
    log.info("glossary ready: terms=%d", len(glossary))
    if settings.retrieval_mode not in NO_CHROMA_MODES:
        warmup_embedder()
        log.info("embedder warmed up")
        # A wrong model, empty collection or stale schema_fingerprint must fail here;
        # an unreachable chroma is only a warning because the request path degrades.
        try:
            validate_index(dump, settings)
            log.info("index ready: mode=%s", settings.retrieval_mode)
        except RetrievalUnavailable as exc:
            log.warning("chroma unreachable at boot, requests fall back to canonical_full: %s", exc)
    log.info("llm ready: mode=%s model=%s", client.name, settings.llm_model or "-")
    try:
        yield
    finally:
        client.close()


app = FastAPI(title="yuna ai-engine", lifespan=lifespan)
register_error_handlers(app)
app.include_router(health_router)
app.include_router(generate_router)
app.include_router(mention_router)
app.include_router(analyze_router)
app.include_router(feedback_router)
app.include_router(schema_router)
