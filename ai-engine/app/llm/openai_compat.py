"""OpenAI-compatible transport.

self_hosted and external_api share this code path: both speak
POST {LLM_BASE_URL}/chat/completions, only base URL, model and key differ.
"""

from __future__ import annotations

import time
from typing import Any, Literal

import httpx

from app.llm.base import (
    Completion,
    FailureReason,
    LLMError,
    LLMSettings,
    Message,
    Provider,
)

CONNECT_TIMEOUT_S = 5.0

# Boot must fail in seconds, not after the full question timeout. Cold start pays the
# model load (~6s for qwen2.5-coder:7b), so the completion ping gets its own budget.
PROBE_TIMEOUT_S = 3.0
MODEL_LOAD_TIMEOUT_S = 30.0

DEFAULT_RETRY_DELAY_S = 0.5

# A blocking retry longer than this turns a fast 503 into a Slack-visible hang;
# Retry-After is honoured only inside this budget.
MAX_RETRY_DELAY_S = 2.0


DEFAULT_SELF_HOSTED_KEEP_ALIVE = "30m"


def _parse_keep_alive(raw: str) -> int | str | None:
    val = raw.strip()
    if not val:
        return None
    try:
        return int(val)
    except ValueError:
        return val


class OpenAICompatClient:
    name: Provider

    def __init__(self, cfg: LLMSettings, *, transport: httpx.BaseTransport | None = None) -> None:
        self.name = cfg.llm_mode
        self._model = cfg.llm_model
        self._max_tokens = cfg.llm_max_tokens
        self._thinking = cfg.llm_thinking
        self._thinking_budget = cfg.llm_thinking_budget
        raw_keep_alive = getattr(cfg, "llm_keep_alive", "") or ""
        if self.name == "self_hosted" and not raw_keep_alive.strip():
            raw_keep_alive = DEFAULT_SELF_HOSTED_KEEP_ALIVE
        self._keep_alive: int | str | None = (
            _parse_keep_alive(raw_keep_alive) if self.name == "self_hosted" else None
        )
        self._base_url = cfg.llm_base_url
        self._url = f"{cfg.llm_base_url}/chat/completions"

        headers = {"Content-Type": "application/json"}
        if cfg.llm_api_key:
            headers["Authorization"] = f"Bearer {cfg.llm_api_key}"

        # One pooled client for the process: a fresh client per call pays a TLS
        # handshake against the GPU box on every question.
        self._client = httpx.Client(
            headers=headers,
            timeout=httpx.Timeout(cfg.llm_timeout_s, connect=CONNECT_TIMEOUT_S),
            transport=transport,
        )

    def complete(
        self,
        messages: list[Message],
        *,
        json_mode: bool,
        timeout_s: float,
        thinking: Literal["off", "on"] | None = None,
        thinking_budget: int | None = None,
        max_tokens: int | None = None,
        model: str | None = None,
    ) -> Completion:
        target_model = model.strip() if isinstance(model, str) and model.strip() else self._model
        payload: dict[str, Any] = {
            "model": target_model,
            "messages": messages,
            "stream": False,
            "temperature": 0,
            "max_tokens": max_tokens if max_tokens is not None else self._max_tokens,
        }
        if json_mode:
            payload["response_format"] = {"type": "json_object"}
        eff_thinking = thinking if thinking is not None else self._thinking
        eff_budget = thinking_budget if thinking_budget is not None else self._thinking_budget
        if eff_thinking is not None:
            payload["chat_template_kwargs"] = {"enable_thinking": eff_thinking == "on"}
        # Ollama /v1/chat/completions ignores chat_template_kwargs and top-level
        # "think": false; it disables reasoning via OpenAI-standard reasoning_effort.
        # Default self_hosted calls to reasoning_effort="none" unless thinking="on"
        # is explicitly requested (e.g. retry escalation or LLM_THINKING=on).
        if self.name == "self_hosted" and eff_thinking != "on":
            payload["reasoning_effort"] = "none"
        if eff_budget is not None and eff_thinking != "off":
            payload["reasoning_budget"] = eff_budget
        if self._keep_alive is not None:
            payload["keep_alive"] = self._keep_alive

        response = self._post(payload, httpx.Timeout(timeout_s, connect=min(CONNECT_TIMEOUT_S, timeout_s)))
        return self._completion(response)

    def close(self) -> None:
        self._client.close()

    def check_models(self, timeout_s: float = PROBE_TIMEOUT_S) -> None:
        timeout = httpx.Timeout(timeout_s)
        try:
            response = self._client.get(f"{self._base_url}/models", timeout=timeout)
        except httpx.TimeoutException as exc:
            raise LLMError("LLM_TIMEOUT", "timeout", f"/models timed out: {exc}") from exc
        except httpx.RequestError as exc:
            raise LLMError("LLM_UNAVAILABLE", "connect", f"LLM unreachable: {exc}") from exc
        if not response.is_success:
            raise _response_error(response)

        try:
            served = [entry["id"] for entry in response.json()["data"]]
        except (ValueError, KeyError, TypeError) as exc:
            raise LLMError("LLM_UNAVAILABLE", "malformed", f"not a model list: {exc}") from exc
        if self._model not in served:
            raise LLMError(
                "LLM_UNAVAILABLE",
                "model_not_found",
                f"{self._model} not served (have: {', '.join(served[:5])})",
            )

    def probe(self, timeout_s: float = MODEL_LOAD_TIMEOUT_S) -> None:
        self.check_models(timeout_s)
        # A 200 carrying a choice proves the route serves the model. Content is not
        # required here: a reasoning model spends a one-token budget on thinking and
        # returns null, which is still a working endpoint.
        try:
            body = self._post(
                _ping_payload(
                    self._model,
                    self_hosted=self.name == "self_hosted",
                    keep_alive=self._keep_alive,
                ),
                httpx.Timeout(timeout_s),
            ).json()
            body["choices"][0]
        except (ValueError, KeyError, IndexError, TypeError) as exc:
            raise LLMError(
                "LLM_UNAVAILABLE", "malformed", f"not a chat completion: {exc}"
            ) from exc

    def _post(self, payload: dict[str, Any], timeout: httpx.Timeout) -> httpx.Response:
        retried = False
        while True:
            try:
                response = self._client.post(self._url, json=payload, timeout=timeout)
            except httpx.TimeoutException as exc:
                raise LLMError("LLM_TIMEOUT", "timeout", f"LLM timed out: {exc}") from exc
            except httpx.RequestError as exc:
                raise LLMError("LLM_UNAVAILABLE", "connect", f"LLM unreachable: {exc}") from exc

            if response.is_success:
                return response
            # One transport retry, only where the request provably did not run: a
            # chat completion is pure, so re-sending 429/5xx cannot duplicate work.
            if retried or not _retryable(response.status_code):
                raise _response_error(response)
            retried = True
            time.sleep(_retry_delay(response))

    def _completion(self, response: httpx.Response) -> Completion:
        try:
            body = response.json()
            text = body["choices"][0]["message"]["content"]
        except (ValueError, KeyError, IndexError, TypeError) as exc:
            # 200 without a chat completion is a broken upstream, not model output;
            # the caller's JSON-schema complaints are a different code (INVALID_OUTPUT).
            raise LLMError("LLM_UNAVAILABLE", "malformed", f"not a chat completion: {exc}") from exc
        if not isinstance(text, str):
            # Reasoning models bill thinking to the same cap: an exhausted budget comes
            # back as null content with finish_reason "length", not as an error.
            if body["choices"][0].get("finish_reason") == "length":
                raise LLMError(
                    "LLM_UNAVAILABLE",
                    "budget",
                    f"no answer within {self._max_tokens} tokens: the budget went to "
                    "reasoning; raise LLM_MAX_TOKENS",
                )
            raise LLMError("LLM_UNAVAILABLE", "malformed", "completion content is not text")

        reported = body.get("model") if isinstance(body, dict) else None
        prompt_tokens, cached_tokens, completion_tokens = _parse_usage(body)
        return Completion(
            text=text,
            provider=self.name,
            # The server's id is the truth; LLM_MODEL is only what we asked for.
            model=reported if isinstance(reported, str) and reported else self._model,
            prompt_tokens=prompt_tokens,
            cached_tokens=cached_tokens,
            completion_tokens=completion_tokens,
        )


def _parse_usage(body: Any) -> tuple[int | None, int | None, int | None]:
    if not isinstance(body, dict):
        return None, None, None
    usage = body.get("usage")
    if not isinstance(usage, dict):
        return None, None, None
    prompt_tokens = _opt_int(usage.get("prompt_tokens"))
    completion_tokens = _opt_int(usage.get("completion_tokens"))
    cached_tokens: int | None = None
    details = usage.get("prompt_tokens_details")
    if isinstance(details, dict):
        cached_tokens = _opt_int(details.get("cached_tokens"))
    if cached_tokens is None:
        cached_tokens = _opt_int(usage.get("cache_read_input_tokens"))
    return prompt_tokens, cached_tokens, completion_tokens


def _opt_int(value: Any) -> int | None:
    if isinstance(value, int) and not isinstance(value, bool) and value >= 0:
        return value
    return None


def _ping_payload(
    model: str,
    *,
    self_hosted: bool = False,
    keep_alive: int | str | None = None,
) -> dict[str, Any]:
    payload: dict[str, Any] = {
        "model": model,
        "messages": [{"role": "user", "content": "ping"}],
        "stream": False,
        "temperature": 0,
        "max_tokens": 1,
    }
    if self_hosted:
        payload["reasoning_effort"] = "none"
    if keep_alive is not None:
        payload["keep_alive"] = keep_alive
    return payload


def _retryable(status: int) -> bool:
    return status == 429 or status >= 500


def _retry_delay(response: httpx.Response) -> float:
    try:
        delay = float(response.headers.get("Retry-After", DEFAULT_RETRY_DELAY_S))
    except ValueError:
        delay = DEFAULT_RETRY_DELAY_S
    return min(max(delay, 0.0), MAX_RETRY_DELAY_S)


def _response_error(response: httpx.Response) -> LLMError:
    status = response.status_code
    reason: FailureReason = (
        "auth"
        if status in (401, 403)
        else "model_not_found"
        if status == 404
        else "model_retired"
        if status == 410
        else "rate_limited"
        if status == 429
        else "server"
        if status >= 500
        else "bad_request"
    )
    # Body is not echoed: vLLM-style errors can quote the prompt back.
    return LLMError(
        "LLM_UNAVAILABLE", reason, f"LLM replied {status} {response.reason_phrase}"
    )
