"""LLM adapter seam.

Every deployment speaks the same OpenAI-compatible transport, so the mode is a
label on the response rather than a branch in the code path.
"""

from __future__ import annotations

from dataclasses import dataclass
from pathlib import Path
from typing import Literal, Protocol, TypedDict

Provider = Literal["self_hosted", "external_api", "fake"]
Role = Literal["system", "user", "assistant"]

# Subset of schemas.ErrorCode that a transport may raise; routes own the HTTP status.
TransportErrorCode = Literal["LLM_UNAVAILABLE", "LLM_TIMEOUT"]

# Log-only labels; the wire contract stays free of failure taxonomy.
FailureReason = Literal[
    "auth",
    "model_not_found",
    "model_retired",
    "rate_limited",
    "timeout",
    "connect",
    "bad_request",
    "malformed",
    "budget",
    "server",
]


class LLMError(Exception):
    """Any failure to obtain a completion. `code` crosses the seam, `reason` does not."""

    def __init__(self, code: TransportErrorCode, reason: FailureReason, message: str) -> None:
        super().__init__(message)
        self.code: TransportErrorCode = code
        self.reason: FailureReason = reason


class Message(TypedDict):
    role: Role
    content: str


@dataclass(frozen=True, slots=True)
class Completion:
    text: str
    provider: Provider
    model: str
    prompt_tokens: int | None = None
    cached_tokens: int | None = None
    completion_tokens: int | None = None


class LLMClient(Protocol):
    name: Provider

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
        """Raises LLMError; never returns a half-parsed or truncated payload silently."""
        ...

    def close(self) -> None:
        """Releases pooled connections; the lifespan owns the client."""
        ...

    def check_models(self, timeout_s: float = 3.0) -> None:
        """Raises LLMError unless the target serves LLM_MODEL; spends no tokens."""
        ...

    def probe(self, timeout_s: float = 30.0) -> None:
        """Boot self-test: check_models plus a one-token completion."""
        ...


class LLMSettings(Protocol):
    """The adapter's slice of app.config.Settings, mirroring the LLM_* env names."""

    llm_mode: Provider
    llm_base_url: str
    llm_model: str
    llm_api_key: str
    llm_max_tokens: int
    llm_timeout_s: float
    llm_thinking: Literal["off", "on"] | None
    llm_thinking_budget: int | None
    fake_fixtures: Path | None


def build_client(cfg: LLMSettings) -> LLMClient:
    # Deferred: the concrete clients import this module for Completion/LLMError.
    if cfg.llm_mode == "fake":
        from app.llm.fake import FakeClient

        return FakeClient(cfg)
    if cfg.llm_mode in ("self_hosted", "external_api"):
        from app.llm.openai_compat import OpenAICompatClient

        return OpenAICompatClient(cfg)
    raise ValueError(f"unknown LLM_MODE: {cfg.llm_mode!r}")
