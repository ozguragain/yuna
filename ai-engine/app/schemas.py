"""Wire contract between the Go orchestrator and this engine.

Only what crosses the process boundary lives here; retrieval and prompt types
stay in rag/ and llm/.
"""

from __future__ import annotations

from typing import Annotated, Final, Literal

from pydantic import BaseModel, ConfigDict, Field

Dialect = Literal["postgresql"]  # second dialect = widen this, not the handlers
ArtifactKind = Literal["sql"]
MentionIntent = Literal["sql_query", "meta_chat"]
Verdict = Literal["approved", "rejected"]
LLMMode = Literal["self_hosted", "external_api", "fake"]
ErrorCode = Literal[
    "NO_RELEVANT_SCHEMA",
    "OUT_OF_SCOPE",
    "NOT_FOUND",
    "LLM_UNAVAILABLE",
    "LLM_TIMEOUT",
    "RETRIEVAL_UNAVAILABLE",
    "INVALID_OUTPUT",
    "UNAUTHORIZED",
    "INVALID_REQUEST",
]

# Owning these pairings here stops a route from inventing a status for a code
# the Go client does not branch on.
ERROR_STATUS: Final[dict[str, int]] = {
    "NO_RELEVANT_SCHEMA": 422,
    "OUT_OF_SCOPE": 422,
    "NOT_FOUND": 404,
    "LLM_UNAVAILABLE": 503,
    "LLM_TIMEOUT": 504,
    "RETRIEVAL_UNAVAILABLE": 503,
    "INVALID_OUTPUT": 502,
    "UNAUTHORIZED": 401,
    "INVALID_REQUEST": 422,
}

RequestID = Annotated[str, Field(pattern=r"^req_[A-Za-z0-9]{6,64}$")]
Question = Annotated[str, Field(min_length=3, max_length=2000)]
SQLText = Annotated[str, Field(min_length=1, max_length=20_000)]
Locale = Annotated[str, Field(pattern=r"^[a-z]{2}(-[A-Za-z0-9]{2,8})*$")]


class Wire(BaseModel):
    model_config = ConfigDict(
        extra="forbid",
        frozen=True,
        str_strip_whitespace=True,
        protected_namespaces=(),  # "model" is a contract field
    )


class UserContext(Wire):
    # Retries omit it, so the field is optional rather than required.
    slack_user_id: Annotated[str, Field(min_length=1, max_length=32)] | None = None
    locale: Locale = "tr"
    role: Annotated[str, Field(min_length=1, max_length=32)] = "member"


class GenerateOptions(Wire):
    top_k_examples: int = Field(default=3, ge=0, le=10)  # 0 disables few-shot: one ablation arm
    max_rows_hint: int = Field(default=100, ge=1, le=1000)  # sizing hint only; Go caps rows


class PreviousAttempt(Wire):
    sql: SQLText
    error: Annotated[str, Field(min_length=1, max_length=2000)]


class GenerateRequest(Wire):
    request_id: RequestID
    question: Question
    dialect: Dialect = "postgresql"
    user_context: UserContext | None = None  # omitted on retry
    options: GenerateOptions = Field(default_factory=GenerateOptions)
    previous_attempt: PreviousAttempt | None = None


class ContextRefs(Wire):
    glossary: list[str] = Field(default_factory=list)
    tables: list[str] = Field(default_factory=list)
    examples: list[str] = Field(default_factory=list)


class ModelInfo(Wire):
    provider: LLMMode
    name: Annotated[str, Field(min_length=1, max_length=128)]


class GenerateResponse(Wire):
    request_id: RequestID
    kind: ArtifactKind = "sql"
    sql: SQLText
    sql_tables: list[str] = Field(default_factory=list)
    explanation: str = ""
    context_refs: ContextRefs = Field(default_factory=ContextRefs)
    # Diagnostics the eval reads back; a caller that does not care can ignore them.
    retrieval_fallback: bool = False
    prompt_chars: int = Field(default=0, ge=0)
    prompt_version: str = ""
    reference_date: str = ""
    min_distance: float | None = None
    prompt_tokens: int | None = Field(default=None, ge=0)
    cached_tokens: int | None = Field(default=None, ge=0)
    cache_hit_ratio: float | None = Field(default=None, ge=0.0, le=1.0)
    ast_retried: bool = False
    retry_thinking: bool = False
    guard_unknown: int = Field(default=0, ge=0)
    model: ModelInfo
    latency_ms: int = Field(ge=0)


class PriorReport(Wire):
    # Metadata only: row values must never cross this boundary.
    question: Annotated[str, Field(min_length=1, max_length=2000)]
    sql: SQLText
    explanation: Annotated[str, Field(max_length=2000)] = ""
    columns: list[str] = Field(default_factory=list)
    row_count: int = Field(ge=0)


class MentionRequest(Wire):
    request_id: RequestID
    message: Question
    dialect: Dialect = "postgresql"
    user_context: UserContext | None = None
    options: GenerateOptions = Field(default_factory=GenerateOptions)
    prior_report: PriorReport | None = None
    previous_attempt: PreviousAttempt | None = None


class MentionResponse(Wire):
    request_id: RequestID
    intent: MentionIntent
    sql: SQLText | None = None
    sql_tables: list[str] = Field(default_factory=list)
    explanation: str = ""
    reply: Annotated[str, Field(max_length=2000)] = ""
    context_refs: ContextRefs = Field(default_factory=ContextRefs)
    retrieval_fallback: bool = False
    prompt_chars: int = Field(default=0, ge=0)
    prompt_version: str = ""
    reference_date: str = ""
    min_distance: float | None = None
    prompt_tokens: int | None = Field(default=None, ge=0)
    cached_tokens: int | None = Field(default=None, ge=0)
    cache_hit_ratio: float | None = Field(default=None, ge=0.0, le=1.0)
    ast_retried: bool = False
    retry_thinking: bool = False
    guard_unknown: int = Field(default=0, ge=0)
    model: ModelInfo
    latency_ms: int = Field(ge=0)


class ErrorDetail(Wire):
    code: ErrorCode
    message: Annotated[str, Field(min_length=1, max_length=2000)]


class ErrorResponse(Wire):
    request_id: RequestID
    error: ErrorDetail


class Execution(Wire):
    # Counts only: row values never cross this seam.
    success: bool
    row_count: int = Field(ge=0)
    duration_ms: int = Field(ge=0)


class FeedbackRequest(Wire):
    request_id: RequestID
    question: Question
    sql: SQLText
    verdict: Verdict
    locale: Locale = "tr"
    execution: Execution | None = None  # rejected verdicts arrive before any run


class FeedbackResponse(Wire):
    stored: bool
    example_id: Annotated[str, Field(pattern=r"^ex_[A-Za-z0-9]{4,32}$")] | None = None


class FeedbackItem(Wire):
    example_id: str
    origin: str = ""
    lang: str = ""
    question: str = ""
    sql: str = ""
    tables: list[str] = Field(default_factory=list)
    schema_fingerprint: str = ""
    request_id: str = ""
    created_at: str = ""


class FeedbackListResponse(Wire):
    items: list[FeedbackItem] = Field(default_factory=list)
    total: int = Field(default=0, ge=0)


class FeedbackDeleteResponse(Wire):
    deleted: bool
    example_id: str


class HealthResponse(Wire):
    status: Literal["ok", "degraded"]
    # "disabled" means RETRIEVAL_MODE=flat: no index is consulted, so a down chroma
    # is not a degradation. The ablation harness reads these two fields back to
    # prove which arm actually ran.
    chroma: Literal["up", "down", "disabled"]
    retrieval_mode: Literal["flat", "canonical_full", "ddl", "ddl+glossary", "full"]
    embed_model: str
    dump_fingerprint: str
    dump_tables: int
    llm: Literal["up", "down"]
    llm_mode: LLMMode
