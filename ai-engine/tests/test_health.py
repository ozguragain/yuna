"""GET /healthz: reports the target's state, never fails the container."""

from __future__ import annotations

from fastapi.testclient import TestClient

from app.llm.base import LLMError


def test_reports_the_serving_client(client: TestClient) -> None:
    reply = client.get("/healthz")

    assert reply.status_code == 200
    assert reply.json() == {
        "status": "ok",
        "chroma": "disabled",
        "llm": "up",
        "llm_mode": "fake",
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
