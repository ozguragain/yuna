package slack

import (
	"context"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/slack-go/slack"
	"github.com/slack-go/slack/slackevents"
	"github.com/slack-go/slack/socketmode"

	"github.com/ozguragain/yuna/orchestrator/internal/ai"
	"github.com/ozguragain/yuna/orchestrator/internal/dbexec"
	"github.com/ozguragain/yuna/orchestrator/internal/redact"
	"github.com/ozguragain/yuna/orchestrator/internal/resultcache"
	"github.com/ozguragain/yuna/orchestrator/internal/stats"
	"github.com/ozguragain/yuna/orchestrator/internal/store"
)

var (
	mentionTagRe   = regexp.MustCompile(`<@[A-Z0-9]+(?:\|[^>]+)?>`)
	slackMailTelRe = regexp.MustCompile(`(?i)<(?:mailto|tel):([^|>]+)(?:\|[^>]+)?>`)
)

const (
	defaultAITimeout     = 120 * time.Second
	defaultQueryTimeout  = 20 * time.Second
	defaultInlineTimeout = 8 * time.Second
	workTimeoutSlack     = 5 * time.Second
	maxWorkTimeout       = 245 * time.Second
	cleanupTimeout       = 5 * time.Second
	feedbackTimeout      = 5 * time.Second
	approvalTTL          = 15 * time.Minute
	maxQuestionRunes     = 500
	maxThreadHistoryLen  = 3
)

// Generator is the subset of ai.Client used by Handler.
type Generator interface {
	Generate(ctx context.Context, req ai.Request) (ai.Response, error)
}

// Mentioner is the optional subset of ai.Client used to route @Yuna mentions.
type Mentioner interface {
	Mention(ctx context.Context, req ai.MentionRequest) (ai.MentionResponse, error)
}

// Analyzer is the optional subset of ai.Client used to narrate cached query results.
type Analyzer interface {
	Analyze(ctx context.Context, req ai.AnalyzeRequest) (ai.AnalyzeResponse, error)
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

// Handler processes Socket Mode slash commands, app_mention events, and
// interactive Block Kit approval actions.
type Handler struct {
	store                 *store.Store
	ai                    Generator
	mentioner             Mentioner
	analyzer              Analyzer
	feedback              FeedbackSender
	exec                  dbexec.Executor
	poster                Poster
	reactor               Reactor
	resultCache           *resultcache.Cache
	aiTimeout             time.Duration
	queryTimeout          time.Duration
	feedbackTimeout       time.Duration
	inlineAnalyzeTimeout  time.Duration
	maxTableRows          int
	cacheMaxRows          int
	piiMode               string
	llmMode               string
	allowExternalAnalysis bool
	workBudget            time.Duration // optional test override for workTimeout
	now                   func() time.Time
	wg                    sync.WaitGroup
}

// NewHandler wires the store, engine client and channel poster.
func NewHandler(st *store.Store, gen Generator, poster Poster, aiTimeout time.Duration) *Handler {
	if aiTimeout <= 0 {
		aiTimeout = defaultAITimeout
	}
	h := &Handler{
		store:                st,
		ai:                   gen,
		poster:               poster,
		aiTimeout:            aiTimeout,
		queryTimeout:         defaultQueryTimeout,
		feedbackTimeout:      feedbackTimeout,
		inlineAnalyzeTimeout: defaultInlineTimeout,
		maxTableRows:         defaultMaxTableRows,
		cacheMaxRows:         resultcache.DefaultMaxRows,
		piiMode:              "redact",
		llmMode:              "self_hosted",
		now:                  time.Now,
	}
	if m, ok := gen.(Mentioner); ok {
		h.mentioner = m
	}
	if a, ok := gen.(Analyzer); ok {
		h.analyzer = a
	}
	if fb, ok := gen.(FeedbackSender); ok {
		h.feedback = fb
	}
	if r, ok := poster.(Reactor); ok {
		h.reactor = r
	}
	return h
}

// SetMentioner attaches an explicit @Yuna mention client (overrides auto-discovery).
func (h *Handler) SetMentioner(m Mentioner) {
	h.mentioner = m
}

// SetAnalyzer attaches an explicit result analyzer client (overrides auto-discovery).
func (h *Handler) SetAnalyzer(a Analyzer) {
	h.analyzer = a
}

// SetResultCache attaches the short-TTL in-memory result cache and thread_turns store.
func (h *Handler) SetResultCache(c *resultcache.Cache) {
	h.resultCache = c
}

// SetAnalysisPolicy configures the zero-egress gate, inline timeout, and cache row cap.
func (h *Handler) SetAnalysisPolicy(llmMode string, allowExternal bool, inlineTimeout time.Duration, cacheMaxRows int) {
	if strings.TrimSpace(llmMode) != "" {
		h.llmMode = strings.ToLower(strings.TrimSpace(llmMode))
	}
	h.allowExternalAnalysis = allowExternal
	if inlineTimeout > 0 {
		h.inlineAnalyzeTimeout = inlineTimeout
	}
	if cacheMaxRows > 0 {
		h.cacheMaxRows = cacheMaxRows
	}
}

func (h *Handler) llmEgressAllowed() bool {
	return h.llmMode != "external_api" || h.allowExternalAnalysis
}

func (h *Handler) effectiveCacheMaxRows() int {
	if h.cacheMaxRows > 0 {
		return h.cacheMaxRows
	}
	return resultcache.DefaultMaxRows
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
// previews on /query and query execution on approval clicks.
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
		h.ackEmpty(ctx, ack, evt.Request)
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

	case socketmode.EventTypeEventsAPI:
		if evt.Request == nil {
			return
		}
		h.ackEmpty(ctx, ack, evt.Request)
		outer, ok := evt.Data.(slackevents.EventsAPIEvent)
		if !ok {
			log.Printf("slack events_api unexpected payload type=%T envelope=%s", evt.Data, evt.Request.EnvelopeID)
			return
		}
		if outer.Type != slackevents.CallbackEvent {
			return
		}
		ev, ok := outer.InnerEvent.Data.(*slackevents.AppMentionEvent)
		if !ok || ev == nil {
			return
		}
		if ev.BotID != "" || strings.TrimSpace(ev.User) == "" {
			log.Printf("slack ignored bot/empty app_mention channel=%s bot_id=%s", ev.Channel, ev.BotID)
			return
		}
		eventID := ""
		if cbEvt, ok := outer.Data.(*slackevents.EventsAPICallbackEvent); ok && cbEvt != nil {
			eventID = strings.TrimSpace(cbEvt.EventID)
		}
		dedupeKey := "event:" + eventID
		if eventID == "" {
			dedupeKey = "mention:" + ev.Channel + ":" + ev.TimeStamp
		}
		fresh, err := h.store.MarkSeen(ctx, dedupeKey, "events_api", h.now())
		if err != nil {
			log.Printf("slack mention dedupe failed key=%s err=%v", dedupeKey, err)
			return
		}
		if !fresh {
			log.Printf("slack duplicate mention key=%s envelope=%s retry_attempt=%d",
				dedupeKey, evt.Request.EnvelopeID, evt.Request.RetryAttempt)
			return
		}
		h.wg.Add(1)
		go func() {
			defer h.wg.Done()
			h.handleMention(ctx, ev)
		}()

	case socketmode.EventTypeSlashCommand:
		if evt.Request == nil {
			return
		}
		h.ackEmpty(ctx, ack, evt.Request)
		cmd, ok := evt.Data.(slack.SlashCommand)
		if !ok {
			log.Printf("slack slash command unexpected payload type=%T envelope=%s", evt.Data, evt.Request.EnvelopeID)
			return
		}
		if cmd.Command != "" && cmd.Command != "/query" {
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
			if evt.Request.EnvelopeID != "" {
				h.ackEmpty(ctx, ack, evt.Request)
			}
			log.Printf("slack ignored event type=%s envelope=%s", evt.Type, evt.Request.EnvelopeID)
		}
	}
}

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

// postCommandNotice sends an ephemeral error/validation message to the user who
// ran /query. Prefers cmd.ResponseURL so it succeeds even in private channels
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

func (h *Handler) postThreadText(ctx context.Context, channelID, threadTS, reqID, text string) {
	if err := h.poster.PostInThread(ctx, channelID, threadTS, text); err != nil {
		log.Printf("slack post thread text failed req_id=%s channel=%s err=%v", reqID, channelID, err)
	}
}

func (h *Handler) ackEmpty(ctx context.Context, ack Acker, req *socketmode.Request) {
	if ack == nil {
		return
	}
	if err := ack.Ack(ctx, req); err != nil {
		log.Printf("slack ack failed envelope=%s err=%v", req.EnvelopeID, err)
	}
}

// applyInputPII is the single entry gate shared by /query and @Yuna (and future
// surfaces) to unwrap Slack mailto/tel mrkdwn links and apply structural PII
// redaction before any text reaches SQLite, Slack error cards, or ai-engine.
func (h *Handler) applyInputPII(raw string) (string, redact.Result, bool) {
	normalized := normalizeSlackLinks(raw)
	if h.piiMode == "off" {
		return normalized, redact.Result{Text: normalized}, false
	}
	red := redact.Text(normalized)
	if red.Count > 0 && h.piiMode == "block" {
		return normalized, red, true
	}
	if red.Count > 0 {
		return red.Text, red, false
	}
	return normalized, red, false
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

func mentionToGenerateResponse(m ai.MentionResponse, engineReqID string) ai.Response {
	return ai.Response{
		RequestID:         engineReqID,
		SQL:                m.SQL,
		SQLTables:          m.SQLTables,
		TimeSeriesEligible: m.TimeSeriesEligible,
		PrimaryMetric:      m.PrimaryMetric,
		NonAdditiveColumns: m.NonAdditiveColumns,
		Explanation:        m.Explanation,
		ContextRefs:       m.ContextRefs,
		RetrievalFallback: m.RetrievalFallback,
		PromptChars:       m.PromptChars,
		PromptVersion:     m.PromptVersion,
		ReferenceDate:     m.ReferenceDate,
		MinDistance:       m.MinDistance,
		PromptTokens:      m.PromptTokens,
		CachedTokens:      m.CachedTokens,
		CacheHitRatio:     m.CacheHitRatio,
		ASTRetried:        m.ASTRetried,
		RetryThinking:     m.RetryThinking,
		GuardUnknown:      m.GuardUnknown,
		Model:             m.Model,
		LatencyMS:         m.LatencyMS,
	}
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
