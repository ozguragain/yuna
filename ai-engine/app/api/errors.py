"""One error envelope for the whole surface (WEEK2.md Day 1)."""

from __future__ import annotations

import re
from typing import Final

from fastapi import FastAPI, Request
from fastapi.exceptions import RequestValidationError
from fastapi.responses import JSONResponse
from starlette.exceptions import HTTPException as StarletteHTTPException

from app.llm.base import LLMError
from app.schemas import ERROR_STATUS, ErrorCode, ErrorDetail, ErrorResponse

# Auth failures happen before a request_id is trusted; the pattern must still hold.
UNKNOWN_REQUEST_ID: Final = "req_unauthorized"

_REQUEST_ID = re.compile(r"^req_[A-Za-z0-9]{6,64}$")


class ApiError(Exception):
    def __init__(self, code: ErrorCode, message: str, request_id: str | None = None) -> None:
        super().__init__(message)
        self.code: ErrorCode = code
        self.message = message
        self.request_id = request_id


def envelope(
    code: ErrorCode, message: str, request_id: str | None, status: int | None = None
) -> JSONResponse:
    body = ErrorResponse(
        request_id=_request_id(request_id),
        error=ErrorDetail(code=code, message=message[:2000]),
    )
    return JSONResponse(body.model_dump(), status_code=status or ERROR_STATUS[code])


def llm_failure(exc: LLMError, request_id: str | None = None) -> ApiError:
    # str(exc) can carry the upstream URL; only the taxonomy label reaches the wire.
    return ApiError(exc.code, f"LLM {exc.reason}", request_id)


def register_error_handlers(app: FastAPI) -> None:
    @app.exception_handler(ApiError)
    async def _api_error(request: Request, exc: ApiError) -> JSONResponse:
        return envelope(exc.code, exc.message, exc.request_id or _header(request))

    @app.exception_handler(LLMError)
    async def _llm_error(request: Request, exc: LLMError) -> JSONResponse:
        return await _api_error(request, llm_failure(exc, _header(request)))

    @app.exception_handler(RequestValidationError)
    async def _invalid_request(
        request: Request, exc: RequestValidationError
    ) -> JSONResponse:
        first = exc.errors()[0] if exc.errors() else {}
        field = ".".join(str(part) for part in first.get("loc", ())) or "body"
        return envelope(
            "INVALID_REQUEST", f"{field}: {first.get('msg', 'invalid')}", _header(request)
        )

    @app.exception_handler(StarletteHTTPException)
    async def _http_error(request: Request, exc: StarletteHTTPException) -> JSONResponse:
        # Our own code raises ApiError; this only covers framework-level 401/403.
        # Anything else keeps FastAPI's default shape: no code maps to those statuses.
        if exc.status_code in (401, 403):
            return envelope("UNAUTHORIZED", str(exc.detail), _header(request))
        return JSONResponse(
            {"detail": exc.detail}, status_code=exc.status_code, headers=exc.headers
        )


def _header(request: Request) -> str | None:
    return request.headers.get("x-request-id")


def _request_id(value: str | None) -> str:
    return value if value and _REQUEST_ID.match(value) else UNKNOWN_REQUEST_ID
