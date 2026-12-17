// Package admin implements the optional, fail-closed loopback Admin Control Plane
// REST API (/admin/v1/*) and zero-build go:embed web console (/admin).
package admin

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/ozguragain/yuna/orchestrator/internal/ai"
	"github.com/ozguragain/yuna/orchestrator/internal/config"
	"github.com/ozguragain/yuna/orchestrator/internal/resultcache"
	yunaslack "github.com/ozguragain/yuna/orchestrator/internal/slack"
	"github.com/ozguragain/yuna/orchestrator/internal/store"
)

const aiHealthTimeout = 2 * time.Second

// Store is the read-only SQLite surface required by the Admin Control Plane.
// It never mutates requests, published_reports, or the append-only audit table.
type Store interface {
	SummaryStats(ctx context.Context) (store.AdminSummary, error)
	ListAudit(ctx context.Context, f store.AuditFilter) ([]store.AuditView, int, error)
	ListPublishedReports(ctx context.Context, limit, offset int) ([]store.PublishedReport, int, error)
}

// AIClient is the narrow ai-engine client surface needed by admin endpoints.
type AIClient interface {
	Health(ctx context.Context) (ai.HealthStatus, error)
	ListFeedback(ctx context.Context, origin string) (ai.FeedbackListResponse, error)
	DeleteFeedback(ctx context.Context, exampleID string) (ai.FeedbackDeleteResponse, error)
	Schema(ctx context.Context) (ai.SchemaResponse, error)
}

// OrchestratorHealth captures live local service state from cmd/server.
type OrchestratorHealth struct {
	SlackState       string               `json:"slack_state"`
	SlackConnections int                  `json:"slack_connections"`
	SlackSnapshots   []yunaslack.Snapshot `json:"slack_snapshots,omitempty"`
	PostgresState    string               `json:"postgres_state"`
}

// PolicyInfo exposes active privacy and zero-egress configuration flags.
type PolicyInfo struct {
	PIIMaskMode                 string `json:"pii_mask_mode"`
	LLMMode                     string `json:"llm_mode"`
	AllowExternalResultAnalysis bool   `json:"allow_external_result_analysis"`
	LLMEgressAllowed            bool   `json:"llm_egress_allowed"`
}

// Dependencies wires the admin HTTP handler without coupling to concrete servers.
type Dependencies struct {
	Token      config.Secret
	Store      Store
	AI         AIClient
	Probe      func(ctx context.Context) OrchestratorHealth
	CacheStats func(now time.Time) resultcache.StatsSnapshot
	Policy     PolicyInfo
	StartedAt  time.Time
	Now        func() time.Time
	AuditLog   io.Writer // structured stdout mutation log; defaults to os.Stdout
}

type server struct {
	deps  Dependencies
	logMu sync.Mutex
}

// NewHandler constructs the Admin Control Plane http.Handler.
func NewHandler(deps Dependencies) http.Handler {
	if deps.Now == nil {
		deps.Now = time.Now
	}
	if deps.StartedAt.IsZero() {
		deps.StartedAt = deps.Now()
	}
	if deps.AuditLog == nil {
		deps.AuditLog = os.Stdout
	}
	if deps.Probe == nil {
		deps.Probe = func(context.Context) OrchestratorHealth {
			return OrchestratorHealth{SlackState: "disabled", PostgresState: "disabled"}
		}
	}
	if deps.CacheStats == nil {
		deps.CacheStats = func(time.Time) resultcache.StatsSnapshot {
			return resultcache.StatsSnapshot{}
		}
	}

	s := &server{deps: deps}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.handleRootRedirect)
	mux.HandleFunc("GET /admin", s.handleAdminUI)
	mux.HandleFunc("GET /admin/", s.handleAdminUI)

	mux.Handle("GET /admin/v1/health", s.requireAuth(http.HandlerFunc(s.handleHealth)))
	mux.Handle("GET /admin/v1/audit", s.requireAuth(http.HandlerFunc(s.handleAudit)))
	mux.Handle("GET /admin/v1/published", s.requireAuth(http.HandlerFunc(s.handlePublished)))
	mux.Handle("GET /admin/v1/feedback", s.requireAuth(http.HandlerFunc(s.handleListFeedback)))
	mux.Handle("DELETE /admin/v1/feedback/{example_id}", s.requireAuth(http.HandlerFunc(s.handleDeleteFeedback)))
	mux.Handle("GET /admin/v1/schema", s.requireAuth(http.HandlerFunc(s.handleSchema)))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		applySecurityHeaders(w)
		if !isAllowedOrigin(r.Header.Get("Origin")) {
			writeError(w, http.StatusForbidden, "FORBIDDEN_ORIGIN", "cross-origin requests are not allowed on the loopback admin interface")
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func (s *server) requireAuth(next http.Handler) http.Handler {
	expected := s.deps.Token.Reveal()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hasForbiddenQueryToken(r) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="yuna-admin"`)
			writeError(w, http.StatusUnauthorized, "UNAUTHORIZED", "admin token must be sent via Authorization: Bearer header, never in URL query")
			return
		}
		if !validBearerToken(r, expected) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="yuna-admin"`)
			writeError(w, http.StatusUnauthorized, "UNAUTHORIZED", "missing or invalid admin bearer token")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *server) handleRootRedirect(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, "/admin", http.StatusFound)
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]string{
			"code":    code,
			"message": message,
		},
	})
}

func (s *server) logMutation(fields map[string]any) {
	line, err := json.Marshal(fields)
	if err != nil {
		return
	}
	s.logMu.Lock()
	defer s.logMu.Unlock()
	_, _ = s.deps.AuditLog.Write(append(line, '\n'))
}
