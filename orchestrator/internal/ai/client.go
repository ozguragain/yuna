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

	"github.com/ozguragain/yuna/orchestrator/internal/config"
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
	SQL               string      `json:"sql"`
	SQLTables         []string    `json:"sql_tables,omitempty"`
	Explanation       string      `json:"explanation"`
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
	RowCount    int      `json:"row_count"`
}

// MentionRequest mirrors MentionRequest in ai-engine/app/schemas.py.
type MentionRequest struct {
	RequestID       string           `json:"request_id"`
	Message         string           `json:"message"`
	UserContext     *UserContext     `json:"user_context,omitempty"`
	Options         Options          `json:"options,omitempty"`
	PriorReport     *PriorReport     `json:"prior_report,omitempty"`
	PreviousAttempt *PreviousAttempt `json:"previous_attempt,omitempty"`
}

// MentionResponse mirrors MentionResponse in ai-engine/app/schemas.py.
type MentionResponse struct {
	RequestID         string      `json:"request_id"`
	Intent            string      `json:"intent"`
	SQL               string      `json:"sql,omitempty"`
	SQLTables         []string    `json:"sql_tables,omitempty"`
	Explanation       string      `json:"explanation,omitempty"`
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
	RetryThinking     bool        `json:"retry_thinking,omitempty"`
	GuardUnknown      int         `json:"guard_unknown,omitempty"`
	Model             Model       `json:"model"`
	LatencyMS         int         `json:"latency_ms"`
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
