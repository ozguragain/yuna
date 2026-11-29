"""Transport behaviour that only shows up against a real external provider."""

from __future__ import annotations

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


def chat_body(content: object, finish: str) -> dict[str, object]:
    return {"model": "reasoner", "choices": [{"message": {"content": content}, "finish_reason": finish}]}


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


def test_probe_timeout_is_env_driven() -> None:
    env = {"AI_INTERNAL_TOKEN": "t" * 32, "LLM_MODE": "fake"}
    assert Settings.from_env(env).llm_probe_timeout_s == 30.0
    assert Settings.from_env(env | {"LLM_PROBE_TIMEOUT_S": "120"}).llm_probe_timeout_s == 120.0
