"""Shared fixtures: a fake-mode app and scripted LLM answers (WEEK2.md Day 5)."""

from __future__ import annotations

from collections.abc import Iterator
from typing import Any, Protocol

import pytest
from fastapi.testclient import TestClient

from app.config import get_settings
from app.llm.base import LLMError
from app.llm.fake import FakeClient
from app.main import app

TOKEN = "t" * 32
AUTH = {"X-Internal-Token": TOKEN}
BODY: dict[str, Any] = {
    "request_id": "req_t00001",
    "question": "2025 Haziran ayında en çok satan 5 ürün?",
}


class Script(Protocol):
    def __call__(self, *steps: str | LLMError) -> None: ...


@pytest.fixture
def client(monkeypatch: pytest.MonkeyPatch) -> Iterator[TestClient]:
    monkeypatch.setenv("LLM_MODE", "fake")
    monkeypatch.setenv("AI_INTERNAL_TOKEN", TOKEN)
    get_settings.cache_clear()
    with TestClient(app) as test_client:
        yield test_client
    get_settings.cache_clear()


@pytest.fixture
def script(client: TestClient) -> Script:
    def install(*steps: str | LLMError) -> None:
        app.state.llm = FakeClient(get_settings(), script=list(steps))

    return install
