package slack

import (
	"context"
	"errors"
	"log"
	"strings"

	"github.com/slack-go/slack/slackevents"

	"github.com/ozguragain/yuna/orchestrator/internal/ai"
	"github.com/ozguragain/yuna/orchestrator/internal/dbexec"
	"github.com/ozguragain/yuna/orchestrator/internal/resultcache"
	"github.com/ozguragain/yuna/orchestrator/internal/stats"
	"github.com/ozguragain/yuna/orchestrator/internal/store"
)

// buildInlineInsight produces a crisp 1-2 sentence insight for the top of every
// approved result card. Under external_api without explicit opt-in, zero bytes
// leave the orchestrator and Go's deterministic local summary is returned.
func (h *Handler) buildInlineInsight(
	ctx context.Context,
	claimed store.Request,
	engineReqID string,
	res dbexec.Result,
	visibleRows [][]string,
	summary stats.Summary,
) (insight string, note string) {
	started := h.now()
	localSummary := stats.FormatInlineSummary(summary)

	if res.RowCount == 0 || len(res.Columns) == 0 {
		log.Printf("slack analysis req_id=%s analysis_mode=inline llm_egress=false numeric_guard_ok=true fallback_reason=none same_sql_retry=false row_count=0 latency_ms=%d",
			engineReqID, h.now().Sub(started).Milliseconds())
		return localSummary, ""
	}

	if !h.llmEgressAllowed() {
		log.Printf("slack analysis req_id=%s analysis_mode=inline llm_egress=false numeric_guard_ok=true fallback_reason=external_disabled same_sql_retry=false row_count=%d latency_ms=%d",
			engineReqID, res.RowCount, h.now().Sub(started).Milliseconds())
		return localSummary, localInsightPrivacyNote
	}

	if h.analyzer == nil {
		log.Printf("slack analysis req_id=%s analysis_mode=inline llm_egress=false numeric_guard_ok=true fallback_reason=none same_sql_retry=false row_count=%d latency_ms=%d",
			engineReqID, res.RowCount, h.now().Sub(started).Milliseconds())
		return localSummary, ""
	}

	timeout := h.inlineAnalyzeTimeout
	if timeout <= 0 {
		timeout = defaultInlineTimeout
	}
	inlineCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	sqlText := ""
	if claimed.Artifact != nil {
		sqlText = claimed.Artifact.SQL
	}

	ares, err := h.analyzer.Analyze(inlineCtx, ai.AnalyzeRequest{
		RequestID:      engineReqID,
		Mode:           "inline",
		Question:       claimed.Question,
		ReportQuestion: claimed.Question,
		SQL:            sqlText,
		Columns:        res.Columns,
		Rows:           visibleRows,
		RowCount:       res.RowCount,
		Truncated:      summary.Truncated,
		Stats:          summary,
		UserContext:    &ai.UserContext{Locale: h.effectiveLocale(), Role: claimed.ActorRole},
	})
	elapsedMS := h.now().Sub(started).Milliseconds()
	egress := h.llmMode == "external_api"

	if err != nil {
		reason := classifyAnalyzeError(err)
		log.Printf("slack analysis req_id=%s analysis_mode=inline llm_egress=%v numeric_guard_ok=false fallback_reason=%s same_sql_retry=false row_count=%d latency_ms=%d err=%v",
			engineReqID, egress, reason, res.RowCount, elapsedMS, err)
		if reason == "external_disabled" {
			return localSummary, localInsightPrivacyNote
		}
		return localSummary, localInsightFallbackNote
	}

	if !ares.FidelityOK || ares.FallbackRequired || strings.TrimSpace(ares.Summary) == "" {
		log.Printf("slack analysis req_id=%s analysis_mode=inline llm_egress=%v numeric_guard_ok=%v fallback_reason=fidelity_mismatch same_sql_retry=false row_count=%d latency_ms=%d",
			engineReqID, egress, ares.FidelityOK, res.RowCount, elapsedMS)
		return localSummary, localInsightFallbackNote
	}

	log.Printf("slack analysis req_id=%s analysis_mode=inline llm_egress=%v numeric_guard_ok=true fallback_reason=none same_sql_retry=false row_count=%d latency_ms=%d",
		engineReqID, egress, res.RowCount, elapsedMS)
	return sanitizeSlackMentions(strings.TrimSpace(ares.Summary)), ""
}

// handleAnalyzeResult answers a thread @Yuna follow-up about the already-cached
// report without re-querying PostgreSQL.
func (h *Handler) handleAnalyzeResult(
	ctx context.Context,
	ev *slackevents.AppMentionEvent,
	replyThreadTS string,
	threadKey resultcache.Key,
	entry resultcache.Entry,
	message string,
	route string,
) {
	started := h.now()
	reqID := ai.NewRequestID()
	summary := entry.Stats
	fallbackText := stats.FormatInlineSummary(summary)

	postDeterministic := func(notice, reason string, egress bool, guardOK bool) {
		blocks := deterministicStatsCardBlocks(summary, reqID, notice)
		if _, err := h.poster.PostBlocksInThread(ctx, ev.Channel, replyThreadTS, fallbackText, blocks...); err != nil {
			log.Printf("slack post deterministic analysis failed req_id=%s channel=%s err=%v", reqID, ev.Channel, err)
		}
		if h.resultCache != nil {
			h.resultCache.AddTurn(threadKey, resultcache.ThreadTurn{
				Speaker: "yuna",
				Intent:  "analyze_result",
				Text:    fallbackText,
			}, h.now())
		}
		log.Printf("slack analysis req_id=%s route=%s analysis_mode=deep llm_egress=%v numeric_guard_ok=%v fallback_reason=%s same_sql_retry=false row_count=%d latency_ms=%d",
			reqID, route, egress, guardOK, reason, summary.RowCount, h.now().Sub(started).Milliseconds())
	}

	if !h.llmEgressAllowed() {
		postDeterministic(localInsightPrivacyNote, "external_disabled", false, true)
		return
	}
	if h.analyzer == nil {
		postDeterministic(localInsightFallbackNote, "llm_error", false, true)
		return
	}

	egress := h.llmMode == "external_api"
	ares, err := h.analyzer.Analyze(ctx, ai.AnalyzeRequest{
		RequestID:      reqID,
		Mode:           "deep",
		Question:       message,
		ReportQuestion: entry.Question,
		SQL:            entry.SQL,
		Columns:        entry.Columns,
		Rows:           entry.Rows,
		RowCount:       entry.RowCount,
		Truncated:      entry.Truncated,
		Stats:          summary,
		UserContext:    &ai.UserContext{Locale: h.effectiveLocale(), Role: store.DefaultActorRole},
	})
	if err != nil {
		reason := classifyAnalyzeError(err)
		notice := localInsightFallbackNote
		if reason == "external_disabled" {
			notice = localInsightPrivacyNote
		}
		postDeterministic(notice, reason, egress, false)
		return
	}

	if ares.FallbackRequired || strings.TrimSpace(ares.Summary) == "" {
		postDeterministic(localInsightFallbackNote, "fidelity_mismatch", egress, ares.FidelityOK)
		return
	}

	blocks := analysisCardBlocks(ares, summary, reqID)
	if _, err := h.poster.PostBlocksInThread(ctx, ev.Channel, replyThreadTS, sanitizeSlackMentions(ares.Summary), blocks...); err != nil {
		log.Printf("slack post deep analysis failed req_id=%s channel=%s err=%v", reqID, ev.Channel, err)
	}
	if h.resultCache != nil {
		h.resultCache.AddTurn(threadKey, resultcache.ThreadTurn{
			Speaker: "yuna",
			Intent:  "analyze_result",
			Text:    ares.Summary,
		}, h.now())
	}
	reason := "none"
	if !ares.FidelityOK {
		reason = "fidelity_mismatch"
	}
	log.Printf("slack analysis req_id=%s route=%s analysis_mode=deep llm_egress=%v numeric_guard_ok=%v fallback_reason=%s same_sql_retry=false row_count=%d latency_ms=%d",
		reqID, route, egress, ares.FidelityOK, reason, summary.RowCount, h.now().Sub(started).Milliseconds())
}

func classifyAnalyzeError(err error) string {
	switch {
	case ai.IsCode(err, "ANALYSIS_EXTERNAL_DISABLED"):
		return "external_disabled"
	case ai.IsCode(err, "LLM_TIMEOUT") || errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	default:
		return "llm_error"
	}
}

func aiThreadTurns(turns []resultcache.ThreadTurn) []ai.ThreadTurn {
	if len(turns) == 0 {
		return nil
	}
	out := make([]ai.ThreadTurn, len(turns))
	for i, t := range turns {
		out[i] = ai.ThreadTurn{
			Speaker: t.Speaker,
			Actor:   t.Actor,
			Intent:  t.Intent,
			Text:    t.Text,
		}
	}
	return out
}
