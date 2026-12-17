package admin

import (
	"context"
	"errors"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/ozguragain/yuna/orchestrator/internal/ai"
	"github.com/ozguragain/yuna/orchestrator/internal/resultcache"
	"github.com/ozguragain/yuna/orchestrator/internal/store"
)

type aiHealthView struct {
	Status                string `json:"status"`
	Chroma                string `json:"chroma,omitempty"`
	RetrievalMode         string `json:"retrieval_mode,omitempty"`
	EmbedModel            string `json:"embed_model,omitempty"`
	DumpFingerprint       string `json:"dump_fingerprint,omitempty"`
	DumpTables            int    `json:"dump_tables,omitempty"`
	LLM                   string `json:"llm,omitempty"`
	LLMMode               string `json:"llm_mode,omitempty"`
	ResultAnalysisEnabled *bool  `json:"result_analysis_enabled,omitempty"`
	Error                 string `json:"error,omitempty"`
}

type healthPayload struct {
	Status       string                    `json:"status"`
	Now          time.Time                 `json:"now"`
	StartedAt    time.Time                 `json:"started_at"`
	UptimeSec    int64                     `json:"uptime_seconds"`
	GoVersion    string                    `json:"go_version"`
	Orchestrator OrchestratorHealth        `json:"orchestrator"`
	Cache        resultcache.StatsSnapshot `json:"cache"`
	Policy       PolicyInfo                `json:"policy"`
	AIEngine     aiHealthView              `json:"ai_engine"`
	Summary      store.AdminSummary        `json:"summary"`
}

func (s *server) handleHealth(w http.ResponseWriter, r *http.Request) {
	now := s.deps.Now().UTC()
	orch := s.deps.Probe(r.Context())
	cacheStats := s.deps.CacheStats(now)

	var summary store.AdminSummary
	if s.deps.Store != nil {
		var err error
		summary, err = s.deps.Store.SummaryStats(r.Context())
		if err != nil {
			writeError(w, http.StatusInternalServerError, "STORE_ERROR", "failed to read SQLite operational summary")
			return
		}
	}

	aiView := aiHealthView{Status: "disabled"}
	if s.deps.AI != nil {
		aiCtx, cancel := context.WithTimeout(r.Context(), aiHealthTimeout)
		st, err := s.deps.AI.Health(aiCtx)
		cancel()
		if err != nil {
			aiView = aiHealthView{
				Status: "down",
				Error:  "ai-engine unreachable",
			}
		} else {
			enabled := st.ResultAnalysisEnabled
			aiView = aiHealthView{
				Status:                st.Status,
				Chroma:                st.Chroma,
				RetrievalMode:         st.RetrievalMode,
				EmbedModel:            st.EmbedModel,
				DumpFingerprint:       st.DumpFingerprint,
				DumpTables:            st.DumpTables,
				LLM:                   st.LLM,
				LLMMode:               st.LLMMode,
				ResultAnalysisEnabled: &enabled,
			}
		}
	}

	overall := "ok"
	if orch.SlackState == "degraded" || orch.PostgresState == "down" || aiView.Status == "down" || aiView.Status == "degraded" {
		overall = "degraded"
	}

	uptime := int64(now.Sub(s.deps.StartedAt).Seconds())
	if uptime < 0 {
		uptime = 0
	}

	writeJSON(w, http.StatusOK, healthPayload{
		Status:       overall,
		Now:          now,
		StartedAt:    s.deps.StartedAt.UTC(),
		UptimeSec:    uptime,
		GoVersion:    runtime.Version(),
		Orchestrator: orch,
		Cache:        cacheStats,
		Policy:       s.deps.Policy,
		AIEngine:     aiView,
		Summary:      summary,
	})
}

func (s *server) handleAudit(w http.ResponseWriter, r *http.Request) {
	if s.deps.Store == nil {
		writeError(w, http.StatusServiceUnavailable, "STORE_UNAVAILABLE", "audit store unavailable")
		return
	}

	q := r.URL.Query()
	limit, offset, err := parsePagination(q.Get("limit"), q.Get("offset"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_REQUEST", err.Error())
		return
	}
	onlyErrors, err := parseBoolParam("only_errors", q.Get("only_errors"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_REQUEST", err.Error())
		return
	}
	onlyPII, err := parseBoolParam("only_pii", q.Get("only_pii"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_REQUEST", err.Error())
		return
	}

	filter := store.AuditFilter{
		Limit:      limit,
		Offset:     offset,
		Verdict:    strings.TrimSpace(q.Get("verdict")),
		Kind:       strings.TrimSpace(q.Get("kind")),
		SlackUser:  strings.TrimSpace(q.Get("slack_user")),
		RequestID:  strings.TrimSpace(q.Get("request_id")),
		OnlyErrors: onlyErrors,
		OnlyPII:    onlyPII,
	}

	items, total, err := s.deps.Store.ListAudit(r.Context(), filter)
	if err != nil {
		if errors.Is(err, store.ErrInvalidArgument) {
			writeError(w, http.StatusBadRequest, "INVALID_REQUEST", err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, "STORE_ERROR", "failed to list audit entries")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"items":  items,
		"total":  total,
		"limit":  limit,
		"offset": offset,
	})
}

type publishedReportView struct {
	ID           int64     `json:"id"`
	RequestID    string    `json:"request_id"`
	ChannelID    string    `json:"channel_id"`
	RootThreadTS string    `json:"root_thread_ts"`
	MessageTS    string    `json:"message_ts"`
	SlackUser    string    `json:"slack_user"`
	ActorRole    string    `json:"actor_role"`
	Question     string    `json:"question"`
	SQL          string    `json:"sql"`
	Explanation  string    `json:"explanation,omitempty"`
	Columns      []string  `json:"columns"`
	Tables       []string  `json:"tables"`
	RowCount     int       `json:"row_count"`
	Truncated    bool      `json:"truncated"`
	CreatedAt    time.Time `json:"created_at"`
}

func (s *server) handlePublished(w http.ResponseWriter, r *http.Request) {
	if s.deps.Store == nil {
		writeError(w, http.StatusServiceUnavailable, "STORE_UNAVAILABLE", "store unavailable")
		return
	}

	q := r.URL.Query()
	limit, offset, err := parsePagination(q.Get("limit"), q.Get("offset"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_REQUEST", err.Error())
		return
	}

	raw, total, err := s.deps.Store.ListPublishedReports(r.Context(), limit, offset)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "STORE_ERROR", "failed to list published reports")
		return
	}

	items := make([]publishedReportView, 0, len(raw))
	for _, rep := range raw {
		cols := rep.Columns
		if cols == nil {
			cols = []string{}
		}
		tables := rep.Tables
		if tables == nil {
			tables = []string{}
		}
		items = append(items, publishedReportView{
			ID:           rep.ID,
			RequestID:    rep.RequestID,
			ChannelID:    rep.ChannelID,
			RootThreadTS: rep.RootThreadTS,
			MessageTS:    rep.MessageTS,
			SlackUser:    rep.SlackUser,
			ActorRole:    rep.ActorRole,
			Question:     rep.Question,
			SQL:          rep.SQL,
			Explanation:  rep.Explanation,
			Columns:      cols,
			Tables:       tables,
			RowCount:     rep.RowCount,
			Truncated:    rep.Truncated,
			CreatedAt:    rep.CreatedAt,
		})
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"items":  items,
		"total":  total,
		"limit":  limit,
		"offset": offset,
	})
}

type adminFeedbackItem struct {
	ExampleID         string   `json:"example_id"`
	Origin            string   `json:"origin"`
	Lang              string   `json:"lang"`
	Question          string   `json:"question"`
	SQL               string   `json:"sql"`
	Tables            []string `json:"tables"`
	SchemaFingerprint string   `json:"schema_fingerprint"`
	StaleFingerprint  bool     `json:"stale_fingerprint"`
	RequestID         string   `json:"request_id"`
	CreatedAt         string   `json:"created_at"`
}

type feedbackCounts struct {
	Total    int `json:"total"`
	Seed     int `json:"seed"`
	Feedback int `json:"feedback"`
	Stale    int `json:"stale"`
}

func (s *server) handleListFeedback(w http.ResponseWriter, r *http.Request) {
	if s.deps.AI == nil {
		writeError(w, http.StatusBadGateway, "AI_UNAVAILABLE", "ai-engine client is not configured")
		return
	}

	origin := strings.TrimSpace(r.URL.Query().Get("origin"))
	if origin == "" {
		origin = "all"
	}
	switch origin {
	case "all", "seed", "feedback":
	default:
		writeError(w, http.StatusBadRequest, "INVALID_REQUEST", "origin must be one of all, seed, feedback")
		return
	}

	list, err := s.deps.AI.ListFeedback(r.Context(), origin)
	if err != nil {
		writeUpstreamError(w, err)
		return
	}

	// Best-effort fingerprint fetch to flag stale feedback entries.
	currentFP := ""
	fpCtx, cancel := context.WithTimeout(r.Context(), aiHealthTimeout)
	if h, herr := s.deps.AI.Health(fpCtx); herr == nil {
		currentFP = h.DumpFingerprint
	}
	cancel()

	counts := feedbackCounts{Total: len(list.Items)}
	items := make([]adminFeedbackItem, 0, len(list.Items))
	for _, it := range list.Items {
		stale := currentFP != "" && it.SchemaFingerprint != "" && it.SchemaFingerprint != currentFP
		if stale {
			counts.Stale++
		}
		switch it.Origin {
		case "seed":
			counts.Seed++
		case "feedback":
			counts.Feedback++
		}
		tables := it.Tables
		if tables == nil {
			tables = []string{}
		}
		items = append(items, adminFeedbackItem{
			ExampleID:         it.ExampleID,
			Origin:            it.Origin,
			Lang:              it.Lang,
			Question:          it.Question,
			SQL:               it.SQL,
			Tables:            tables,
			SchemaFingerprint: it.SchemaFingerprint,
			StaleFingerprint:  stale,
			RequestID:         it.RequestID,
			CreatedAt:         it.CreatedAt,
		})
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"origin":                   origin,
		"current_dump_fingerprint": currentFP,
		"counts":                   counts,
		"items":                    items,
		"total":                    list.Total,
	})
}

func (s *server) handleDeleteFeedback(w http.ResponseWriter, r *http.Request) {
	started := s.deps.Now()
	exampleID := r.PathValue("example_id")

	logDelete := func(status int, outcome string) {
		latencyMS := int64(s.deps.Now().Sub(started) / time.Millisecond)
		if latencyMS < 0 {
			latencyMS = 0
		}
		s.logMutation(map[string]any{
			"event":       "admin_feedback_delete",
			"example_id":  exampleID,
			"status_code": status,
			"outcome":     outcome,
			"latency_ms":  latencyMS,
			"ts":          s.deps.Now().UTC().Format(time.RFC3339),
		})
	}

	if !ai.ValidExampleID(exampleID) {
		logDelete(http.StatusBadRequest, "invalid_id")
		writeError(w, http.StatusBadRequest, "INVALID_REQUEST", "invalid example_id format")
		return
	}
	if s.deps.AI == nil {
		logDelete(http.StatusBadGateway, "ai_unavailable")
		writeError(w, http.StatusBadGateway, "AI_UNAVAILABLE", "ai-engine client is not configured")
		return
	}

	res, err := s.deps.AI.DeleteFeedback(r.Context(), exampleID)
	if err != nil {
		var apiErr *ai.APIError
		if errors.As(err, &apiErr) {
			outcome := strings.ToLower(apiErr.Code)
			if apiErr.Status == http.StatusUnprocessableEntity {
				outcome = "seed_protected"
			} else if apiErr.Status == http.StatusNotFound {
				outcome = "not_found"
			}
			logDelete(apiErr.Status, outcome)
			writeError(w, apiErr.Status, apiErr.Code, apiErr.Message)
			return
		}
		logDelete(http.StatusBadGateway, "upstream_error")
		writeError(w, http.StatusBadGateway, "AI_UNAVAILABLE", "ai-engine delete failed")
		return
	}

	logDelete(http.StatusOK, "deleted")
	writeJSON(w, http.StatusOK, res)
}

func (s *server) handleSchema(w http.ResponseWriter, r *http.Request) {
	if s.deps.AI == nil {
		writeError(w, http.StatusBadGateway, "AI_UNAVAILABLE", "ai-engine client is not configured")
		return
	}
	sch, err := s.deps.AI.Schema(r.Context())
	if err != nil {
		writeUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sch)
}

func writeUpstreamError(w http.ResponseWriter, err error) {
	var apiErr *ai.APIError
	if errors.As(err, &apiErr) && apiErr.Status >= 400 && apiErr.Status < 500 {
		writeError(w, apiErr.Status, apiErr.Code, apiErr.Message)
		return
	}
	writeError(w, http.StatusBadGateway, "AI_UNAVAILABLE", "ai-engine request failed")
}

func parsePagination(rawLimit, rawOffset string) (limit, offset int, err error) {
	limit = store.DefaultPageLimit
	if rawLimit = strings.TrimSpace(rawLimit); rawLimit != "" {
		n, convErr := strconv.Atoi(rawLimit)
		if convErr != nil {
			return 0, 0, errors.New("limit must be an integer")
		}
		limit = store.ClampPageLimit(n)
	}
	if rawOffset = strings.TrimSpace(rawOffset); rawOffset != "" {
		n, convErr := strconv.Atoi(rawOffset)
		if convErr != nil || n < 0 {
			return 0, 0, errors.New("offset must be a non-negative integer")
		}
		offset = n
	}
	return limit, offset, nil
}

func parseBoolParam(name, raw string) (bool, error) {
	raw = strings.ToLower(strings.TrimSpace(raw))
	if raw == "" {
		return false, nil
	}
	switch raw {
	case "1", "true", "yes":
		return true, nil
	case "0", "false", "no":
		return false, nil
	default:
		return false, errors.New(name + " must be a boolean (true/false)")
	}
}
