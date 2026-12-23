"""Process configuration.

The only module that reads the environment. Everything else takes a Settings, so a
missing or malformed value fails the boot instead of one request at a time.
"""

from __future__ import annotations

import os
from datetime import date
from functools import lru_cache
from pathlib import Path
from typing import Final, Literal, Mapping, cast

from pydantic import BaseModel, ConfigDict, Field, field_validator, model_validator

from app.schemas import LLMMode

# Same floor as Go's internal/config: it is the only credential the two share.
MIN_TOKEN_LENGTH: Final = 16

DEFAULT_CHROMA_URL: Final = "http://chromadb:8000"
DEFAULT_DUMP_PATH: Final = Path("/data/schema_dump.json")
DEFAULT_GLOSSARY_PATH: Final = Path("/data/glossary.yaml")
DEFAULT_EXAMPLES_PATH: Final = Path("/data/seed_examples.yaml")

RetrievalMode = Literal["flat", "canonical_full", "ddl", "ddl+glossary", "full"]
IdentifierMode = Literal["off", "log", "enforce"]
ThinkingMode = Literal["off", "on"]


class Settings(BaseModel):
    model_config = ConfigDict(frozen=True, extra="forbid")

    ai_internal_token: str = Field(repr=False)
    llm_mode: LLMMode = "self_hosted"
    llm_base_url: str = ""
    llm_model: str = ""
    llm_api_key: str = Field(default="", repr=False)
    llm_timeout_s: float = Field(default=60.0, gt=0)
    llm_max_tokens: int = Field(default=1024, gt=0)
    # External providers load weights on the first request: 110s cold on NIM, 1s
    # warm. The boot self-test needs its own budget, separate from the question path.
    llm_probe_timeout_s: float = Field(default=30.0, gt=0)
    llm_thinking: ThinkingMode | None = None
    llm_thinking_budget: int | None = Field(default=None, ge=1)
    llm_thinking_on_retry: bool = True
    llm_thinking_retry_budget: int = Field(default=256, ge=1)
    llm_keep_alive: str = ""
    chroma_url: str = DEFAULT_CHROMA_URL
    dump_path: Path = DEFAULT_DUMP_PATH
    glossary_path: Path = DEFAULT_GLOSSARY_PATH
    examples_path: Path = DEFAULT_EXAMPLES_PATH
    retrieval_mode: RetrievalMode = "full"
    examples_max_distance: float = Field(default=0.45, ge=0.0, le=2.0)
    feedback_dedup_distance: float = Field(default=0.08, ge=0.0, le=2.0)
    max_flat_tables: int = Field(default=30, ge=1)
    glossary_sql_hints: bool = False
    reference_date: date | None = None
    sql_guard_identifiers: IdentifierMode = "enforce"
    allow_volatile_time_funcs: bool = False
    allow_external_result_analysis: bool = False
    rewriter_enabled: bool = True
    rewriter_model: str = ""
    rewriter_timeout_s: float = Field(default=8.0, gt=0)
    rewriter_max_tokens: int = Field(default=256, gt=0)
    fake_fixtures: Path | None = None

    @property
    def result_analysis_enabled(self) -> bool:
        return self.llm_mode in ("self_hosted", "fake") or self.allow_external_result_analysis

    @field_validator("ai_internal_token")
    @classmethod
    def _token_floor(cls, value: str) -> str:
        if len(value) < MIN_TOKEN_LENGTH:
            raise ValueError(
                f"AI_INTERNAL_TOKEN: {len(value)} chars: minimum {MIN_TOKEN_LENGTH} "
                "(e.g. openssl rand -hex 32)"
            )
        return value

    @model_validator(mode="after")
    def _llm_contract(self) -> Settings:
        # fake is offline by design, so the transport fields are optional there.
        if self.llm_mode == "fake":
            if self.fake_fixtures is not None and not self.fake_fixtures.is_dir():
                raise ValueError(f"FAKE_FIXTURES: not a directory: {self.fake_fixtures}")
            return self
        if not self.llm_base_url:
            raise ValueError("LLM_BASE_URL: required unless LLM_MODE=fake")
        # Adapter and health probe concatenate /chat/completions onto this base.
        if not self.llm_base_url.endswith("/v1"):
            raise ValueError("LLM_BASE_URL: must end with /v1")
        if not self.llm_model:
            raise ValueError("LLM_MODEL: required unless LLM_MODE=fake")
        if self.llm_mode == "external_api" and not self.llm_api_key:
            raise ValueError("LLM_API_KEY: required for LLM_MODE=external_api")
        return self

    @classmethod
    def from_env(cls, env: Mapping[str, str] | None = None) -> Settings:
        source = os.environ if env is None else env
        return cls(
            ai_internal_token=_raw(source, "AI_INTERNAL_TOKEN"),
            llm_mode=cast(LLMMode, _raw(source, "LLM_MODE", "self_hosted").lower()),
            llm_base_url=_raw(source, "LLM_BASE_URL").rstrip("/"),
            llm_model=_raw(source, "LLM_MODEL"),
            llm_api_key=_raw(source, "LLM_API_KEY"),
            llm_timeout_s=_number(source, "LLM_TIMEOUT_S", "60", float),
            llm_max_tokens=_number(source, "LLM_MAX_TOKENS", "1024", int),
            llm_probe_timeout_s=_number(source, "LLM_PROBE_TIMEOUT_S", "30", float),
            llm_thinking=_thinking(source, "LLM_THINKING"),
            llm_thinking_budget=_opt_int(source, "LLM_THINKING_BUDGET"),
            llm_thinking_on_retry=_flag(source, "LLM_THINKING_ON_RETRY", True),
            llm_thinking_retry_budget=_number(source, "LLM_THINKING_RETRY_BUDGET", "256", int),
            llm_keep_alive=_raw(source, "LLM_KEEP_ALIVE"),
            chroma_url=_raw(source, "CHROMA_URL", DEFAULT_CHROMA_URL).rstrip("/"),
            dump_path=_path(source, "DUMP_PATH") or DEFAULT_DUMP_PATH,
            glossary_path=_path(source, "GLOSSARY_PATH") or DEFAULT_GLOSSARY_PATH,
            examples_path=_path(source, "EXAMPLES_PATH") or DEFAULT_EXAMPLES_PATH,
            retrieval_mode=cast(
                RetrievalMode, _raw(source, "RETRIEVAL_MODE", "full").lower()
            ),
            examples_max_distance=_number(source, "EXAMPLES_MAX_DISTANCE", "0.45", float),
            feedback_dedup_distance=_number(source, "FEEDBACK_DEDUP_DISTANCE", "0.08", float),
            max_flat_tables=_number(source, "MAX_FLAT_TABLES", "30", int),
            glossary_sql_hints=_flag(source, "GLOSSARY_SQL_HINTS", False),
            reference_date=_opt_date(source, "REFERENCE_DATE"),
            sql_guard_identifiers=cast(
                IdentifierMode, _raw(source, "SQL_GUARD_IDENTIFIERS", "enforce").lower()
            ),
            allow_volatile_time_funcs=_flag(source, "ALLOW_VOLATILE_TIME_FUNCS", False),
            allow_external_result_analysis=_flag(source, "ALLOW_EXTERNAL_RESULT_ANALYSIS", False),
            rewriter_enabled=_flag(source, "REWRITER_ENABLED", True),
            rewriter_model=_raw(source, "REWRITER_MODEL"),
            rewriter_timeout_s=_number(source, "REWRITER_TIMEOUT_S", "8", float),
            rewriter_max_tokens=_number(source, "REWRITER_MAX_TOKENS", "256", int),
            fake_fixtures=_path(source, "FAKE_FIXTURES"),
        )


def _raw(env: Mapping[str, str], key: str, default: str = "") -> str:
    return (env.get(key) or "").strip() or default


def _path(env: Mapping[str, str], key: str) -> Path | None:
    raw = _raw(env, key)
    return Path(raw) if raw else None


def _flag(env: Mapping[str, str], key: str, default: bool) -> bool:
    raw = _raw(env, key).lower()
    if not raw:
        return default
    if raw in ("1", "true", "yes", "on"):
        return True
    if raw in ("0", "false", "no", "off"):
        return False
    raise ValueError(f"{key}: expected boolean (true/false), got {raw!r}")


def _number[Num: (float, int)](
    env: Mapping[str, str], key: str, default: str, as_type: type[Num]
) -> Num:
    raw = _raw(env, key, default)
    try:
        return as_type(raw)
    except ValueError:
        raise ValueError(f"{key}: expected a number, got {raw!r}") from None


def _opt_int(env: Mapping[str, str], key: str) -> int | None:
    raw = _raw(env, key)
    if not raw:
        return None
    try:
        return int(raw)
    except ValueError:
        raise ValueError(f"{key}: expected an integer, got {raw!r}") from None


def _opt_date(env: Mapping[str, str], key: str) -> date | None:
    raw = _raw(env, key)
    if not raw:
        return None
    try:
        return date.fromisoformat(raw)
    except ValueError:
        raise ValueError(f"{key}: expected YYYY-MM-DD, got {raw!r}") from None


def _thinking(env: Mapping[str, str], key: str) -> ThinkingMode | None:
    raw = _raw(env, key).lower()
    if not raw:
        return None
    if raw in ("on", "true", "1", "yes"):
        return "on"
    if raw in ("off", "false", "0", "no"):
        return "off"
    raise ValueError(f"{key}: expected on/off, got {raw!r}")


@lru_cache(maxsize=1)
def get_settings() -> Settings:
    return Settings.from_env()
