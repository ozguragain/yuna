package slack

import (
	"context"
	"log"
	"strings"
	"unicode/utf8"

	"github.com/slack-go/slack/slackevents"

	"github.com/ozguragain/yuna/orchestrator/internal/ai"
	"github.com/ozguragain/yuna/orchestrator/internal/dbexec"
	"github.com/ozguragain/yuna/orchestrator/internal/resultcache"
	"github.com/ozguragain/yuna/orchestrator/internal/store"
)

func (h *Handler) handleMention(ctx context.Context, ev *slackevents.AppMentionEvent) {
	started := h.now()
	workCtx, cancel := context.WithTimeout(ctx, h.workTimeout())
	defer cancel()

	if h.reactor != nil && ev.Channel != "" && ev.TimeStamp != "" {
		if err := h.reactor.AddReaction(workCtx, ev.Channel, ev.TimeStamp, "eyes"); err != nil {
			log.Printf("slack add reaction failed channel=%s err=%v", ev.Channel, err)
		}
		defer func() {
			rctx := context.WithoutCancel(ctx)
			if err := h.reactor.RemoveReaction(rctx, ev.Channel, ev.TimeStamp, "eyes"); err != nil {
				log.Printf("slack remove reaction failed channel=%s err=%v", ev.Channel, err)
			}
		}()
	}

	replyThreadTS := ev.ThreadTimeStamp
	if replyThreadTS == "" {
		replyThreadTS = ev.TimeStamp
	}

	message := stripMentionTags(ev.Text)
	if message == "" {
		h.postThreadText(workCtx, ev.Channel, replyThreadTS, "", emptyMentionMessage)
		return
	}
	if utf8.RuneCountInString(message) > maxQuestionRunes {
		h.postThreadText(workCtx, ev.Channel, replyThreadTS, "", questionTooLongMessage)
		return
	}

	message, red, blocked := h.applyInputPII(message)
	if red.Count > 0 {
		log.Printf("slack mention pii detected user=%s channel=%s mode=%s pii_masked_count=%d pii_types=%s",
			ev.User, ev.Channel, h.piiMode, red.Count, red.TypesCSV())
		if blocked {
			h.postThreadText(workCtx, ev.Channel, replyThreadTS, "", piiBlockedMessage)
			return
		}
	}
	piiMaskedCount := red.Count

	if h.mentioner == nil {
		log.Printf("slack mention skipped: mentioner not configured channel=%s", ev.Channel)
		return
	}

	// Thread-vs-main-channel context rule: only look up published_reports,
	// resultcache, and thread_turns when mentioned inside a thread; main-channel
	// mentions always start fresh.
	var (
		priorReport   *ai.PriorReport
		threadHistory []ai.ThreadSQLTurn
		cachedEntry   resultcache.Entry
		hasCached     bool
		turns         []ai.ThreadTurn
		threadKey     resultcache.Key
	)
	if ev.ThreadTimeStamp != "" {
		threadKey = resultcache.Key{ChannelID: ev.Channel, ThreadTS: ev.ThreadTimeStamp}
		recent, lerr := h.store.RecentPublishedReportsForThread(workCtx, ev.Channel, ev.ThreadTimeStamp, maxThreadHistoryLen)
		if lerr != nil {
			log.Printf("slack load prior reports failed channel=%s err=%v", ev.Channel, lerr)
		} else if len(recent) > 0 {
			priorReport = priorReportFromStore(recent[len(recent)-1])
			threadHistory = threadHistoryFromStore(recent)
		}
		if h.resultCache != nil {
			now := h.now()
			cachedEntry, hasCached = h.resultCache.Get(threadKey, now)
			turns = aiThreadTurns(h.resultCache.Turns(threadKey, now))
		}
		if priorReport != nil && hasCached && isFastPathAnalysis(message) {
			if h.resultCache != nil {
				h.resultCache.AddTurn(threadKey, resultcache.ThreadTurn{
					Speaker: "user",
					Actor:   ev.User,
					Intent:  "analyze_result",
					Text:    message,
				}, h.now())
			}
			h.handleAnalyzeResult(workCtx, ev, replyThreadTS, threadKey, cachedEntry, message, "fastpath")
			return
		}
	}

	mentionReqID := ai.NewRequestID()
	mres, err := h.mentioner.Mention(workCtx, ai.MentionRequest{
		RequestID:     mentionReqID,
		Message:       message,
		UserContext:   &ai.UserContext{Locale: "tr", Role: store.DefaultActorRole},
		PriorReport:   priorReport,
		ThreadHistory: threadHistory,
		ThreadTurns:   turns,
	})
	if err != nil {
		log.Printf("slack mention failed req_id=%s channel=%s err=%v", mentionReqID, ev.Channel, err)
		cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cleanupCancel()
		h.postThreadText(cleanupCtx, ev.Channel, replyThreadTS, mentionReqID, errorMessage(message, mentionReqID, err))
		return
	}

	if ev.ThreadTimeStamp != "" && h.resultCache != nil {
		h.resultCache.AddTurn(threadKey, resultcache.ThreadTurn{
			Speaker: "user",
			Actor:   ev.User,
			Intent:  mres.Intent,
			Text:    message,
		}, h.now())
	}

	if mres.Intent == "analyze_result" {
		if !hasCached {
			log.Printf("slack analysis req_id=%s analysis_mode=deep llm_egress=false numeric_guard_ok=true fallback_reason=cache_miss same_sql_retry=false row_count=0 latency_ms=%d",
				mentionReqID, h.now().Sub(started).Milliseconds())
			h.postThreadText(workCtx, ev.Channel, replyThreadTS, mentionReqID, cacheMissMessage)
			return
		}
		h.handleAnalyzeResult(workCtx, ev, replyThreadTS, threadKey, cachedEntry, message, "mention")
		return
	}

	if mres.Intent == "meta_chat" {
		replyText := strings.TrimSpace(mres.Reply)
		if replyText == "" {
			replyText = emptyMentionMessage
		}
		h.postThreadText(workCtx, ev.Channel, replyThreadTS, mentionReqID, truncateMessage(replyText, maxMessageRunes))
		if ev.ThreadTimeStamp != "" && h.resultCache != nil {
			h.resultCache.AddTurn(threadKey, resultcache.ThreadTurn{
				Speaker: "yuna",
				Intent:  "meta_chat",
				Text:    replyText,
			}, h.now())
		}
		log.Printf("slack mention meta_chat req_id=%s channel=%s has_prior=%v model=%s ai_latency_ms=%d total_ms=%d",
			mentionReqID, ev.Channel, priorReport != nil, mres.Model.Name, mres.LatencyMS, h.now().Sub(started).Milliseconds())
		return
	}

	if mres.Intent != "sql_query" || strings.TrimSpace(mres.SQL) == "" {
		log.Printf("slack mention unexpected intent=%q req_id=%s channel=%s", mres.Intent, mentionReqID, ev.Channel)
		h.postThreadText(workCtx, ev.Channel, replyThreadTS, mentionReqID, errorMessage(message, mentionReqID, &ai.APIError{Code: "INVALID_OUTPUT", Status: 502, Message: "unexpected mention intent"}))
		return
	}

	req, err := h.store.Create(workCtx, store.NewRequest{
		SlackUser:      ev.User,
		Question:       message,
		ChannelID:      ev.Channel,
		ThreadTS:       ev.ThreadTimeStamp,
		SourceSurface:  store.SourceSurfaceMention,
		ActorRole:      store.DefaultActorRole,
		PIIMaskedCount: piiMaskedCount,
	}, started)
	if err != nil {
		log.Printf("slack mention create request failed user=%s channel=%s err=%v", ev.User, ev.Channel, err)
		h.postThreadText(workCtx, ev.Channel, replyThreadTS, mentionReqID, errorMessage(message, mentionReqID, err))
		return
	}

	engineReqID := engineRequestID(req.ID)
	res := mentionToGenerateResponse(mres, engineReqID)
	rewriteCtx := rewriteContextFromMention(mres)
	storedRewriteCtx := storeRewriteContextFromMention(mres)

	var (
		preview   *dbexec.Preview
		autoFixed bool
	)
	if h.exec != nil {
		p, perr := h.previewSQL(workCtx, res.SQL)
		if perr != nil && isRetryableDBError(perr) {
			log.Printf("slack mention preview retry req_id=%s id=%s channel=%s err=%v", engineReqID, req.ID, ev.Channel, perr)
			retryMres, rerr := h.mentioner.Mention(workCtx, ai.MentionRequest{
				RequestID:      engineReqID,
				Message:        message,
				UserContext:    &ai.UserContext{Locale: "tr", Role: req.ActorRole},
				PriorReport:    priorReport,
				ThreadHistory:  threadHistory,
				RewriteContext: rewriteCtx,
				PreviousAttempt: &ai.PreviousAttempt{
					SQL:   res.SQL,
					Error: formatDBErrorForRetry(perr),
				},
			})
			if rerr != nil {
				log.Printf("slack mention preview retry failed req_id=%s id=%s err=%v", engineReqID, req.ID, rerr)
				h.failMentionGenerationAndNotify(ctx, ev.Channel, replyThreadTS, req.ID, message, engineReqID, rerr, false)
				return
			}
			if retryMres.Intent != "sql_query" || strings.TrimSpace(retryMres.SQL) == "" {
				rerr = &ai.APIError{Code: "INVALID_OUTPUT", Status: 502, Message: "mention retry did not return sql_query"}
				h.failMentionGenerationAndNotify(ctx, ev.Channel, replyThreadTS, req.ID, message, engineReqID, rerr, false)
				return
			}
			retryRes := mentionToGenerateResponse(retryMres, engineReqID)
			p2, perr2 := h.previewSQL(workCtx, retryRes.SQL)
			if perr2 != nil {
				log.Printf("slack mention preview retry preview failed req_id=%s id=%s err=%v", engineReqID, req.ID, perr2)
				h.failMentionGenerationAndNotify(ctx, ev.Channel, replyThreadTS, req.ID, message, engineReqID, perr2, true)
				return
			}
			res = retryRes
			if nextRewrite := rewriteContextFromMention(retryMres); nextRewrite != nil {
				rewriteCtx = nextRewrite
			}
			if nextStored := storeRewriteContextFromMention(retryMres); nextStored != nil {
				storedRewriteCtx = nextStored
			}
			p = p2
			perr = nil
			autoFixed = true
		}
		if perr != nil {
			log.Printf("slack mention preview failed req_id=%s id=%s err=%v", engineReqID, req.ID, perr)
			h.failMentionGenerationAndNotify(ctx, ev.Channel, replyThreadTS, req.ID, message, engineReqID, perr, true)
			return
		}
		preview = &p
	}

	artifact := store.Artifact{
		Kind:               "query",
		Tool:               "postgres.query",
		SQL:                res.SQL,
		Tables:             res.SQLTables,
		TimeSeriesEligible: res.TimeSeriesEligible,
		PrimaryMetric:      res.PrimaryMetric,
		NonAdditiveColumns: res.NonAdditiveColumns,
		Explanation:        res.Explanation,
		RewriteContext:     storedRewriteCtx,
	}
	setNow := h.now()
	if err := h.store.SetPending(workCtx, req.ID, artifact, setNow.Add(approvalTTL), setNow); err != nil {
		log.Printf("slack mention set pending failed req_id=%s id=%s err=%v", engineReqID, req.ID, err)
		cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cleanupCancel()
		_ = h.store.FailGeneration(cleanupCtx, req.ID, h.now())
		h.postThreadText(cleanupCtx, ev.Channel, replyThreadTS, engineReqID, errorMessage(message, engineReqID, err))
		return
	}

	fallback := sqlMessage(message, res, engineReqID)
	blocks := approvalCardBlocksWithOptions(message, res, preview, engineReqID, req.ID, approvalTTL, approvalCardOptions{
		Attempt:   1,
		AutoFixed: autoFixed,
	})
	if err := h.poster.PostEphemeralBlocksInThread(workCtx, ev.Channel, ev.User, ev.ThreadTimeStamp, fallback, blocks...); err != nil {
		log.Printf("slack mention post ephemeral card failed req_id=%s id=%s channel=%s err=%v", engineReqID, req.ID, ev.Channel, err)
		if isChannelAccessError(err) {
			cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
			defer cleanupCancel()
			if ferr := h.store.FailDelivery(cleanupCtx, req.ID, h.now()); ferr != nil {
				log.Printf("slack mention fail delivery failed req_id=%s id=%s err=%v", engineReqID, req.ID, ferr)
			}
		}
		return
	}

	totalMS := h.now().Sub(started).Milliseconds()
	log.Printf("slack mention posted approval card req_id=%s id=%s channel=%s has_prior=%v model=%s auto_fixed=%v retry_thinking=%v ai_latency_ms=%d total_ms=%d",
		engineReqID, req.ID, ev.Channel, priorReport != nil, res.Model.Name, autoFixed, res.RetryThinking, res.LatencyMS, totalMS)
}

func (h *Handler) failMentionGenerationAndNotify(
	rootCtx context.Context,
	channelID, replyThreadTS, storeID, question, engineReqID string,
	err error,
	isDBError bool,
) {
	cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(rootCtx), cleanupTimeout)
	defer cleanupCancel()

	if ferr := h.store.FailGeneration(cleanupCtx, storeID, h.now()); ferr != nil {
		log.Printf("slack mention fail generation failed req_id=%s id=%s err=%v", engineReqID, storeID, ferr)
	}
	msg := errorMessage(question, engineReqID, err)
	if isDBError {
		msg = previewErrorMessage(question, engineReqID, err)
	}
	h.postThreadText(cleanupCtx, channelID, replyThreadTS, engineReqID, msg)
}

func normalizeSlackLinks(text string) string {
	return slackMailTelRe.ReplaceAllString(text, "$1")
}

func stripMentionTags(text string) string {
	cleaned := mentionTagRe.ReplaceAllString(text, " ")
	cleaned = normalizeSlackLinks(cleaned)
	return strings.Join(strings.Fields(cleaned), " ")
}

func priorReportFromStore(rep store.PublishedReport) *ai.PriorReport {
	return &ai.PriorReport{
		Question:    rep.Question,
		SQL:         rep.SQL,
		Explanation: rep.Explanation,
		Columns:     append([]string(nil), rep.Columns...),
		Tables:      append([]string(nil), rep.Tables...),
		RowCount:    rep.RowCount,
	}
}

func threadHistoryFromStore(reps []store.PublishedReport) []ai.ThreadSQLTurn {
	if len(reps) == 0 {
		return nil
	}
	out := make([]ai.ThreadSQLTurn, len(reps))
	for i, rep := range reps {
		out[i] = ai.ThreadSQLTurn{
			Question: rep.Question,
			SQL:      rep.SQL,
			Tables:   append([]string(nil), rep.Tables...),
		}
	}
	return out
}

func rewriteContextFromMention(m ai.MentionResponse) *ai.RewriteContext {
	if m.IsFollowup == nil || m.RewriteFallback || strings.TrimSpace(m.StandaloneQuery) == "" {
		return nil
	}
	return &ai.RewriteContext{
		IsFollowup:      *m.IsFollowup,
		IsDiagnostic:    m.IsDiagnostic,
		StandaloneQuery: strings.TrimSpace(m.StandaloneQuery),
		Keywords:        append([]string(nil), m.RewriteKeywords...),
	}
}

func storeRewriteContextFromMention(m ai.MentionResponse) *store.RewriteContext {
	if m.IsFollowup == nil {
		return nil
	}
	return &store.RewriteContext{
		IsFollowup:      *m.IsFollowup,
		IsDiagnostic:    m.IsDiagnostic,
		Fallback:        m.RewriteFallback,
		StandaloneQuery: strings.TrimSpace(m.StandaloneQuery),
		Keywords:        append([]string(nil), m.RewriteKeywords...),
	}
}

func aiRewriteContext(rc *store.RewriteContext) *ai.RewriteContext {
	if rc == nil || rc.Fallback || strings.TrimSpace(rc.StandaloneQuery) == "" {
		return nil
	}
	return &ai.RewriteContext{
		IsFollowup:      rc.IsFollowup,
		IsDiagnostic:    rc.IsDiagnostic,
		StandaloneQuery: rc.StandaloneQuery,
		Keywords:        append([]string(nil), rc.Keywords...),
	}
}

func mentionToGenerateResponse(m ai.MentionResponse, engineReqID string) ai.Response {
	return ai.Response{
		RequestID:          engineReqID,
		SQL:                m.SQL,
		SQLTables:          m.SQLTables,
		TimeSeriesEligible: m.TimeSeriesEligible,
		PrimaryMetric:      m.PrimaryMetric,
		NonAdditiveColumns: m.NonAdditiveColumns,
		Explanation:        m.Explanation,
		ContextRefs:        m.ContextRefs,
		RetrievalFallback:  m.RetrievalFallback,
		PromptChars:        m.PromptChars,
		PromptVersion:      m.PromptVersion,
		ReferenceDate:      m.ReferenceDate,
		MinDistance:        m.MinDistance,
		PromptTokens:       m.PromptTokens,
		CachedTokens:       m.CachedTokens,
		CacheHitRatio:      m.CacheHitRatio,
		ASTRetried:         m.ASTRetried,
		RetryThinking:      m.RetryThinking,
		GuardUnknown:       m.GuardUnknown,
		Model:              m.Model,
		LatencyMS:          m.LatencyMS,
	}
}
