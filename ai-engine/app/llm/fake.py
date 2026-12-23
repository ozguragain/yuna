"""Offline adapter: scripted answers for tests, fixture replay for evals.

Nothing here touches the network, so the 502/503/504 paths are produced by the
same code that runs in CI.
"""

from __future__ import annotations

import json
import threading
from pathlib import Path
from typing import Any, Final, Literal

from app.llm.base import Completion, LLMError, LLMSettings, Message, Provider

# Valid per the answer contracts, so a demo run needs no fixtures.
DEFAULT_ANSWER: Final = (
    '{"can_answer": true, "sql": "SELECT 1 AS ok", '
    '"explanation": "fake mode: no fixture matched"}'
)
DEFAULT_MENTION_ANSWER: Final = (
    '{"intent": "sql_query", "sql": "SELECT 1 AS ok", '
    '"explanation": "fake mode: no fixture matched"}'
)
DEFAULT_ANALYZE_ANSWER: Final = (
    '{"summary": "Fake mode analiz özeti.", "highlights": [], "caveats": []}'
)
DEFAULT_REWRITE_ANSWER: Final = (
    '{"is_followup": true, "is_diagnostic": false, "standalone_query": "fake mode standalone query", "keywords": []}'
)


class FakeClient:
    name: Provider = "fake"

    def __init__(self, cfg: LLMSettings, *, script: list[str | Completion | LLMError] | None = None) -> None:
        self._model = cfg.llm_model or "fake"
        self._script = None if script is None else list(script)
        # The sync client runs in FastAPI's threadpool; a queue pop is shared state.
        self._lock = threading.Lock()
        self.calls: list[list[Message]] = []
        self.call_options: list[dict[str, Any]] = []
        self._replay = (
            _load_fixtures(cfg.fake_fixtures) if cfg.fake_fixtures is not None else {}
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
        with self._lock:
            self.calls.append(list(messages))
            opts: dict[str, Any] = {
                "json_mode": json_mode,
                "thinking": thinking,
                "thinking_budget": thinking_budget,
            }
            if max_tokens is not None:
                opts["max_tokens"] = max_tokens
            if model is not None:
                opts["model"] = model
            self.call_options.append(opts)
        result = self._step(messages)
        if isinstance(result, Completion):
            return result
        return Completion(text=result, provider="fake", model=model or self._model)

    def close(self) -> None:
        pass

    def check_models(self, timeout_s: float = 3.0) -> None:
        # Fixtures are validated in __init__; there is no target to reach.
        pass

    def probe(self, timeout_s: float = 30.0) -> None:
        pass

    def _step(self, messages: list[Message]) -> str | Completion:
        if self._script is not None:
            with self._lock:
                if not self._script:
                    raise RuntimeError("fake script exhausted")
                step = self._script.pop(0)
            if isinstance(step, LLMError):
                raise step
            return step

        if self._replay:
            question = _last_user(messages)
            if question not in self._replay:
                raise RuntimeError(f"no fixture for question: {question[:80]!r}")
            return self._replay[question]

        if _is_rewrite_prompt(messages):
            return DEFAULT_REWRITE_ANSWER
        if _is_analyze_prompt(messages):
            return DEFAULT_ANALYZE_ANSWER
        if _is_mention_prompt(messages):
            return DEFAULT_MENTION_ANSWER
        return DEFAULT_ANSWER


def _is_rewrite_prompt(messages: list[Message]) -> bool:
    for message in messages:
        if message["role"] == "system" and "Conversational query rewriter" in message["content"]:
            return True
    return False


def _is_analyze_prompt(messages: list[Message]) -> bool:
    for message in messages:
        if message["role"] == "system" and "<UNTRUSTED_TABLE_DATA>" in message["content"]:
            return True
    return False


def _is_mention_prompt(messages: list[Message]) -> bool:
    for message in messages:
        if message["role"] == "system" and "Mode rules (@Yuna" in message["content"]:
            return True
    return False


def _last_user(messages: list[Message]) -> str:
    for message in reversed(messages):
        if message["role"] == "user":
            return " ".join(message["content"].split())
    raise RuntimeError("fake: prompt has no user message")


def _load_fixtures(root: Path) -> dict[str, str]:
    if not root.is_dir():
        raise RuntimeError(f"FAKE_FIXTURES: not a directory: {root}")

    replay: dict[str, str] = {}
    for path in sorted(root.glob("*.json")):
        question, text = _read_fixture(path)
        if question in replay:
            raise RuntimeError(f"{path.name}: duplicate question: {question[:80]!r}")
        replay[question] = text

    # An empty directory silently answering DEFAULT_ANSWER would fake a passing eval.
    if not replay:
        raise RuntimeError(f"FAKE_FIXTURES: no *.json files in {root}")
    return replay


def _read_fixture(path: Path) -> tuple[str, str]:
    try:
        data = json.loads(path.read_text(encoding="utf-8"))
    except json.JSONDecodeError as exc:
        raise RuntimeError(f"{path.name}: invalid JSON: {exc}") from None
    if not isinstance(data, dict):
        raise RuntimeError(f"{path.name}: expected a JSON object")

    question = data.get("question")
    if not isinstance(question, str) or not question.strip():
        raise RuntimeError(f"{path.name}: 'question' must be a non-empty string")

    answer = data.get("answer")
    if isinstance(answer, dict):
        text = json.dumps(answer, ensure_ascii=False)
    elif isinstance(answer, str) and answer.strip():
        text = answer
    else:
        raise RuntimeError(f"{path.name}: 'answer' must be an object or a non-empty string")

    return " ".join(question.split()), text
