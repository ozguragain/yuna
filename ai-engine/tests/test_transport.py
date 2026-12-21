"""Transport behaviour: usage telemetry, thinking controls, and external-provider errors."""

from __future__ import annotations

import json
from datetime import date

import httpx
import pytest

from app.config import Settings
from app.llm.base import LLMError
from app.llm.openai_compat import OpenAICompatClient


def settings(**overrides: object) -> Settings:
    base = {
        "ai_internal_token": "t" * 32,
        "llm_mode": "external_api",
        "llm_base_url": "https://nim.test/v1",
        "llm_model": "reasoner",
        "llm_api_key": "nvapi-test",
    }
    return Settings(**(base | overrides))


def client(handler, **overrides: object) -> OpenAICompatClient:
    return OpenAICompatClient(settings(**overrides), transport=httpx.MockTransport(handler))


def chat_body(
    content: object, finish: str, *, usage: dict[str, object] | None = None
) -> dict[str, object]:
    body: dict[str, object] = {
        "model": "reasoner",
        "choices": [{"message": {"content": content}, "finish_reason": finish}],
    }
    if usage is not None:
        body["usage"] = usage
    return body


def test_probe_accepts_a_reasoning_model_without_content() -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        if request.url.path.endswith("/models"):
            return httpx.Response(200, json={"data": [{"id": "reasoner"}]})
        return httpx.Response(200, json=chat_body(None, "length"))

    client(handler).probe(120.0)


def test_probe_uses_its_own_deadline() -> None:
    seen: list[float] = []

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(request.extensions["timeout"]["read"])
        if request.url.path.endswith("/models"):
            return httpx.Response(200, json={"data": [{"id": "reasoner"}]})
        return httpx.Response(200, json=chat_body(None, "length"))

    client(handler).probe(120.0)
    # A cold external model answers in ~110s; the default question deadline is 60s.
    assert seen == [120.0, 120.0]


def test_complete_names_an_exhausted_budget() -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(200, json=chat_body(None, "length"))

    with pytest.raises(LLMError) as caught:
        client(handler).complete([{"role": "user", "content": "q"}], json_mode=True, timeout_s=60)

    assert caught.value.code == "LLM_UNAVAILABLE"
    assert caught.value.reason == "budget"
    assert "LLM_MAX_TOKENS" in str(caught.value)


def test_complete_keeps_malformed_for_a_broken_payload() -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(200, json=chat_body(None, "stop"))

    with pytest.raises(LLMError) as caught:
        client(handler).complete([{"role": "user", "content": "q"}], json_mode=True, timeout_s=60)

    assert caught.value.reason == "malformed"


def test_complete_parses_usage_and_cached_tokens() -> None:
    usage = {
        "prompt_tokens": 1200,
        "completion_tokens": 64,
        "prompt_tokens_details": {"cached_tokens": 960},
    }

    def handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(200, json=chat_body('{"ok": true}', "stop", usage=usage))

    comp = client(handler).complete(
        [{"role": "user", "content": "q"}], json_mode=True, timeout_s=60
    )
    assert comp.prompt_tokens == 1200
    assert comp.cached_tokens == 960
    assert comp.completion_tokens == 64


def test_complete_handles_zero_cached_tokens_and_missing_usage() -> None:
    def handler_zero(request: httpx.Request) -> httpx.Response:
        return httpx.Response(
            200,
            json=chat_body(
                '{"ok": true}',
                "stop",
                usage={"prompt_tokens": 500, "prompt_tokens_details": {"cached_tokens": 0}},
            ),
        )

    comp_zero = client(handler_zero).complete(
        [{"role": "user", "content": "q"}], json_mode=True, timeout_s=60
    )
    assert comp_zero.prompt_tokens == 500
    assert comp_zero.cached_tokens == 0

    def handler_none(request: httpx.Request) -> httpx.Response:
        return httpx.Response(200, json=chat_body('{"ok": true}', "stop"))

    comp_none = client(handler_none).complete(
        [{"role": "user", "content": "q"}], json_mode=True, timeout_s=60
    )
    assert comp_none.prompt_tokens is None
    assert comp_none.cached_tokens is None
    assert comp_none.completion_tokens is None


def test_thinking_payload_modes() -> None:
    captured: list[dict[str, object]] = []

    def handler(request: httpx.Request) -> httpx.Response:
        captured.append(json.loads(request.content.decode("utf-8")))
        return httpx.Response(200, json=chat_body('{"ok": true}', "stop"))

    # Unset: omits thinking keys so standard OpenAI/Ollama endpoints stay untouched.
    client(handler).complete([{"role": "user", "content": "q"}], json_mode=True, timeout_s=60)
    assert "chat_template_kwargs" not in captured[-1]
    assert "reasoning_budget" not in captured[-1]

    # Off: explicitly disables thinking without a budget.
    client(handler, llm_thinking="off", llm_thinking_budget=256).complete(
        [{"role": "user", "content": "q"}], json_mode=True, timeout_s=60
    )
    assert captured[-1]["chat_template_kwargs"] == {"enable_thinking": False}
    assert "reasoning_budget" not in captured[-1]

    # On with budget: enables thinking and caps reasoning tokens.
    client(handler, llm_thinking="on", llm_thinking_budget=256).complete(
        [{"role": "user", "content": "q"}], json_mode=True, timeout_s=60
    )
    assert captured[-1]["chat_template_kwargs"] == {"enable_thinking": True}
    assert captured[-1]["reasoning_budget"] == 256

    # Per-call retry override: escalates thinking=on with budget even when base config is off.
    client(handler, llm_thinking="off").complete(
        [{"role": "user", "content": "q"}],
        json_mode=True,
        timeout_s=60,
        thinking="on",
        thinking_budget=256,
    )
    assert captured[-1]["chat_template_kwargs"] == {"enable_thinking": True}
    assert captured[-1]["reasoning_budget"] == 256


def test_probe_timeout_and_week5_env_settings() -> None:
    env = {"AI_INTERNAL_TOKEN": "t" * 32, "LLM_MODE": "fake"}
    cfg = Settings.from_env(env)
    assert cfg.llm_probe_timeout_s == 30.0
    assert cfg.sql_guard_identifiers == "enforce"
    assert cfg.allow_volatile_time_funcs is False
    assert cfg.reference_date is None
    assert cfg.llm_thinking is None
    assert cfg.llm_thinking_budget is None
    assert cfg.llm_keep_alive == ""

    custom = Settings.from_env(
        env
        | {
            "LLM_PROBE_TIMEOUT_S": "120",
            "REFERENCE_DATE": "2025-09-30",
            "LLM_THINKING": "on",
            "LLM_THINKING_BUDGET": "256",
            "LLM_KEEP_ALIVE": "-1",
            "ALLOW_VOLATILE_TIME_FUNCS": "true",
        }
    )
    assert custom.llm_probe_timeout_s == 120.0
    assert custom.reference_date == date(2025, 9, 30)
    assert custom.llm_thinking == "on"
    assert custom.llm_thinking_budget == 256
    assert custom.llm_keep_alive == "-1"
    assert custom.allow_volatile_time_funcs is True


def test_self_hosted_sends_keep_alive_and_reasoning_effort_none() -> None:
    captured: list[dict[str, object]] = []

    def handler(request: httpx.Request) -> httpx.Response:
        if request.url.path.endswith("/models"):
            return httpx.Response(200, json={"data": [{"id": "mimo-v2.6:9b-q4_K_M"}]})
        captured.append(json.loads(request.content.decode("utf-8")))
        return httpx.Response(200, json=chat_body('{"ok": true}', "stop"))

    # Default self_hosted: keep_alive="30m" and reasoning_effort="none".
    c = client(
        handler,
        llm_mode="self_hosted",
        llm_base_url="http://ollama.local:11434/v1",
        llm_model="mimo-v2.6:9b-q4_K_M",
        llm_api_key="",
    )
    c.probe(10.0)
    assert captured[-1]["keep_alive"] == "30m"
    assert captured[-1]["reasoning_effort"] == "none"

    c.complete([{"role": "user", "content": "Merhaba"}], json_mode=True, timeout_s=30)
    assert captured[-1]["keep_alive"] == "30m"
    assert captured[-1]["reasoning_effort"] == "none"

    # Explicit keep_alive="-1" parses as int -1; thinking="on" omits reasoning_effort="none".
    c_pin = client(
        handler,
        llm_mode="self_hosted",
        llm_base_url="http://ollama.local:11434/v1",
        llm_model="mimo-v2.6:9b-q4_K_M",
        llm_api_key="",
        llm_keep_alive="-1",
    )
    c_pin.complete(
        [{"role": "user", "content": "q"}],
        json_mode=True,
        timeout_s=30,
        thinking="on",
        thinking_budget=256,
    )
    assert captured[-1]["keep_alive"] == -1
    assert "reasoning_effort" not in captured[-1]

    # external_api never sends keep_alive or Ollama-specific reasoning_effort="none".
    client(handler, llm_mode="external_api", llm_keep_alive="-1").complete(
        [{"role": "user", "content": "q"}], json_mode=True, timeout_s=30, thinking="off"
    )
    assert "keep_alive" not in captured[-1]
    assert "reasoning_effort" not in captured[-1]
