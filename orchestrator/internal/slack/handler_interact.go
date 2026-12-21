package slack

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/slack-go/slack"

	"github.com/ozguragain/yuna/orchestrator/internal/ai"
	"github.com/ozguragain/yuna/orchestrator/internal/dbexec"
	"github.com/ozguragain/yuna/orchestrator/internal/resultcache"
	"github.com/ozguragain/yuna/orchestrator/internal/stats"
	"github.com/ozguragain/yuna/orchestrator/internal/store"
)

func (h *Handler) handleAction(ctx context.Context, cb slack.InteractionCallback, action *slack.BlockAction) {
	actionCtx, cancel := context.WithTimeout(ctx, h.actionTimeout())
	defer cancel()

	channelID := cb.Channel.ID
	if channelID == "" {
		channelID = cb.Container.ChannelID
	}
	messageTS := cb.Message.Timestamp
	if messageTS == "" {
		messageTS = cb.Container.MessageTs
	}
	actorUserID := cb.User.ID
	reqID := strings.TrimSpace(action.Value)
	if reqID == "" {
		log.Printf("slack action missing request id action=%s user=%s", action.ActionID, actorUserID)
		return
	}

	req, err := h.store.Get(actionCtx, reqID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			h.postEphemeral(actionCtx, channelID, actorUserID, reqID, "İstek bulunamadı veya artık geçerli değil.")
			return
		}
		log.Printf("slack load request failed id=%s action=%s err=%v", reqID, action.ActionID, err)
		h.postEphemeral(actionCtx, channelID, actorUserID, reqID, "Beklenmeyen bir hata oluştu, lütfen tekrar dene.")
		return
	}

	engineReqID := engineRequestID(req.ID)
	if actorUserID != req.SlackUser {
		log.Printf("slack action unauthorized req_id=%s id=%s action=%s actor=%s owner=%s",
			engineReqID, req.ID, action.ActionID, actorUserID, req.SlackUser)
		msg := fmt.Sprintf("Bu sorguyu yalnızca soruyu soran <@%s> onaylayabilir veya reddedebilir.", req.SlackUser)
		h.postEphemeral(actionCtx, channelID, actorUserID, engineReqID, msg)
		return
	}

	switch action.ActionID {
	case ActionApproveChannel:
		h.handleApprove(ctx, actionCtx, cb, channelID, messageTS, actorUserID, req, engineReqID, true)
	case ActionApprovePrivate:
		h.handleApprove(ctx, actionCtx, cb, channelID, messageTS, actorUserID, req, engineReqID, false)
	case ActionReject:
		h.handleReject(ctx, actionCtx, cb, channelID, messageTS, actorUserID, req, engineReqID)
	}
}

func (h *Handler) handleApprove(
	rootCtx, actionCtx context.Context,
	cb slack.InteractionCallback,
	channelID, messageTS, actorUserID string,
	req store.Request,
	engineReqID string,
	publishToChannel bool,
) {
	if h.exec == nil {
		log.Printf("slack approve missing executor req_id=%s id=%s", engineReqID, req.ID)
		h.postEphemeral(actionCtx, channelID, actorUserID, engineReqID, "Veritabanı yürütücüsü şu an yapılandırılmamış.")
		return
	}

	claimed, err := h.store.Claim(actionCtx, req.ID, h.now())
	if err != nil {
		switch {
		case errors.Is(err, store.ErrExpired):
			h.replaceInteractiveCard(actionCtx, cb, channelID, messageTS, engineReqID, "Onay süresi doldu.", expiredCardBlocks(req, engineReqID)...)
		case errors.Is(err, store.ErrAlreadyClaimed):
			h.postEphemeral(actionCtx, channelID, actorUserID, engineReqID, "Sorgu zaten çalışıyor, lütfen bekle.")
		case errors.Is(err, store.ErrAlreadyDecided):
			if latest, gerr := h.store.Get(actionCtx, req.ID); gerr == nil && latest.Status == store.StatusExpired {
				h.replaceInteractiveCard(actionCtx, cb, channelID, messageTS, engineReqID, "Onay süresi doldu.", expiredCardBlocks(latest, engineReqID)...)
			} else {
				log.Printf("slack approve already decided req_id=%s id=%s", engineReqID, req.ID)
			}
		case errors.Is(err, store.ErrArtifactMismatch):
			log.Printf("slack approve artifact mismatch req_id=%s id=%s", engineReqID, req.ID)
			h.replaceInteractiveCard(actionCtx, cb, channelID, messageTS, engineReqID, "Sorgu bütünlük doğrulaması başarısız.", integrityErrorCardBlocks(req, engineReqID)...)
		default:
			log.Printf("slack claim failed req_id=%s id=%s err=%v", engineReqID, req.ID, err)
			h.postEphemeral(actionCtx, channelID, actorUserID, engineReqID, "Beklenmeyen bir hata oluştu, lütfen tekrar dene.")
		}
		return
	}

	h.replaceInteractiveCard(
		actionCtx,
		cb,
		channelID,
		messageTS,
		engineReqID,
		"Sorgu çalıştırılıyor…",
		executingCardBlocks(claimed, engineReqID, actorUserID)...,
	)

	execStarted := h.now()
	queryCtx, queryCancel := context.WithTimeout(actionCtx, h.effectiveQueryTimeout())
	res, execErr := h.exec.Execute(queryCtx, dbexec.Artifact{
		Kind:     claimed.Artifact.Kind,
		Tool:     claimed.Artifact.Tool,
		SQL:      claimed.Artifact.SQL,
		ArgsHash: claimed.ArgsHash,
	})
	queryCancel()

	cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(rootCtx), cleanupTimeout)
	defer cleanupCancel()

	if execErr != nil {
		dur := h.now().Sub(execStarted)
		if dur < 0 {
			dur = 0
		}
		log.Printf("slack execute failed req_id=%s id=%s attempt=%d duration_ms=%d err=%v",
			engineReqID, claimed.ID, claimed.Attempt, dur.Milliseconds(), execErr)
		if claimed.Attempt < 2 && isRetryableDBError(execErr) {
			h.retryAfterExecFailure(rootCtx, cb, channelID, messageTS, claimed, engineReqID, dur, execErr)
			return
		}
		h.failExecutionAndNotify(rootCtx, cb, channelID, messageTS, claimed, engineReqID, dur, execErr)
		return
	}

	if cerr := h.store.Complete(cleanupCtx, claimed.ID, store.Execution{
		Duration:  res.Duration,
		RowCount:  res.RowCount,
		Truncated: res.Truncated,
	}, h.now()); cerr != nil {
		log.Printf("slack complete failed req_id=%s id=%s err=%v", engineReqID, claimed.ID, cerr)
	}

	cacheRowLimit := min(len(res.Rows), h.effectiveCacheMaxRows())
	visibleForStats := res.Rows[:cacheRowLimit]
	summary := stats.ComputeWithHints(
		res.Columns,
		visibleForStats,
		res.RowCount,
		res.Truncated || len(res.Rows) > cacheRowLimit,
		claimed.Artifact.TimeSeriesEligible,
		stats.MetricHints{
			PrimaryMetric:      claimed.Artifact.PrimaryMetric,
			NonAdditiveColumns: claimed.Artifact.NonAdditiveColumns,
		},
	)
	insight, localInsightNote := h.buildInlineInsight(actionCtx, claimed, engineReqID, res, visibleForStats, summary)

	// Start a fresh delivery context AFTER buildInlineInsight so an 8s inline
	// analysis timeout never exhausts the 5s Slack delivery deadline.
	deliverCtx, deliverCancel := context.WithTimeout(context.WithoutCancel(rootCtx), cleanupTimeout)
	defer deliverCancel()

	fallback := fmt.Sprintf("Sorgu tamamlandı: %d satır · %d ms · %s", res.RowCount, res.Duration.Milliseconds(), engineReqID)
	target := "private"

	if publishToChannel {
		target = "channel"
		postedTS, postErr := h.postResultToChannel(deliverCtx, channelID, claimed, engineReqID, actorUserID, res, fallback, insight, localInsightNote)
		if postErr == nil {
			if postedTS != "" {
				now := h.now()
				if _, serr := h.store.SavePublishedReport(deliverCtx, store.NewPublishedReport{
					RequestID:    claimed.ID,
					ChannelID:    channelID,
					RootThreadTS: claimed.ThreadTS,
					MessageTS:    postedTS,
					SlackUser:    claimed.SlackUser,
					ActorRole:    claimed.ActorRole,
					Question:     claimed.Question,
					SQL:          claimed.Artifact.SQL,
					Explanation:  claimed.Artifact.Explanation,
					Columns:      res.Columns,
					Tables:       claimed.Artifact.Tables,
					RowCount:     res.RowCount,
					Truncated:    res.Truncated,
				}, now); serr != nil {
					log.Printf("slack save published report failed req_id=%s id=%s err=%v", engineReqID, claimed.ID, serr)
				}
				if h.resultCache != nil {
					rootThreadTS := strings.TrimSpace(claimed.ThreadTS)
					if rootThreadTS == "" {
						rootThreadTS = postedTS
					}
					threadKey := resultcache.Key{ChannelID: channelID, ThreadTS: rootThreadTS}
					h.resultCache.Put(threadKey, resultcache.Entry{
						RequestID:   engineReqID,
						MessageTS:   postedTS,
						Question:    claimed.Question,
						SQL:         claimed.Artifact.SQL,
						Explanation: claimed.Artifact.Explanation,
						Columns:     res.Columns,
						Rows:        visibleForStats,
						RowCount:    res.RowCount,
						Truncated:   summary.Truncated,
						Stats:       summary,
					}, now)
					h.resultCache.AddTurn(threadKey, resultcache.ThreadTurn{
						Speaker: "yuna",
						Intent:  "report_published",
						Text:    insight,
					}, now)
				}
			}
			// Delete the ephemeral "Executing..." card ONLY AFTER chat.postMessage
			// succeeds so a failed channel post never leaves the user with nothing.
			if cb.ResponseURL != "" {
				if derr := h.poster.DeleteResponse(deliverCtx, cb.ResponseURL); derr != nil {
					log.Printf("slack delete ephemeral failed req_id=%s id=%s err=%v", engineReqID, claimed.ID, derr)
				}
			}
		} else {
			log.Printf("slack publish channel result failed req_id=%s id=%s channel=%s err=%v",
				engineReqID, claimed.ID, channelID, postErr)
			h.deliverPrivateResult(deliverCtx, cb, channelID, messageTS, claimed, engineReqID, actorUserID, res, fallback, channelPublishFallbackNote(postErr), insight, localInsightNote)
		}
	} else {
		// Private ("Sadece Bana Göster") never writes to published_reports, resultCache, or thread_turns.
		h.deliverPrivateResult(deliverCtx, cb, channelID, messageTS, claimed, engineReqID, actorUserID, res, fallback, "", insight, localInsightNote)
	}

	if fbQuestion, ok := feedbackQuestion(claimed); ok {
		h.sendFeedback(rootCtx, ai.FeedbackRequest{
			RequestID: engineReqID,
			Question:  fbQuestion,
			SQL:       claimed.Artifact.SQL,
			Verdict:   "approved",
			Locale:    "tr",
			Execution: &ai.Execution{
				Success:    true,
				RowCount:   res.RowCount,
				DurationMS: int(res.Duration.Milliseconds()),
			},
		})
	} else {
		log.Printf("slack feedback skipped req_id=%s reason=followup_rewrite_fallback", engineReqID)
	}

	log.Printf("slack executed req_id=%s id=%s target=%s attempt=%d status=DONE row_count=%d truncated=%v db_ms=%d",
		engineReqID, claimed.ID, target, claimed.Attempt, res.RowCount, res.Truncated, res.Duration.Milliseconds())
}

func (h *Handler) retryAfterExecFailure(
	rootCtx context.Context,
	cb slack.InteractionCallback,
	channelID, messageTS string,
	claimed store.Request,
	engineReqID string,
	dur time.Duration,
	execErr error,
) {
	recordCtx, recordCancel := context.WithTimeout(context.WithoutCancel(rootCtx), cleanupTimeout)
	recErr := h.store.RecordFailure(recordCtx, claimed.ID, store.Execution{
		Duration: dur,
		Err:      execErr.Error(),
	}, h.now())
	recordCancel()
	if recErr != nil {
		log.Printf("slack record failure failed req_id=%s id=%s err=%v", engineReqID, claimed.ID, recErr)
		h.failExecutionAndNotify(rootCtx, cb, channelID, messageTS, claimed, engineReqID, dur, execErr)
		return
	}

	cardCtx, cardCancel := context.WithTimeout(context.WithoutCancel(rootCtx), cleanupTimeout)
	h.replaceInteractiveCard(
		cardCtx,
		cb,
		channelID,
		messageTS,
		engineReqID,
		"Sorgu düzeltiliyor…",
		retryingCardBlocks(claimed, engineReqID)...,
	)
	cardCancel()

	retryCtx, retryCancel := context.WithTimeout(rootCtx, h.retryTimeout())
	defer retryCancel()

	var (
		retryRes ai.Response
		genErr   error
	)
	prevAttempt := &ai.PreviousAttempt{
		SQL:   claimed.Artifact.SQL,
		Error: formatDBErrorForRetry(execErr),
	}
	if claimed.SourceSurface == store.SourceSurfaceMention && h.mentioner != nil {
		var (
			priorReport   *ai.PriorReport
			threadHistory []ai.ThreadSQLTurn
		)
		if claimed.ThreadTS != "" && claimed.ChannelID != "" {
			if recent, lerr := h.store.RecentPublishedReportsForThread(retryCtx, claimed.ChannelID, claimed.ThreadTS, maxThreadHistoryLen); lerr == nil && len(recent) > 0 {
				priorReport = priorReportFromStore(recent[len(recent)-1])
				threadHistory = threadHistoryFromStore(recent)
			}
		}
		mres, merr := h.mentioner.Mention(retryCtx, ai.MentionRequest{
			RequestID:       engineReqID,
			Message:         claimed.Question,
			UserContext:     &ai.UserContext{Locale: "tr", Role: claimed.ActorRole},
			PriorReport:     priorReport,
			ThreadHistory:   threadHistory,
			RewriteContext:  aiRewriteContext(claimed.Artifact.RewriteContext),
			PreviousAttempt: prevAttempt,
		})
		if merr != nil {
			genErr = merr
		} else if mres.Intent != "sql_query" || strings.TrimSpace(mres.SQL) == "" {
			genErr = &ai.APIError{Code: "INVALID_OUTPUT", Status: 502, Message: "mention retry did not return sql_query"}
		} else {
			retryRes = mentionToGenerateResponse(mres, engineReqID)
		}
	} else {
		retryRes, genErr = h.ai.Generate(retryCtx, ai.Request{
			RequestID:       engineReqID,
			Question:        claimed.Question,
			UserContext:     &ai.UserContext{Locale: "tr", Role: claimed.ActorRole},
			PreviousAttempt: prevAttempt,
		})
	}
	if genErr != nil {
		log.Printf("slack execute retry generate failed req_id=%s id=%s err=%v", engineReqID, claimed.ID, genErr)
		h.failExecutionAndNotify(rootCtx, cb, channelID, messageTS, claimed, engineReqID, dur, execErr)
		return
	}

	preview2, prevErr := h.previewSQL(retryCtx, retryRes.SQL)
	if prevErr != nil {
		log.Printf("slack execute retry preview failed req_id=%s id=%s err=%v", engineReqID, claimed.ID, prevErr)
		h.failExecutionAndNotify(rootCtx, cb, channelID, messageTS, claimed, engineReqID, dur, prevErr)
		return
	}

	newArtifact := store.Artifact{
		Kind:               "query",
		Tool:               "postgres.query",
		SQL:                retryRes.SQL,
		Tables:             retryRes.SQLTables,
		TimeSeriesEligible: retryRes.TimeSeriesEligible,
		PrimaryMetric:      retryRes.PrimaryMetric,
		NonAdditiveColumns: retryRes.NonAdditiveColumns,
		Explanation:        retryRes.Explanation,
		RewriteContext:     claimed.Artifact.RewriteContext,
	}
	saveCtx, saveCancel := context.WithTimeout(context.WithoutCancel(rootCtx), cleanupTimeout)
	defer saveCancel()

	setNow := h.now()
	if rerr := h.store.Retry(saveCtx, claimed.ID, newArtifact, setNow.Add(approvalTTL), setNow); rerr != nil {
		log.Printf("slack store retry failed req_id=%s id=%s err=%v", engineReqID, claimed.ID, rerr)
		h.failExecutionAndNotify(rootCtx, cb, channelID, messageTS, claimed, engineReqID, dur, execErr)
		return
	}

	nextAttempt := claimed.Attempt + 1
	fallback := sqlMessage(claimed.Question, retryRes, engineReqID)
	blocks := approvalCardBlocksWithOptions(
		claimed.Question,
		retryRes,
		&preview2,
		engineReqID,
		claimed.ID,
		approvalTTL,
		approvalCardOptions{
			Attempt:       nextAttempt,
			PreviousError: dbErrorMessage(execErr),
		},
	)
	h.replaceInteractiveCard(saveCtx, cb, channelID, messageTS, engineReqID, fallback, blocks...)
	log.Printf("slack execute retry ready req_id=%s id=%s attempt=%d retry_thinking=%v",
		engineReqID, claimed.ID, nextAttempt, retryRes.RetryThinking)
}

func (h *Handler) failExecutionAndNotify(
	rootCtx context.Context,
	cb slack.InteractionCallback,
	channelID, messageTS string,
	claimed store.Request,
	engineReqID string,
	dur time.Duration,
	execErr error,
) {
	cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(rootCtx), cleanupTimeout)
	defer cleanupCancel()

	if ferr := h.store.FailExecution(cleanupCtx, claimed.ID, store.Execution{
		Duration: dur,
		Err:      execErr.Error(),
	}, h.now()); ferr != nil {
		log.Printf("slack fail execution failed req_id=%s id=%s err=%v", engineReqID, claimed.ID, ferr)
	}
	h.replaceInteractiveCard(
		cleanupCtx,
		cb,
		channelID,
		messageTS,
		engineReqID,
		"Sorgu çalıştırılamadı.",
		execErrorCardBlocks(claimed, engineReqID, execErr)...,
	)
}

func (h *Handler) sendFeedback(rootCtx context.Context, req ai.FeedbackRequest) {
	if h.feedback == nil {
		return
	}
	timeout := h.feedbackTimeout
	if timeout <= 0 {
		timeout = feedbackTimeout
	}
	fbCtx, cancel := context.WithTimeout(context.WithoutCancel(rootCtx), timeout)
	defer cancel()

	resp, err := h.feedback.Feedback(fbCtx, req)
	if err != nil {
		log.Printf("slack feedback failed req_id=%s verdict=%s err=%v", req.RequestID, req.Verdict, err)
		return
	}
	log.Printf("slack feedback sent req_id=%s verdict=%s stored=%v example_id=%s",
		req.RequestID, req.Verdict, resp.Stored, resp.ExampleID)
}

func (h *Handler) postResultToChannel(
	ctx context.Context,
	channelID string,
	claimed store.Request,
	engineReqID, actorUserID string,
	res dbexec.Result,
	fallback, insight, localInsightNote string,
) (string, error) {
	opts := resultCardOptions{
		InsightSummary:   insight,
		LocalInsightNote: localInsightNote,
	}
	blocks := resultCardBlocks(claimed, engineReqID, actorUserID, res, h.effectiveMaxTableRows(), opts)
	ts, err := h.poster.PostBlocksInThread(ctx, channelID, claimed.ThreadTS, fallback, blocks...)
	if isInvalidBlocks(err) {
		log.Printf("slack table invalid_blocks fallback target=channel req_id=%s id=%s cols=%d rows=%d",
			engineReqID, claimed.ID, len(res.Columns), res.RowCount)
		opts.ForceCodeTable = true
		codeBlocks := resultCardBlocks(claimed, engineReqID, actorUserID, res, h.effectiveMaxTableRows(), opts)
		ts, err = h.poster.PostBlocksInThread(ctx, channelID, claimed.ThreadTS, fallback, codeBlocks...)
	}
	return ts, err
}

func (h *Handler) deliverPrivateResult(
	ctx context.Context,
	cb slack.InteractionCallback,
	channelID, messageTS string,
	claimed store.Request,
	engineReqID, actorUserID string,
	res dbexec.Result,
	fallback, channelNote, insight, localInsightNote string,
) {
	// Always render ephemeral private results with a monospace code table:
	// Slack's native TableBlock can render as [object Object] inside ephemeral messages.
	opts := resultCardOptions{
		ForceCodeTable:   true,
		Private:          true,
		ChannelNote:      channelNote,
		InsightSummary:   insight,
		LocalInsightNote: localInsightNote,
	}
	blocks := resultCardBlocks(claimed, engineReqID, actorUserID, res, h.effectiveMaxTableRows(), opts)

	// Inside a thread, response_url replace_original leaks a duplicate ephemeral
	// message into the main channel. Post directly into the thread via
	// chat.postEphemeral(thread_ts) and delete the "Executing..." card afterward.
	if claimed.ThreadTS != "" && channelID != "" && actorUserID != "" {
		if err := h.poster.PostEphemeralBlocksInThread(ctx, channelID, actorUserID, claimed.ThreadTS, fallback, blocks...); err != nil {
			log.Printf("slack deliver private thread result failed req_id=%s id=%s channel=%s err=%v",
				engineReqID, claimed.ID, channelID, err)
			return
		}
		if cb.ResponseURL != "" {
			if derr := h.poster.DeleteResponse(ctx, cb.ResponseURL); derr != nil {
				log.Printf("slack delete thread ephemeral failed req_id=%s id=%s err=%v", engineReqID, claimed.ID, derr)
			}
		}
		return
	}

	if err := h.replaceInteractiveCardErr(ctx, cb, channelID, messageTS, fallback, blocks...); err != nil {
		log.Printf("slack deliver private result failed req_id=%s id=%s channel=%s err=%v",
			engineReqID, claimed.ID, channelID, err)
	}
}

func (h *Handler) handleReject(
	rootCtx, actionCtx context.Context,
	cb slack.InteractionCallback,
	channelID, messageTS, actorUserID string,
	req store.Request,
	engineReqID string,
) {
	if err := h.store.Reject(actionCtx, req.ID, h.now()); err != nil {
		switch {
		case errors.Is(err, store.ErrExpired):
			h.replaceInteractiveCard(actionCtx, cb, channelID, messageTS, engineReqID, "Onay süresi doldu.", expiredCardBlocks(req, engineReqID)...)
		case errors.Is(err, store.ErrAlreadyClaimed):
			h.postEphemeral(actionCtx, channelID, actorUserID, engineReqID, "Sorgu zaten çalışıyor, reddedilemez.")
		case errors.Is(err, store.ErrAlreadyDecided):
			if latest, gerr := h.store.Get(actionCtx, req.ID); gerr == nil && latest.Status == store.StatusExpired {
				h.replaceInteractiveCard(actionCtx, cb, channelID, messageTS, engineReqID, "Onay süresi doldu.", expiredCardBlocks(latest, engineReqID)...)
			} else {
				log.Printf("slack reject already decided req_id=%s id=%s", engineReqID, req.ID)
			}
		default:
			log.Printf("slack reject failed req_id=%s id=%s err=%v", engineReqID, req.ID, err)
			h.postEphemeral(actionCtx, channelID, actorUserID, engineReqID, "Beklenmeyen bir hata oluştu, lütfen tekrar dene.")
		}
		return
	}

	h.replaceInteractiveCard(
		actionCtx,
		cb,
		channelID,
		messageTS,
		engineReqID,
		"Sorgu reddedildi.",
		rejectedCardBlocks(req, engineReqID, actorUserID)...,
	)
	if req.Artifact != nil && strings.TrimSpace(req.Artifact.SQL) != "" {
		if fbQuestion, ok := feedbackQuestion(req); ok {
			h.sendFeedback(rootCtx, ai.FeedbackRequest{
				RequestID: engineReqID,
				Question:  fbQuestion,
				SQL:       req.Artifact.SQL,
				Verdict:   "rejected",
				Locale:    "tr",
			})
		} else {
			log.Printf("slack feedback skipped req_id=%s reason=followup_rewrite_fallback", engineReqID)
		}
	}
	log.Printf("slack rejected req_id=%s id=%s status=REJECTED", engineReqID, req.ID)
}

// feedbackQuestion returns the clean question to store in ChromaDB feedback.
// For thread follow-ups, it prefers the rewriter's self-contained standalone_query
// and skips feedback when rewriting fell back or produced an empty query so
// unresolved pronoun-heavy follow-ups never pollute few-shot retrieval.
func feedbackQuestion(req store.Request) (string, bool) {
	if req.Artifact != nil && req.Artifact.RewriteContext != nil && req.Artifact.RewriteContext.IsFollowup {
		rc := req.Artifact.RewriteContext
		if rc.Fallback || strings.TrimSpace(rc.StandaloneQuery) == "" {
			return "", false
		}
		return strings.TrimSpace(rc.StandaloneQuery), true
	}
	return req.Question, true
}
