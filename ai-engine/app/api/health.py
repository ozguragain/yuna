"""Liveness only: the body reports the target's state, the status code stays 200."""

from __future__ import annotations

import logging
from typing import Final

from fastapi import APIRouter, Request

from app.llm.base import LLMError
from app.rag.chroma import heartbeat
from app.rag.embed import MODEL_NAME
from app.schemas import HealthResponse

log = logging.getLogger(__name__)

# Compose probes every 10s; a slow GPU box must not stall the loop.
HEALTH_TIMEOUT_S: Final = 2.0

router = APIRouter()


@router.get("/healthz", response_model=HealthResponse)
def healthz(request: Request) -> HealthResponse:
    try:
        request.app.state.llm.check_models(HEALTH_TIMEOUT_S)
        llm: str = "up"
    except LLMError as exc:
        # 503 here would make compose restart the container: reporting beats failing.
        log.warning("health: llm down (%s)", exc.reason)
        llm = "down"

    settings = request.app.state.settings
    if settings.retrieval_mode in ("flat", "canonical_full"):
        chroma = "disabled"
    else:
        chroma = "up" if heartbeat(settings, timeout_s=HEALTH_TIMEOUT_S) else "down"
        if chroma == "down":
            log.warning("health: chroma down; requests fall back to canonical_full")

    return HealthResponse(
        status="ok" if llm == "up" and chroma in ("up", "disabled") else "degraded",
        chroma=chroma,
        retrieval_mode=settings.retrieval_mode,
        embed_model=MODEL_NAME,
        # The ablation harness reads these back: a stale dump silently changes what
        # the prompt sees, and the run would look like a retrieval regression.
        dump_fingerprint=request.app.state.dump.fingerprint,
        dump_tables=len(request.app.state.dump.tables),
        llm=llm,
        llm_mode=request.app.state.llm.name,
        result_analysis_enabled=settings.result_analysis_enabled,
    )
