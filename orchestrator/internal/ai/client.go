// Package ai is the HTTP client for the Python engine's generate, mention, and feedback endpoints.
package ai

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/ozguragain/yuna/orchestrator/internal/config"
	"github.com/ozguragain/yuna/orchestrator/internal/stats"
)

// apiErrorMaxBody keeps a chatty upstream from filling the log line.
const apiErrorMaxBody = 512

type Options struct {
	TopKExamples *int `json:"top_k_examples,omitempty"`
}

type PreviousAttempt struct {
	SQL   string `json:"sql"`
	Error string `json:"error"`
}

type Request struct {
	RequestID       string           `json:"request_id"`
	Question        string           `json:"question"`
	UserContext     *UserContext     `json:"user_context,omitempty"`
	Options         Options          `json:"options,omitempty"`
	PreviousAttempt *PreviousAttempt `json:"previous_attempt,omitempty"`
}

// UserContext carries locale and actor role; the engine defaults to tr and member when absent.
type UserContext struct {
	Locale string `json:"locale,omitempty"`
	Role   string `json:"role,omitempty"`
}

// Response mirrors GenerateResponse in ai-engine/app/schemas.py.
type Response struct {
	RequestID         string      `json:"request_id"`
	SQL                string      `json:"sql"`
	SQLTables          []string    `json:"sql_tables,omitempty"`
	TimeSeriesEligible bool        `json:"time_series_eligible,omitempty"`
	PrimaryMetric      string      `json:"primary_metric,omitempty"`
	NonAdditiveColumns []string    `json:"non_additive_columns,omitempty"`
	Explanation        string      `json:"explanation"`
	ContextRefs       ContextRefs `json:"context_refs"`
	RetrievalFallback bool        `json:"retrieval_fallback"`
	PromptChars       int         `json:"prompt_chars"`
	PromptVersion     string      `json:"prompt_version,omitempty"`
	ReferenceDate     string      `json:"reference_date,omitempty"`
	MinDistance       *float64    `json:"min_distance,omitempty"`
	PromptTokens      *int        `json:"prompt_tokens,omitempty"`
	CachedTokens      *int        `json:"cached_tokens,omitempty"`
	CacheHitRatio     *float64    `json:"cache_hit_ratio,omitempty"`
	ASTRetried        bool        `json:"ast_retried,omitempty"`
	RetryThinking     bool        `json:"retry_thinking,omitempty"`
	GuardUnknown      int         `json:"guard_unknown,omitempty"`
	Model             Model       `json:"model"`
	LatencyMS         int         `json:"latency_ms"`
}

type ContextRefs struct {
	Glossary []string `json:"glossary"`
	Tables   []string `json:"tables"`
	Examples []string `json:"examples"`
}

type Model struct {
	Provider string `json:"provider"`
	Name     string `json:"name"`
}

// PriorReport carries metadata only (never row values) for a thread's latest published report.
type PriorReport struct {
	Question    string   `json:"question"`
	SQL         string   `json:"sql"`
	Explanation string   `json:"explanation,omitempty"`
	Columns     []string `json:"columns,omitempty"`
	Tables      []string `json:"tables,omitempty"`
	RowCount    int      `json:"row_count"`
}

// ThreadSQLTurn mirrors ThreadSQLTurn in ai-engine/app/schemas.py (compressed SQL history).
type ThreadSQLTurn struct {
	Question string   `json:"question"`
	SQL      string   `json:"sql"`
	Tables   []string `json:"tables,omitempty"`
}

// RewriteContext mirrors RewriteContext in ai-engine/app/schemas.py so retries
// preserve pre-retrieval rewriting without an extra rewriter LLM call.
type RewriteContext struct {
	IsFollowup      bool     `json:"is_followup"`
	IsDiagnostic    bool     `json:"is_diagnostic,omitempty"`
	StandaloneQuery string   `json:"standalone_query"`
	Keywords        []string `json:"keywords,omitempty"`
}

// ThreadTurn mirrors ThreadTurn in ai-engine/app/schemas.py (metadata only, no rows).
type ThreadTurn struct {
	Speaker string `json:"speaker"`
	Actor   string `json:"actor,omitempty"`
	Intent  string `json:"intent,omitempty"`
	Text    string `json:"text"`
}

// MentionRequest mirrors MentionRequest in ai-engine/app/schemas.py.
type MentionRequest struct {
	RequestID       string           `json:"request_id"`
	Message         string           `json:"message"`
	UserContext     *UserContext     `json:"user_context,omitempty"`
	Options         Options          `json:"options,omitempty"`
	PriorReport     *PriorReport     `json:"prior_report,omitempty"`
	ThreadHistory   []ThreadSQLTurn  `json:"thread_history,omitempty"`
	ThreadTurns     []ThreadTurn     `json:"thread_turns,omitempty"`
	PreviousAttempt *PreviousAttempt `json:"previous_attempt,omitempty"`
	RewriteContext  *RewriteContext  `json:"rewrite_context,omitempty"`
}

// MentionResponse mirrors MentionResponse in ai-engine/app/schemas.py.
type MentionResponse struct {
	RequestID         string      `json:"request_id"`
	Intent            string      `json:"intent"`
	SQL                string      `json:"sql,omitempty"`
	SQLTables          []string    `json:"sql_tables,omitempty"`
	TimeSeriesEligible bool        `json:"time_series_eligible,omitempty"`
	PrimaryMetric      string      `json:"primary_metric,omitempty"`
	NonAdditiveColumns []string    `json:"non_additive_columns,omitempty"`
	Explanation        string      `json:"explanation,omitempty"`
	Reply             string      `json:"reply,omitempty"`
	ContextRefs       ContextRefs `json:"context_refs"`
	RetrievalFallback bool        `json:"retrieval_fallback"`
	PromptChars       int         `json:"prompt_chars"`
	PromptVersion     string      `json:"prompt_version,omitempty"`
	ReferenceDate     string      `json:"reference_date,omitempty"`
	MinDistance       *float64    `json:"min_distance,omitempty"`
	PromptTokens      *int        `json:"prompt_tokens,omitempty"`
	CachedTokens      *int        `json:"cached_tokens,omitempty"`
	CacheHitRatio     *float64    `json:"cache_hit_ratio,omitempty"`
	ASTRetried        bool        `json:"ast_retried,omitempty"`
	SameSQLRetry      bool        `json:"same_sql_retry,omitempty"`
	RetryThinking     bool        `json:"retry_thinking,omitempty"`
	GuardUnknown      int         `json:"guard_unknown,omitempty"`
	Rewritten         bool        `json:"rewritten,omitempty"`
	IsFollowup        *bool       `json:"is_followup,omitempty"`
	IsDiagnostic      bool        `json:"is_diagnostic,omitempty"`
	RewriteFallback   bool        `json:"rewrite_fallback,omitempty"`
	StandaloneQuery   string      `json:"standalone_query,omitempty"`
	RewriteKeywords   []string    `json:"rewrite_keywords,omitempty"`
	Model             Model       `json:"model"`
	LatencyMS         int         `json:"latency_ms"`
}

// AnalyzeRequest mirrors AnalyzeRequest in ai-engine/app/schemas.py.
type AnalyzeRequest struct {
	RequestID      string        `json:"request_id"`
	Mode           string        `json:"mode"` // "inline" or "deep"
	Question       string        `json:"question"`
	ReportQuestion string        `json:"report_question"`
	SQL            string        `json:"sql"`
	Columns        []string      `json:"columns"`
	Rows           [][]string    `json:"rows"`
	RowCount       int           `json:"row_count"`
	Truncated      bool          `json:"truncated"`
	Stats          stats.Summary `json:"stats"`
	UserContext    *UserContext  `json:"user_context,omitempty"`
}

// AnalyzeResponse mirrors AnalyzeResponse in ai-engine/app/schemas.py.
type AnalyzeResponse struct {
	RequestID         string   `json:"request_id"`
	Mode              string   `json:"mode"`
	Summary           string   `json:"summary"`
	Highlights        []string `json:"highlights,omitempty"`
	Caveats           []string `json:"caveats,omitempty"`
	FidelityOK        bool     `json:"fidelity_ok"`
	FallbackRequired  bool     `json:"fallback_required,omitempty"`
	UngroundedNumbers []string `json:"ungrounded_numbers,omitempty"`
	PromptTokens      *int     `json:"prompt_tokens,omitempty"`
	CachedTokens      *int     `json:"cached_tokens,omitempty"`
	CacheHitRatio     *float64 `json:"cache_hit_ratio,omitempty"`
	Model             Model    `json:"model"`
	LatencyMS         int      `json:"latency_ms"`
}

// Execution carries counts only; row values never cross the Go -> Python seam.
type Execution struct {
	Success    bool `json:"success"`
	RowCount   int  `json:"row_count"`
	DurationMS int  `json:"duration_ms"`
}

// FeedbackRequest mirrors FeedbackRequest in ai-engine/app/schemas.py.
type FeedbackRequest struct {
	RequestID string     `json:"request_id"`
	Question  string     `json:"question"`
	SQL       string     `json:"sql"`
	Verdict   string     `json:"verdict"`
	Locale    string     `json:"locale,omitempty"`
	Execution *Execution `json:"execution,omitempty"`
}

// FeedbackResponse mirrors FeedbackResponse in ai-engine/app/schemas.py.
type FeedbackResponse struct {
	Stored    bool   `json:"stored"`
	ExampleID string `json:"example_id,omitempty"`
}

// HealthStatus mirrors HealthResponse in ai-engine/app/schemas.py.
type HealthStatus struct {
	Status                string `json:"status"`
	Chroma                string `json:"chroma"`
	RetrievalMode         string `json:"retrieval_mode"`
	EmbedModel            string `json:"embed_model"`
	DumpFingerprint       string `json:"dump_fingerprint"`
	DumpTables            int    `json:"dump_tables"`
	LLM                   string `json:"llm"`
	LLMMode               string `json:"llm_mode"`
	ResultAnalysisEnabled bool   `json:"result_analysis_enabled"`
}

// FeedbackItem mirrors FeedbackItem in ai-engine/app/schemas.py.
type FeedbackItem struct {
	ExampleID         string   `json:"example_id"`
	Origin            string   `json:"origin"`
	Lang              string   `json:"lang"`
	Question          string   `json:"question"`
	SQL               string   `json:"sql"`
	Tables            []string `json:"tables"`
	SchemaFingerprint string   `json:"schema_fingerprint"`
	RequestID         string   `json:"request_id"`
	CreatedAt         string   `json:"created_at"`
}

// FeedbackListResponse mirrors FeedbackListResponse in ai-engine/app/schemas.py.
type FeedbackListResponse struct {
	Items []FeedbackItem `json:"items"`
	Total int            `json:"total"`
}

// FeedbackDeleteResponse mirrors FeedbackDeleteResponse in ai-engine/app/schemas.py.
type FeedbackDeleteResponse struct {
	Deleted   bool   `json:"deleted"`
	ExampleID string `json:"example_id"`
}

// SchemaForeignKey mirrors SchemaForeignKey in ai-engine/app/schemas.py.
type SchemaForeignKey struct {
	Table  string `json:"table"`
	Column string `json:"column"`
}

// SchemaColumn mirrors SchemaColumnInfo in ai-engine/app/schemas.py.
type SchemaColumn struct {
	Name     string            `json:"name"`
	Type     string            `json:"type"`
	Nullable bool              `json:"nullable"`
	PK       bool              `json:"pk"`
	FK       *SchemaForeignKey `json:"fk,omitempty"`
	Comment  string            `json:"comment,omitempty"`
}

// SchemaTable mirrors SchemaTableInfo in ai-engine/app/schemas.py.
type SchemaTable struct {
	Name    string         `json:"name"`
	Comment string         `json:"comment,omitempty"`
	Columns []SchemaColumn `json:"columns"`
}

// SchemaSource mirrors SchemaSourceInfo in ai-engine/app/schemas.py.
type SchemaSource struct {
	Database   string `json:"database"`
	SchemaName string `json:"schema_name"`
	Tool       string `json:"tool"`
}

// SchemaResponse mirrors SchemaResponse in ai-engine/app/schemas.py.
type SchemaResponse struct {
	Version            int           `json:"version"`
	GeneratedAt        string        `json:"generated_at"`
	Source             SchemaSource  `json:"source"`
	Fingerprint        string        `json:"fingerprint"`
	RetrievalMode      string        `json:"retrieval_mode"`
	TableCount         int           `json:"table_count"`
	ColumnCount        int           `json:"column_count"`
	GlossaryTermsCount int           `json:"glossary_terms_count"`
	Tables             []SchemaTable `json:"tables"`
}

// ErrInvalidExampleID is returned when an example_id fails path-safety validation.
var ErrInvalidExampleID = errors.New("ai: invalid example id")

// ValidExampleID enforces a strict, path-safe identifier shape (1..64 chars,
// ASCII letters/digits/._-, no ".." traversal).
func ValidExampleID(id string) bool {
	if len(id) < 1 || len(id) > 64 || strings.Contains(id, "..") {
		return false
	}
	for i := 0; i < len(id); i++ {
		ch := id[i]
		ok := (ch >= 'a' && ch <= 'z') ||
			(ch >= 'A' && ch <= 'Z') ||
			(ch >= '0' && ch <= '9') ||
			ch == '_' || ch == '-' || ch == '.'
		if !ok {
			return false
		}
	}
	return true
}

// APIError is the engine's envelope: the code is stable, the message is for humans.
type APIError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Status  int    `json:"-"`
}

func (e *APIError) Error() string {
	return fmt.Sprintf("%s (%d): %s", e.Code, e.Status, e.Message)
}

type Client struct {
	base  *url.URL
	token config.Secret
	http  *http.Client
}

func New(cfg config.AI) *Client {
	return &Client{
		base:  cfg.BaseURL,
		token: cfg.Token,
		http:  &http.Client{Timeout: cfg.Timeout},
	}
}

// NewRequestID returns the req_ + 12 hex shape the engine validates.
func NewRequestID() string {
	var raw [6]byte
	// crypto/rand.Read never fails on a supported platform; a panic here is honest.
	if _, err := rand.Read(raw[:]); err != nil {
		panic(fmt.Sprintf("crypto/rand: %v", err))
	}
	return "req_" + hex.EncodeToString(raw[:])
}

func (c *Client) Generate(ctx context.Context, req Request) (Response, error) {
	if req.RequestID == "" {
		req.RequestID = NewRequestID()
	}
	body, err := json.Marshal(req)
	if err != nil {
		return Response{}, fmt.Errorf("encode: %w", err)
	}

	endpoint := c.base.JoinPath("/v1/sql/generate")
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String(), bytes.NewReader(body))
	if err != nil {
		return Response{}, fmt.Errorf("request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("X-Internal-Token", c.token.Reveal())

	reply, err := c.http.Do(httpReq)
	if err != nil {
		return Response{}, fmt.Errorf("generate: %w", err)
	}
	defer reply.Body.Close()

	if reply.StatusCode != http.StatusOK {
		return Response{}, decodeError(reply)
	}
	var out Response
	if err := json.NewDecoder(reply.Body).Decode(&out); err != nil {
		return Response{}, fmt.Errorf("decode: %w", err)
	}
	return out, nil
}

// Mention routes an @Yuna message through ai-engine's single-pass mention endpoint.
func (c *Client) Mention(ctx context.Context, req MentionRequest) (MentionResponse, error) {
	if req.RequestID == "" {
		req.RequestID = NewRequestID()
	}
	body, err := json.Marshal(req)
	if err != nil {
		return MentionResponse{}, fmt.Errorf("encode: %w", err)
	}

	endpoint := c.base.JoinPath("/v1/mention")
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String(), bytes.NewReader(body))
	if err != nil {
		return MentionResponse{}, fmt.Errorf("request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("X-Internal-Token", c.token.Reveal())

	reply, err := c.http.Do(httpReq)
	if err != nil {
		return MentionResponse{}, fmt.Errorf("mention: %w", err)
	}
	defer reply.Body.Close()

	if reply.StatusCode != http.StatusOK {
		return MentionResponse{}, decodeError(reply)
	}
	var out MentionResponse
	if err := json.NewDecoder(reply.Body).Decode(&out); err != nil {
		return MentionResponse{}, fmt.Errorf("decode: %w", err)
	}
	return out, nil
}

// Feedback posts an approved or rejected verdict to ai-engine's learning loop.
func (c *Client) Feedback(ctx context.Context, req FeedbackRequest) (FeedbackResponse, error) {
	if req.RequestID == "" {
		req.RequestID = NewRequestID()
	}
	body, err := json.Marshal(req)
	if err != nil {
		return FeedbackResponse{}, fmt.Errorf("encode: %w", err)
	}

	endpoint := c.base.JoinPath("/v1/feedback")
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String(), bytes.NewReader(body))
	if err != nil {
		return FeedbackResponse{}, fmt.Errorf("request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("X-Internal-Token", c.token.Reveal())

	reply, err := c.http.Do(httpReq)
	if err != nil {
		return FeedbackResponse{}, fmt.Errorf("feedback: %w", err)
	}
	defer reply.Body.Close()

	if reply.StatusCode != http.StatusOK {
		return FeedbackResponse{}, decodeError(reply)
	}
	var out FeedbackResponse
	if err := json.NewDecoder(reply.Body).Decode(&out); err != nil {
		return FeedbackResponse{}, fmt.Errorf("decode: %w", err)
	}
	return out, nil
}

// Analyze calls POST /v1/analyze to narrate a PII-redacted result table and
// deterministic Go stats (gated by ALLOW_EXTERNAL_RESULT_ANALYSIS on both sides).
func (c *Client) Analyze(ctx context.Context, req AnalyzeRequest) (AnalyzeResponse, error) {
	if req.RequestID == "" {
		req.RequestID = NewRequestID()
	}
	if req.Mode == "" {
		req.Mode = "deep"
	}
	body, err := json.Marshal(req)
	if err != nil {
		return AnalyzeResponse{}, fmt.Errorf("encode: %w", err)
	}

	endpoint := c.base.JoinPath("/v1/analyze")
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String(), bytes.NewReader(body))
	if err != nil {
		return AnalyzeResponse{}, fmt.Errorf("request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("X-Internal-Token", c.token.Reveal())
	httpReq.Header.Set("X-Request-ID", req.RequestID)

	reply, err := c.http.Do(httpReq)
	if err != nil {
		return AnalyzeResponse{}, fmt.Errorf("analyze: %w", err)
	}
	defer reply.Body.Close()

	if reply.StatusCode != http.StatusOK {
		return AnalyzeResponse{}, decodeError(reply)
	}
	var out AnalyzeResponse
	if err := json.NewDecoder(reply.Body).Decode(&out); err != nil {
		return AnalyzeResponse{}, fmt.Errorf("decode: %w", err)
	}
	return out, nil
}

func (c *Client) doJSON(ctx context.Context, method string, endpoint *url.URL, sendToken bool, label string, out any) error {
	httpReq, err := http.NewRequestWithContext(ctx, method, endpoint.String(), nil)
	if err != nil {
		return fmt.Errorf("request: %w", err)
	}
	if sendToken {
		httpReq.Header.Set("X-Internal-Token", c.token.Reveal())
	}

	reply, err := c.http.Do(httpReq)
	if err != nil {
		return fmt.Errorf("%s: %w", label, err)
	}
	defer reply.Body.Close()

	if reply.StatusCode != http.StatusOK {
		return decodeError(reply)
	}
	if err := json.NewDecoder(reply.Body).Decode(out); err != nil {
		return fmt.Errorf("decode: %w", err)
	}
	return nil
}

// Health fetches GET /healthz from ai-engine.
func (c *Client) Health(ctx context.Context) (HealthStatus, error) {
	var out HealthStatus
	if err := c.doJSON(ctx, http.MethodGet, c.base.JoinPath("/healthz"), false, "health", &out); err != nil {
		return HealthStatus{}, err
	}
	return out, nil
}

// ListFeedback fetches GET /v1/feedback?origin=... from ai-engine.
func (c *Client) ListFeedback(ctx context.Context, origin string) (FeedbackListResponse, error) {
	origin = strings.TrimSpace(origin)
	if origin == "" {
		origin = "all"
	}
	switch origin {
	case "all", "seed", "feedback":
	default:
		return FeedbackListResponse{}, fmt.Errorf("invalid origin %q", origin)
	}

	endpoint := c.base.JoinPath("/v1/feedback")
	q := endpoint.Query()
	q.Set("origin", origin)
	endpoint.RawQuery = q.Encode()

	var out FeedbackListResponse
	if err := c.doJSON(ctx, http.MethodGet, endpoint, true, "list feedback", &out); err != nil {
		return FeedbackListResponse{}, err
	}
	if out.Items == nil {
		out.Items = []FeedbackItem{}
	}
	return out, nil
}

// DeleteFeedback sends DELETE /v1/feedback/{example_id} to ai-engine.
func (c *Client) DeleteFeedback(ctx context.Context, exampleID string) (FeedbackDeleteResponse, error) {
	if !ValidExampleID(exampleID) {
		return FeedbackDeleteResponse{}, fmt.Errorf("%w: %q", ErrInvalidExampleID, exampleID)
	}

	endpoint := c.base.JoinPath("/v1/feedback", url.PathEscape(exampleID))
	var out FeedbackDeleteResponse
	if err := c.doJSON(ctx, http.MethodDelete, endpoint, true, "delete feedback", &out); err != nil {
		return FeedbackDeleteResponse{}, err
	}
	return out, nil
}

// Schema fetches the read-only catalog and fingerprint from GET /v1/schema.
func (c *Client) Schema(ctx context.Context) (SchemaResponse, error) {
	var out SchemaResponse
	if err := c.doJSON(ctx, http.MethodGet, c.base.JoinPath("/v1/schema"), true, "schema", &out); err != nil {
		return SchemaResponse{}, err
	}
	if out.Tables == nil {
		out.Tables = []SchemaTable{}
	}
	return out, nil
}

func decodeError(reply *http.Response) error {
	var envelope struct {
		RequestID string    `json:"request_id"`
		Error     *APIError `json:"error"`
	}
	raw, _ := io.ReadAll(io.LimitReader(reply.Body, apiErrorMaxBody))
	if err := json.Unmarshal(raw, &envelope); err != nil || envelope.Error == nil {
		// Not our envelope (a proxy page, a restart); keep the status, drop the HTML.
		return &APIError{
			Code:    "UNEXPECTED",
			Status:  reply.StatusCode,
			Message: http.StatusText(reply.StatusCode),
		}
	}
	envelope.Error.Status = reply.StatusCode
	return envelope.Error
}

// IsCode reports whether err is the engine's error with that code.
func IsCode(err error, code string) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.Code == code
}
