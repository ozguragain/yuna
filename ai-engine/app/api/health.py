"""Liveness only: the body reports the target's state, the status code stays 200."""

from __future__ import annotations

import logging
from typing import Final

from fastapi import APIRouter, Request

from app.llm.base import LLMError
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

    return HealthResponse(
        status="ok" if llm == "up" else "degraded",
        chroma="disabled",  # Hafta 2: retrieval yok
        llm=llm,
        llm_mode=request.app.state.llm.name,
    )
