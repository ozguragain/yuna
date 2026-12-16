"""GET /healthz: reports the target's state, never fails the container."""

from __future__ import annotations

from pathlib import Path

from fastapi.testclient import TestClient

from app.config import Settings
from app.llm.base import LLMError
from app.rag.embed import MODEL_NAME
from app.rag.schema import load_dump

DUMP = load_dump(Path(__file__).with_name("fixtures") / "schema_dump.json")


def test_reports_the_serving_client(client: TestClient) -> None:
    reply = client.get("/healthz")

    assert reply.status_code == 200
    assert reply.json() == {
        "status": "ok",
        "chroma": "disabled",
        "retrieval_mode": "flat",
        "embed_model": MODEL_NAME,
        "dump_fingerprint": DUMP.fingerprint,
        "dump_tables": len(DUMP.tables),
        "llm": "up",
        "llm_mode": "fake",
        "result_analysis_enabled": True,
    }


def test_degrades_but_stays_200_when_the_target_is_down(client: TestClient) -> None:
    class Down:
        name = "self_hosted"

        def check_models(self, timeout_s: float = 2.0) -> None:
            raise LLMError("LLM_UNAVAILABLE", "connect", "unreachable")

        def complete(self, *args: object, **kwargs: object) -> None:
            raise LLMError("LLM_UNAVAILABLE", "connect", "unreachable")

        def close(self) -> None:
            pass

    client.app.state.llm = Down()  # type: ignore[attr-defined]

    reply = client.get("/healthz")

    assert reply.status_code == 200
    body = reply.json()
    assert body["status"] == "degraded"
    assert body["llm"] == "down"
    # The mode comes from the client in use, not from settings it may have drifted from.
    assert body["llm_mode"] == "self_hosted"


def test_a_down_chroma_degrades_a_retrieval_mode_but_stays_200(client: TestClient, monkeypatch) -> None:
    client.app.state.settings = Settings(
        ai_internal_token="t" * 32, llm_mode="fake", retrieval_mode="full"
    )
    monkeypatch.setattr("app.api.health.heartbeat", lambda settings, timeout_s=2.0: False)

    reply = client.get("/healthz")

    assert reply.status_code == 200
    body = reply.json()
    assert body["chroma"] == "down"
    assert body["retrieval_mode"] == "full"
    assert body["status"] == "degraded"


def test_a_live_chroma_keeps_the_status_ok(client: TestClient, monkeypatch) -> None:
    client.app.state.settings = Settings(
        ai_internal_token="t" * 32, llm_mode="fake", retrieval_mode="ddl"
    )
    monkeypatch.setattr("app.api.health.heartbeat", lambda settings, timeout_s=2.0: True)

    body = client.get("/healthz").json()

    assert (body["status"], body["chroma"], body["retrieval_mode"]) == ("ok", "up", "ddl")


def test_canonical_full_reports_chroma_disabled_and_ok(client: TestClient) -> None:
    client.app.state.settings = Settings(
        ai_internal_token="t" * 32, llm_mode="fake", retrieval_mode="canonical_full"
    )

    body = client.get("/healthz").json()

    assert (body["status"], body["chroma"], body["retrieval_mode"]) == (
        "ok",
        "disabled",
        "canonical_full",
    )
