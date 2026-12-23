"""POST /v1/analyze: prompt-injection-isolated result narrator with numeric_guard."""

from __future__ import annotations

import json
import logging
import re
import time
from typing import Any, Final

from fastapi import APIRouter, Depends, Request

from app.api.deps import require_internal_token
from app.api.errors import ApiError, llm_failure
from app.fidelity import check_numerical_fidelity
from app.llm.base import Completion, LLMClient, LLMError
from app.rag.prompt import DEFAULT_LOCALE, build_analyze_messages
from app.schemas import AnalyzeRequest, AnalyzeResponse, ModelInfo

log = logging.getLogger(__name__)

INLINE_MAX_TOKENS: Final = 256
DEEP_MAX_TOKENS: Final = 600
SUMMARY_MAX: Final = 2000
ITEM_MAX: Final = 400
MAX_ITEMS: Final = 5

_SLACK_BROADCAST_RE: Final = re.compile(r"<!(?:channel|here|everyone|subteam\^[^>]+)>", re.IGNORECASE)

router = APIRouter()


@router.post("/v1/analyze", response_model=AnalyzeResponse)
def analyze(
    request: Request,
    body: AnalyzeRequest,
    _: None = Depends(require_internal_token),
) -> AnalyzeResponse:
    settings = request.app.state.settings
    client: LLMClient = request.app.state.llm
    locale = body.user_context.locale if body.user_context else DEFAULT_LOCALE
    llm_egress = settings.llm_mode == "external_api"

    fields: dict[str, Any] = {
        "event": "analyze",
        "request_id": body.request_id,
        "analysis_mode": body.mode,
        "llm_egress": llm_egress,
        "numeric_guard_ok": False,
        "unmatched_count": 0,
        "fallback_required": False,
        "fallback_reason": "none",
        "same_sql_retry": False,
        "mode": client.name,
        "model": None,
        "row_count": body.row_count,
        "visible_rows": len(body.rows),
        "truncated": body.truncated,
        "latency_ms": 0,
        "prompt_tokens": None,
        "cached_tokens": None,
        "cache_hit_ratio": None,
    }

    if not settings.result_analysis_enabled:
        fields["fallback_required"] = True
        fields["fallback_reason"] = "external_disabled"
        log.info("%s", json.dumps(fields, ensure_ascii=False))
        raise ApiError(
            "ANALYSIS_EXTERNAL_DISABLED",
            "Result analysis is disabled in external_api mode "
            "(set ALLOW_EXTERNAL_RESULT_ANALYSIS=true for fixture demos).",
            body.request_id,
        )

    messages = build_analyze_messages(
        mode=body.mode,
        question=body.question,
        report_question=body.report_question,
        columns=body.columns,
        rows=body.rows,
        row_count=body.row_count,
        truncated=body.truncated,
        stats=body.stats,
        locale=locale,
    )

    started = time.perf_counter()
    max_tokens = INLINE_MAX_TOKENS if body.mode == "inline" else DEEP_MAX_TOKENS
    analyze_thinking = (
        "off" if body.mode == "inline" and settings.llm_thinking != "on" else None
    )

    try:
        comp = client.complete(
            messages,
            json_mode=True,
            timeout_s=settings.llm_timeout_s,
            thinking=analyze_thinking,
            max_tokens=max_tokens,
        )
    except LLMError as exc:
        fields["latency_ms"] = int((time.perf_counter() - started) * 1000)
        fields["fallback_reason"] = "timeout" if exc.code == "LLM_TIMEOUT" else "llm_error"
        log.info("%s", json.dumps(fields, ensure_ascii=False))
        raise llm_failure(exc, body.request_id) from exc

    fields["model"] = comp.model
    prompt_tokens, cached_tokens, cache_hit_ratio = _usage(comp)
    fields["prompt_tokens"] = prompt_tokens
    fields["cached_tokens"] = cached_tokens
    fields["cache_hit_ratio"] = cache_hit_ratio

    try:
        summary, highlights, caveats = _parse_analyze_json(comp.text, body.request_id)
    except ApiError:
        fields["latency_ms"] = int((time.perf_counter() - started) * 1000)
        fields["fallback_reason"] = "llm_error"
        log.info("%s", json.dumps(fields, ensure_ascii=False))
        raise

    if body.mode == "inline":
        highlights = []

    fidelity = check_numerical_fidelity(
        [summary, *highlights, *caveats],
        stats=body.stats,
        rows=body.rows,
        row_count=body.row_count,
        col_count=len(body.columns),
    )

    latency_ms = int((time.perf_counter() - started) * 1000)
    unmatched_count = len(fidelity.ungrounded)
    # Inline mode never retries on fidelity mismatch (preserves 8s budget) and
    # signals Go to immediately render the deterministic local summary.
    fallback_required = (
        not fidelity.ok if body.mode == "inline" else unmatched_count >= 3
    )
    fields["latency_ms"] = latency_ms
    fields["numeric_guard_ok"] = fidelity.ok
    fields["unmatched_count"] = unmatched_count
    fields["fallback_required"] = fallback_required
    if not fidelity.ok:
        fields["fallback_reason"] = "fidelity_mismatch"
    log.info("%s", json.dumps(fields, ensure_ascii=False))

    return AnalyzeResponse(
        request_id=body.request_id,
        mode=body.mode,
        summary=summary,
        highlights=highlights,
        caveats=caveats,
        fidelity_ok=fidelity.ok,
        fallback_required=fallback_required,
        ungrounded_numbers=list(fidelity.ungrounded),
        prompt_tokens=prompt_tokens,
        cached_tokens=cached_tokens,
        cache_hit_ratio=cache_hit_ratio,
        model=ModelInfo(provider=comp.provider, name=comp.model),
        latency_ms=latency_ms,
    )


def _usage(comp: Completion) -> tuple[int | None, int | None, float | None]:
    prompt_tokens = comp.prompt_tokens
    cached_tokens = comp.cached_tokens
    ratio: float | None = None
    if prompt_tokens and cached_tokens is not None:
        ratio = round(min(cached_tokens / prompt_tokens, 1.0), 4)
    return prompt_tokens, cached_tokens, ratio


def _sanitize_output(text: str, max_len: int) -> str:
    cleaned = _SLACK_BROADCAST_RE.sub("[mention_blocked]", text).strip()
    if len(cleaned) > max_len:
        return cleaned[: max_len - 1] + "…"
    return cleaned


def _parse_analyze_json(raw: str, request_id: str) -> tuple[str, list[str], list[str]]:
    try:
        data = json.loads(raw)
    except json.JSONDecodeError as exc:
        raise ApiError("INVALID_OUTPUT", "model did not return valid JSON", request_id) from exc
    if not isinstance(data, dict):
        raise ApiError("INVALID_OUTPUT", "model output must be a JSON object", request_id)

    raw_summary = data.get("summary")
    if not isinstance(raw_summary, str) or not raw_summary.strip():
        raise ApiError("INVALID_OUTPUT", "analyze output missing non-empty summary", request_id)
    summary = _sanitize_output(raw_summary, SUMMARY_MAX)

    highlights = _string_list(data.get("highlights"))
    caveats = _string_list(data.get("caveats"))
    return summary, highlights, caveats


def _string_list(value: object) -> list[str]:
    if not isinstance(value, list):
        return []
    out: list[str] = []
    for item in value:
        if isinstance(item, str) and item.strip():
            out.append(_sanitize_output(item, ITEM_MAX))
        if len(out) >= MAX_ITEMS:
            break
    return out
