package slack

import (
	"context"
	"log"
	"strings"
	"unicode/utf8"

	"github.com/slack-go/slack"

	"github.com/ozguragain/yuna/orchestrator/internal/ai"
	"github.com/ozguragain/yuna/orchestrator/internal/dbexec"
	"github.com/ozguragain/yuna/orchestrator/internal/store"
)

func (h *Handler) work(ctx context.Context, cmd slack.SlashCommand) {
	started := h.now()
	workCtx, cancel := context.WithTimeout(ctx, h.workTimeout())
	defer cancel()

	question := normalizeSlackLinks(strings.TrimSpace(cmd.Text))
	if question == "" {
		h.postCommandNotice(workCtx, cmd, "", emptyQuestionMessage)
		return
	}
	if utf8.RuneCountInString(question) > maxQuestionRunes {
		h.postCommandNotice(workCtx, cmd, "", questionTooLongMessage)
		return
	}

	question, red, blocked := h.applyInputPII(question)
	if red.Count > 0 {
		log.Printf("slack pii detected user=%s team=%s mode=%s pii_masked_count=%d pii_types=%s",
			cmd.UserID, cmd.TeamID, h.piiMode, red.Count, red.TypesCSV())
		if blocked {
			h.postCommandNotice(workCtx, cmd, "", piiBlockedMessage)
			return
		}
	}
	piiMaskedCount := red.Count

	req, err := h.store.Create(workCtx, store.NewRequest{
		SlackUser:      cmd.UserID,
		Question:       question,
		ChannelID:      cmd.ChannelID,
		SourceSurface:  store.SourceSurfaceSlashQuery,
		ActorRole:      store.DefaultActorRole,
		PIIMaskedCount: piiMaskedCount,
	}, started)
	if err != nil {
		log.Printf("slack create request failed user=%s team=%s err=%v", cmd.UserID, cmd.TeamID, err)
		h.postCommandNotice(workCtx, cmd, "", errorMessage(question, "unknown", err))
		return
	}

	engineReqID := engineRequestID(req.ID)
	res, err := h.ai.Generate(workCtx, ai.Request{
		RequestID:   engineReqID,
		Question:    question,
		UserContext: &ai.UserContext{Locale: "tr", Role: req.ActorRole},
	})
	if err != nil {
		log.Printf("slack generate failed req_id=%s id=%s team=%s err=%v", engineReqID, req.ID, cmd.TeamID, err)
		cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cleanupCancel()

		if ferr := h.store.FailGeneration(cleanupCtx, req.ID, h.now()); ferr != nil {
			log.Printf("slack fail generation failed req_id=%s id=%s err=%v", engineReqID, req.ID, ferr)
		}
		h.postCommandNotice(cleanupCtx, cmd, engineReqID, errorMessage(question, engineReqID, err))
		return
	}

	var (
		preview   *dbexec.Preview
		autoFixed bool
	)
	if h.exec != nil {
		p, perr := h.previewSQL(workCtx, res.SQL)
		if perr != nil && isRetryableDBError(perr) {
			log.Printf("slack preview retry req_id=%s id=%s team=%s err=%v", engineReqID, req.ID, cmd.TeamID, perr)
			retryRes, rerr := h.ai.Generate(workCtx, ai.Request{
				RequestID:   engineReqID,
				Question:    question,
				UserContext: &ai.UserContext{Locale: "tr", Role: req.ActorRole},
				PreviousAttempt: &ai.PreviousAttempt{
					SQL:   res.SQL,
					Error: formatDBErrorForRetry(perr),
				},
			})
			if rerr != nil {
				log.Printf("slack preview retry generate failed req_id=%s id=%s team=%s err=%v", engineReqID, req.ID, cmd.TeamID, rerr)
				h.failGenerationAndNotify(ctx, cmd, req.ID, question, engineReqID, rerr, false)
				return
			}
			p2, perr2 := h.previewSQL(workCtx, retryRes.SQL)
			if perr2 != nil {
				log.Printf("slack preview retry preview failed req_id=%s id=%s team=%s err=%v", engineReqID, req.ID, cmd.TeamID, perr2)
				h.failGenerationAndNotify(ctx, cmd, req.ID, question, engineReqID, perr2, true)
				return
			}
			res = retryRes
			p = p2
			perr = nil
			autoFixed = true
		}
		if perr != nil {
			log.Printf("slack preview failed req_id=%s id=%s team=%s err=%v", engineReqID, req.ID, cmd.TeamID, perr)
			h.failGenerationAndNotify(ctx, cmd, req.ID, question, engineReqID, perr, true)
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
	}
	setNow := h.now()
	if err := h.store.SetPending(workCtx, req.ID, artifact, setNow.Add(approvalTTL), setNow); err != nil {
		log.Printf("slack set pending failed req_id=%s id=%s err=%v", engineReqID, req.ID, err)
		cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cleanupCancel()

		_ = h.store.FailGeneration(cleanupCtx, req.ID, h.now())
		h.postCommandNotice(cleanupCtx, cmd, engineReqID, errorMessage(question, engineReqID, err))
		return
	}

	fallback := sqlMessage(question, res, engineReqID)
	blocks := approvalCardBlocksWithOptions(question, res, preview, engineReqID, req.ID, approvalTTL, approvalCardOptions{
		Attempt:   1,
		AutoFixed: autoFixed,
	})
	if err := h.postCommandCard(workCtx, cmd, engineReqID, fallback, blocks...); err != nil {
		if isChannelAccessError(err) {
			cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
			defer cleanupCancel()
			if ferr := h.store.FailDelivery(cleanupCtx, req.ID, h.now()); ferr != nil {
				log.Printf("slack fail delivery failed req_id=%s id=%s err=%v", engineReqID, req.ID, ferr)
			}
		}
		return
	}
	totalMS := h.now().Sub(started).Milliseconds()
	log.Printf("slack posted approval card req_id=%s id=%s team=%s channel=%s model=%s auto_fixed=%v retry_thinking=%v ai_latency_ms=%d total_ms=%d",
		engineReqID, req.ID, cmd.TeamID, cmd.ChannelID, res.Model.Name, autoFixed, res.RetryThinking, res.LatencyMS, totalMS)
}

func (h *Handler) failGenerationAndNotify(
	rootCtx context.Context,
	cmd slack.SlashCommand,
	storeID, question, engineReqID string,
	err error,
	isDBError bool,
) {
	cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(rootCtx), cleanupTimeout)
	defer cleanupCancel()

	if ferr := h.store.FailGeneration(cleanupCtx, storeID, h.now()); ferr != nil {
		log.Printf("slack fail generation failed req_id=%s id=%s err=%v", engineReqID, storeID, ferr)
	}
	msg := errorMessage(question, engineReqID, err)
	if isDBError {
		msg = previewErrorMessage(question, engineReqID, err)
	}
	h.postCommandNotice(cleanupCtx, cmd, engineReqID, msg)
}
