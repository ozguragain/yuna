"""Shared fixtures: a fake-mode app and scripted LLM answers."""

from __future__ import annotations

from collections.abc import Iterator
from pathlib import Path
from typing import Any, Protocol

import pytest
from fastapi.testclient import TestClient

from app.config import get_settings
from app.llm.base import Completion, LLMError
from app.llm.fake import FakeClient
from app.main import app

FIXTURES = Path(__file__).with_name("fixtures")
TOKEN = "t" * 32
AUTH = {"X-Internal-Token": TOKEN}
BODY: dict[str, Any] = {
    "request_id": "req_t00001",
    "question": "2025 Haziran ayında en çok satan 5 ürün?",
}


class Script(Protocol):
    def __call__(self, *steps: str | Completion | LLMError) -> FakeClient: ...


@pytest.fixture
def client(monkeypatch: pytest.MonkeyPatch) -> Iterator[TestClient]:
    monkeypatch.setenv("LLM_MODE", "fake")
    monkeypatch.setenv("AI_INTERNAL_TOKEN", TOKEN)
    monkeypatch.setenv("DUMP_PATH", str(FIXTURES / "schema_dump.json"))
    monkeypatch.setenv("GLOSSARY_PATH", str(FIXTURES / "glossary.yaml"))
    # No test talks to a vector store: retrieval has its own tests with fakes.
    monkeypatch.setenv("RETRIEVAL_MODE", "flat")
    get_settings.cache_clear()
    with TestClient(app) as test_client:
        yield test_client
    get_settings.cache_clear()


@pytest.fixture
def script(client: TestClient) -> Script:
    def install(*steps: str | Completion | LLMError) -> FakeClient:
        fake = FakeClient(get_settings(), script=list(steps))
        app.state.llm = fake
        return fake

    return install
