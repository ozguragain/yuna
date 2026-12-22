package slack

import (
	"context"
	"fmt"
	"log"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/slack-go/slack"
	"github.com/slack-go/slack/slackevents"
	"github.com/slack-go/slack/socketmode"

	"github.com/ozguragain/yuna/orchestrator/internal/ai"
	"github.com/ozguragain/yuna/orchestrator/internal/dbexec"
	"github.com/ozguragain/yuna/orchestrator/internal/redact"
	"github.com/ozguragain/yuna/orchestrator/internal/resultcache"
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

func (h *Handler) previewSQL(ctx context.Context, sqlText string) (dbexec.Preview, error) {
	previewCtx, cancel := context.WithTimeout(ctx, h.effectiveQueryTimeout())
	defer cancel()
	return h.exec.Preview(previewCtx, dbexec.Artifact{
		Kind: "query",
		Tool: "postgres.query",
		SQL:  sqlText,
	})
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
