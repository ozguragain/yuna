"""Process wiring: one settings object and one LLM client per process (WEEK2.md Day 2)."""

from __future__ import annotations

import logging
from collections.abc import AsyncGenerator
from contextlib import asynccontextmanager
from typing import Final

from fastapi import FastAPI

from app.api.errors import register_error_handlers
from app.api.generate import router as generate_router
from app.api.health import router as health_router
from app.config import get_settings
from app.llm.base import LLMError, build_client

# uvicorn only configures its own loggers; without this the JSON request lines in
# app/api/* land on a WARNING-level root logger and never reach docker logs.
logging.basicConfig(level=logging.INFO, format="%(levelname)s %(name)s %(message)s")

log = logging.getLogger(__name__)

# The self-test is the first call after a restart and pays the model load: 6s for
# qwen2.5-coder:7b cold, <100ms warm. 3s failed every boot.
PROBE_TIMEOUT_S: Final = 30.0

@asynccontextmanager
async def lifespan(app: FastAPI) -> AsyncGenerator[None, None]:
    settings = get_settings()
    client = build_client(settings)
    try:
        client.probe(PROBE_TIMEOUT_S)
    except LLMError as exc:
        client.close()
        # A target that cannot serve is a deploy error: fail the boot instead of
        # answering every question with a silent 503.
        raise RuntimeError(f"LLM self-test failed ({exc.reason}): {exc}") from exc

    app.state.settings = settings
    app.state.llm = client
    log.info("llm ready: mode=%s model=%s", client.name, settings.llm_model or "-")
    try:
        yield
    finally:
        client.close()


app = FastAPI(title="yuna ai-engine", lifespan=lifespan)
register_error_handlers(app)
app.include_router(health_router)
app.include_router(generate_router)
