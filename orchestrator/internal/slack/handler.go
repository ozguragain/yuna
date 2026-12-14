package slack

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/slack-go/slack"
	"github.com/slack-go/slack/socketmode"

	"github.com/ozguragain/yuna/orchestrator/internal/ai"
	"github.com/ozguragain/yuna/orchestrator/internal/dbexec"
	"github.com/ozguragain/yuna/orchestrator/internal/redact"
	"github.com/ozguragain/yuna/orchestrator/internal/store"
)

const (
	defaultAITimeout    = 120 * time.Second
	defaultQueryTimeout = 20 * time.Second
	workTimeoutSlack    = 5 * time.Second
	maxWorkTimeout      = 245 * time.Second
	cleanupTimeout      = 5 * time.Second
	feedbackTimeout     = 5 * time.Second
	approvalTTL         = 15 * time.Minute
	maxQuestionRunes    = 500
)

// Generator is the subset of ai.Client used by Handler.
type Generator interface {
	Generate(ctx context.Context, req ai.Request) (ai.Response, error)
}

// FeedbackSender is the optional subset of ai.Client used to report approved
// and rejected SQL verdicts to ai-engine's learning loop.
type FeedbackSender interface {
	Feedback(ctx context.Context, req ai.FeedbackRequest) (ai.FeedbackResponse, error)
}

// Acker is the subset of Conn used to acknowledge Socket Mode envelopes.
type Acker interface {
	Ack(ctx context.Context, req *socketmode.Request) error
}

// Handler processes Socket Mode slash commands and interactive Block Kit
// approval actions: ack first, deduplicate in SQLite, then run work async.
type Handler struct {
	store           *store.Store
	ai              Generator
	feedback        FeedbackSender
	exec            dbexec.Executor
	poster          Poster
	aiTimeout       time.Duration
	queryTimeout    time.Duration
	feedbackTimeout time.Duration
	maxTableRows    int
	piiMode         string
	workBudget      time.Duration // optional test override for workTimeout
	now             func() time.Time
	wg              sync.WaitGroup
}

// NewHandler wires the store, engine client and channel poster.
func NewHandler(st *store.Store, gen Generator, poster Poster, aiTimeout time.Duration) *Handler {
	if aiTimeout <= 0 {
		aiTimeout = defaultAITimeout
	}
	h := &Handler{
		store:           st,
		ai:              gen,
		poster:          poster,
		aiTimeout:       aiTimeout,
		queryTimeout:    defaultQueryTimeout,
		feedbackTimeout: feedbackTimeout,
		maxTableRows:    defaultMaxTableRows,
		piiMode:         "redact",
		now:             time.Now,
	}
	if fb, ok := gen.(FeedbackSender); ok {
		h.feedback = fb
	}
	return h
}

// SetFeedback attaches an explicit feedback sender (overrides any FeedbackSender
// auto-discovered on the Generator).
func (h *Handler) SetFeedback(fb FeedbackSender) {
	h.feedback = fb
}

// SetPIIMode configures ingress PII handling ("redact", "block", or "off").
func (h *Handler) SetPIIMode(mode string) {
	if mode == "" {
		mode = "redact"
	}
	h.piiMode = mode
}

// SetExecutor attaches the read-only PostgreSQL executor used for EXPLAIN
// previews on /ask and query execution on approval clicks.
func (h *Handler) SetExecutor(exec dbexec.Executor, queryTimeout time.Duration) {
	h.exec = exec
	if queryTimeout > 0 {
		h.queryTimeout = queryTimeout
	}
}

// SetMaxTableRows sets the maximum number of data rows shown in Slack result
// tables (clamped to 1..99).
func (h *Handler) SetMaxTableRows(n int) {
	h.maxTableRows = clampTableRows(n)
}

// Bind adapts HandleEvent to Conn.Consume for a specific connection so every
// envelope is acknowledged on the socket that delivered it.
func (h *Handler) Bind(ack Acker) func(context.Context, socketmode.Event) {
	return func(ctx context.Context, evt socketmode.Event) {
		h.HandleEvent(ctx, ack, evt)
	}
}

// Wait blocks until every spawned slash-command or action goroutine finishes.
func (h *Handler) Wait() {
	h.wg.Wait()
}

// HandleEvent consumes one Socket Mode event. For slash commands and
// interactive actions the order is fixed: Ack -> MarkSeen -> async work.
func (h *Handler) HandleEvent(ctx context.Context, ack Acker, evt socketmode.Event) {
	switch evt.Type {
	case socketmode.EventTypeHello,
		socketmode.EventTypeConnected,
		socketmode.EventTypeConnecting,
		socketmode.EventTypeConnectionError,
		socketmode.EventTypeInvalidAuth,
		socketmode.EventTypeDisconnect:
		return

	case socketmode.EventTypeInteractive:
		if evt.Request == nil {
			return
		}
		if ack != nil {
			if err := ack.Ack(ctx, evt.Request); err != nil {
				log.Printf("slack ack failed envelope=%s err=%v", evt.Request.EnvelopeID, err)
			}
		}
		cb, ok := evt.Data.(slack.InteractionCallback)
		if !ok {
			log.Printf("slack interactive unexpected payload type=%T envelope=%s", evt.Data, evt.Request.EnvelopeID)
			return
		}
		if cb.Type != slack.InteractionTypeBlockActions || len(cb.ActionCallback.BlockActions) == 0 {
			log.Printf("slack ignored interactive type=%s actions=%d envelope=%s", cb.Type, len(cb.ActionCallback.BlockActions), evt.Request.EnvelopeID)
			return
		}
		fresh, err := h.store.MarkSeen(ctx, evt.Request.EnvelopeID, "interactive", h.now())
		if err != nil {
			log.Printf("slack dedupe failed envelope=%s err=%v", evt.Request.EnvelopeID, err)
			return
		}
		if !fresh {
			log.Printf("slack duplicate interactive envelope=%s retry_attempt=%d retry_reason=%q",
				evt.Request.EnvelopeID, evt.Request.RetryAttempt, evt.Request.RetryReason)
			return
		}
		action := cb.ActionCallback.BlockActions[0]
		if action == nil || (action.ActionID != ActionApproveChannel && action.ActionID != ActionApprovePrivate && action.ActionID != ActionReject) {
			actionID := ""
			if action != nil {
				actionID = action.ActionID
			}
			log.Printf("slack ignored action_id=%q envelope=%s", actionID, evt.Request.EnvelopeID)
			return
		}
		h.wg.Add(1)
		go func() {
			defer h.wg.Done()
			h.handleAction(ctx, cb, action)
		}()

	case socketmode.EventTypeSlashCommand:
		if evt.Request == nil {
			return
		}
		if ack != nil {
			if err := ack.Ack(ctx, evt.Request); err != nil {
				log.Printf("slack ack failed envelope=%s err=%v", evt.Request.EnvelopeID, err)
			}
		}
		cmd, ok := evt.Data.(slack.SlashCommand)
		if !ok {
			log.Printf("slack slash command unexpected payload type=%T envelope=%s", evt.Data, evt.Request.EnvelopeID)
			return
		}
		if cmd.Command != "" && cmd.Command != "/ask" {
			log.Printf("slack ignored command=%q envelope=%s", cmd.Command, evt.Request.EnvelopeID)
			return
		}
		fresh, err := h.store.MarkSeen(ctx, evt.Request.EnvelopeID, "slash", h.now())
		if err != nil {
			log.Printf("slack dedupe failed envelope=%s err=%v", evt.Request.EnvelopeID, err)
			return
		}
		if !fresh {
			log.Printf("slack duplicate envelope=%s retry_attempt=%d retry_reason=%q",
				evt.Request.EnvelopeID, evt.Request.RetryAttempt, evt.Request.RetryReason)
			return
		}
		h.wg.Add(1)
		go func() {
			defer h.wg.Done()
			h.work(ctx, cmd)
		}()

	default:
		if evt.Request != nil {
			if ack != nil && evt.Request.EnvelopeID != "" {
				if err := ack.Ack(ctx, evt.Request); err != nil {
					log.Printf("slack ack failed envelope=%s err=%v", evt.Request.EnvelopeID, err)
				}
			}
			log.Printf("slack ignored event type=%s envelope=%s", evt.Type, evt.Request.EnvelopeID)
		}
	}
}

func (h *Handler) work(ctx context.Context, cmd slack.SlashCommand) {
	started := h.now()
	workCtx, cancel := context.WithTimeout(ctx, h.workTimeout())
	defer cancel()

	question := strings.TrimSpace(cmd.Text)
	if question == "" {
		h.postCommandNotice(workCtx, cmd, "", emptyQuestionMessage)
		return
	}
	if utf8.RuneCountInString(question) > maxQuestionRunes {
		h.postCommandNotice(workCtx, cmd, "", questionTooLongMessage)
		return
	}

	if h.piiMode != "off" {
		red := redact.Text(question)
		if red.Count > 0 {
			log.Printf("slack pii detected user=%s team=%s mode=%s pii_masked_count=%d pii_types=%s",
				cmd.UserID, cmd.TeamID, h.piiMode, red.Count, red.TypesCSV())
			if h.piiMode == "block" {
				h.postCommandNotice(workCtx, cmd, "", piiBlockedMessage)
				return
			}
			question = red.Text
		}
	}

	req, err := h.store.Create(workCtx, store.NewRequest{
		SlackUser: cmd.UserID,
		Question:  question,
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
		UserContext: &ai.UserContext{Locale: "tr"},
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
				UserContext: &ai.UserContext{Locale: "tr"},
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
		Kind: "query",
		Tool: "postgres.query",
		SQL:  res.SQL,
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

func (h *Handler) previewSQL(ctx context.Context, sqlText string) (dbexec.Preview, error) {
	previewCtx, cancel := context.WithTimeout(ctx, h.effectiveQueryTimeout())
	defer cancel()
	return h.exec.Preview(previewCtx, dbexec.Artifact{
		Kind: "query",
		Tool: "postgres.query",
		SQL:  sqlText,
	})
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

	fallback := fmt.Sprintf("Sorgu tamamlandı: %d satır · %d ms · %s", res.RowCount, res.Duration.Milliseconds(), engineReqID)
	target := "private"

	if publishToChannel {
		target = "channel"
		postErr := h.postResultToChannel(cleanupCtx, channelID, claimed, engineReqID, actorUserID, res, fallback)
		if postErr == nil {
			// Delete the ephemeral "Executing..." card ONLY AFTER chat.postMessage
			// succeeds so a failed channel post never leaves the user with nothing.
			if cb.ResponseURL != "" {
				if derr := h.poster.DeleteResponse(cleanupCtx, cb.ResponseURL); derr != nil {
					log.Printf("slack delete ephemeral failed req_id=%s id=%s err=%v", engineReqID, claimed.ID, derr)
				}
			}
		} else {
			log.Printf("slack publish channel result failed req_id=%s id=%s channel=%s err=%v",
				engineReqID, claimed.ID, channelID, postErr)
			h.deliverPrivateResult(cleanupCtx, cb, channelID, messageTS, claimed, engineReqID, actorUserID, res, fallback, channelPublishFallbackNote(postErr))
		}
	} else {
		h.deliverPrivateResult(cleanupCtx, cb, channelID, messageTS, claimed, engineReqID, actorUserID, res, fallback, "")
	}

	h.sendFeedback(rootCtx, ai.FeedbackRequest{
		RequestID: engineReqID,
		Question:  claimed.Question,
		SQL:       claimed.Artifact.SQL,
		Verdict:   "approved",
		Locale:    "tr",
		Execution: &ai.Execution{
			Success:    true,
			RowCount:   res.RowCount,
			DurationMS: int(res.Duration.Milliseconds()),
		},
	})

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

	retryRes, genErr := h.ai.Generate(retryCtx, ai.Request{
		RequestID:   engineReqID,
		Question:    claimed.Question,
		UserContext: &ai.UserContext{Locale: "tr"},
		PreviousAttempt: &ai.PreviousAttempt{
			SQL:   claimed.Artifact.SQL,
			Error: formatDBErrorForRetry(execErr),
		},
	})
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
		Kind: "query",
		Tool: "postgres.query",
		SQL:  retryRes.SQL,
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
	fallback string,
) error {
	blocks := resultCardBlocks(claimed, engineReqID, actorUserID, res, h.effectiveMaxTableRows(), resultCardOptions{})
	_, err := h.poster.PostBlocks(ctx, channelID, fallback, blocks...)
	if isInvalidBlocks(err) {
		log.Printf("slack table invalid_blocks fallback target=channel req_id=%s id=%s cols=%d rows=%d",
			engineReqID, claimed.ID, len(res.Columns), res.RowCount)
		codeBlocks := resultCardBlocks(claimed, engineReqID, actorUserID, res, h.effectiveMaxTableRows(), resultCardOptions{ForceCodeTable: true})
		_, err = h.poster.PostBlocks(ctx, channelID, fallback, codeBlocks...)
	}
	return err
}

func (h *Handler) deliverPrivateResult(
	ctx context.Context,
	cb slack.InteractionCallback,
	channelID, messageTS string,
	claimed store.Request,
	engineReqID, actorUserID string,
	res dbexec.Result,
	fallback, channelNote string,
) {
	opts := resultCardOptions{Private: true, ChannelNote: channelNote}
	blocks := resultCardBlocks(claimed, engineReqID, actorUserID, res, h.effectiveMaxTableRows(), opts)
	err := h.replaceInteractiveCardErr(ctx, cb, channelID, messageTS, fallback, blocks...)
	if isInvalidBlocks(err) {
		log.Printf("slack table invalid_blocks fallback target=private req_id=%s id=%s cols=%d rows=%d",
			engineReqID, claimed.ID, len(res.Columns), res.RowCount)
		opts.ForceCodeTable = true
		codeBlocks := resultCardBlocks(claimed, engineReqID, actorUserID, res, h.effectiveMaxTableRows(), opts)
		err = h.replaceInteractiveCardErr(ctx, cb, channelID, messageTS, fallback, codeBlocks...)
	}
	if err != nil {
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
		h.sendFeedback(rootCtx, ai.FeedbackRequest{
			RequestID: engineReqID,
			Question:  req.Question,
			SQL:       req.Artifact.SQL,
			Verdict:   "rejected",
			Locale:    "tr",
		})
	}
	log.Printf("slack rejected req_id=%s id=%s status=REJECTED", engineReqID, req.ID)
}

// postCommandNotice sends an ephemeral error/validation message to the user who
// ran /ask. Prefers cmd.ResponseURL so it succeeds even in private channels
// where @yuna is not yet a member, falling back to chat.postEphemeral.
func (h *Handler) postCommandNotice(ctx context.Context, cmd slack.SlashCommand, reqID, text string) {
	if cmd.ResponseURL != "" {
		if err := h.poster.PostEphemeralResponse(ctx, cmd.ResponseURL, text); err != nil {
			log.Printf("slack command response_url failed req_id=%s err=%v", reqID, err)
		}
		return
	}
	if err := h.poster.PostEphemeral(ctx, cmd.ChannelID, cmd.UserID, text); err != nil {
		log.Printf("slack post ephemeral failed req_id=%s channel=%s err=%v", reqID, cmd.ChannelID, err)
	}
}

// postCommandCard sends the ephemeral Block Kit approval card to the requester.
// Prefers cmd.ResponseURL (works even in uninvited private channels), falling
// back to chat.postEphemeral when ResponseURL is empty.
func (h *Handler) postCommandCard(ctx context.Context, cmd slack.SlashCommand, reqID, fallbackText string, blocks ...slack.Block) error {
	if cmd.ResponseURL != "" {
		err := h.poster.PostResponseBlocks(ctx, cmd.ResponseURL, fallbackText, false, blocks...)
		if err != nil {
			log.Printf("slack post response card failed req_id=%s err=%v", reqID, err)
		}
		return err
	}
	err := h.poster.PostEphemeralBlocks(ctx, cmd.ChannelID, cmd.UserID, fallbackText, blocks...)
	if err != nil {
		log.Printf("slack post ephemeral card failed req_id=%s channel=%s err=%v", reqID, cmd.ChannelID, err)
	}
	return err
}

func (h *Handler) replaceInteractiveCard(ctx context.Context, cb slack.InteractionCallback, channelID, messageTS, reqID, fallbackText string, blocks ...slack.Block) {
	if err := h.replaceInteractiveCardErr(ctx, cb, channelID, messageTS, fallbackText, blocks...); err != nil {
		log.Printf("slack replace interactive card failed req_id=%s channel=%s err=%v", reqID, channelID, err)
	}
}

func (h *Handler) replaceInteractiveCardErr(ctx context.Context, cb slack.InteractionCallback, channelID, messageTS, fallbackText string, blocks ...slack.Block) error {
	if cb.ResponseURL != "" {
		return h.poster.PostResponseBlocks(ctx, cb.ResponseURL, fallbackText, true, blocks...)
	}
	if channelID == "" || messageTS == "" {
		return fmt.Errorf("missing update target channel=%q ts=%q", channelID, messageTS)
	}
	return h.poster.UpdateBlocks(ctx, channelID, messageTS, fallbackText, blocks...)
}

func (h *Handler) postEphemeral(ctx context.Context, channelID, userID, reqID, text string) {
	if channelID == "" || userID == "" {
		return
	}
	if err := h.poster.PostEphemeral(ctx, channelID, userID, text); err != nil {
		log.Printf("slack post ephemeral failed req_id=%s channel=%s err=%v", reqID, channelID, err)
	}
}

func (h *Handler) workTimeout() time.Duration {
	if h.workBudget > 0 {
		return h.workBudget
	}
	return min(2*h.aiTimeout+workTimeoutSlack, maxWorkTimeout)
}

func (h *Handler) actionTimeout() time.Duration {
	if h.workBudget > 0 {
		return h.workBudget
	}
	return min(h.effectiveQueryTimeout()+workTimeoutSlack, maxWorkTimeout)
}

func (h *Handler) retryTimeout() time.Duration {
	if h.workBudget > 0 {
		return h.workBudget
	}
	return min(h.aiTimeout+h.effectiveQueryTimeout()+workTimeoutSlack, maxWorkTimeout)
}

func (h *Handler) effectiveQueryTimeout() time.Duration {
	if h.queryTimeout > 0 {
		return h.queryTimeout
	}
	return defaultQueryTimeout
}

func (h *Handler) effectiveMaxTableRows() int {
	return clampTableRows(h.maxTableRows)
}

func engineRequestID(storeID string) string {
	if len(storeID) >= 12 {
		return "req_" + storeID[:12]
	}
	return "req_" + storeID
}
