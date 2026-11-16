"""Request auth seam (WEEK2.md Day 1): the only thing between the network and the LLM."""

from __future__ import annotations

import hmac

from fastapi import Depends, Header

from app.api.errors import ApiError
from app.config import Settings, get_settings


async def require_internal_token(
    x_internal_token: str | None = Header(default=None),
    settings: Settings = Depends(get_settings),
) -> None:
    # Byte comparison via compare_digest: `==` leaks the token prefix by timing.
    # Utf-8 encode first because compare_digest(str) raises on non-ASCII input.
    if x_internal_token is None or not hmac.compare_digest(
        x_internal_token.encode(), settings.ai_internal_token.encode()
    ):
        raise ApiError("UNAUTHORIZED", "invalid or missing X-Internal-Token")
