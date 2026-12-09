package slack

import (
	"context"
	"log"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/slack-go/slack"
	"github.com/slack-go/slack/socketmode"

	"github.com/ozguragain/yuna/orchestrator/internal/ai"
	"github.com/ozguragain/yuna/orchestrator/internal/redact"
	"github.com/ozguragain/yuna/orchestrator/internal/store"
)

const (
	defaultAITimeout = 120 * time.Second
	workTimeoutSlack = 5 * time.Second
	maxWorkTimeout   = 125 * time.Second
	cleanupTimeout   = 5 * time.Second
	approvalTTL      = 15 * time.Minute
	maxQuestionRunes = 500
)

// Generator is the subset of ai.Client used by Handler.
type Generator interface {
	Generate(ctx context.Context, req ai.Request) (ai.Response, error)
}

// Acker is the subset of Conn used to acknowledge Socket Mode envelopes.
type Acker interface {
	Ack(ctx context.Context, req *socketmode.Request) error
}

// Handler processes Socket Mode slash commands: ack first, deduplicate in
// SQLite, then generate SQL and post the result to the channel.
type Handler struct {
	store      *store.Store
	ai         Generator
	poster     Poster
	aiTimeout  time.Duration
	piiMode    string
	workBudget time.Duration // optional test override for workTimeout
	now        func() time.Time
	wg         sync.WaitGroup
}

// NewHandler wires the store, engine client and channel poster.
func NewHandler(st *store.Store, gen Generator, poster Poster, aiTimeout time.Duration) *Handler {
	if aiTimeout <= 0 {
		aiTimeout = defaultAITimeout
	}
	return &Handler{
		store:     st,
		ai:        gen,
		poster:    poster,
		aiTimeout: aiTimeout,
		piiMode:   "redact",
		now:       time.Now,
	}
}

// SetPIIMode configures ingress PII handling ("redact", "block", or "off").
func (h *Handler) SetPIIMode(mode string) {
	if mode == "" {
		mode = "redact"
	}
	h.piiMode = mode
}

// Bind adapts HandleEvent to Conn.Consume for a specific connection so every
// envelope is acknowledged on the socket that delivered it.
func (h *Handler) Bind(ack Acker) func(context.Context, socketmode.Event) {
	return func(ctx context.Context, evt socketmode.Event) {
		h.HandleEvent(ctx, ack, evt)
	}
}

// Wait blocks until every spawned slash-command goroutine finishes.
func (h *Handler) Wait() {
	h.wg.Wait()
}

// HandleEvent consumes one Socket Mode event. For slash commands the order is
// fixed: Ack -> MarkSeen -> async work.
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
		if evt.Request != nil && ack != nil {
			if err := ack.Ack(ctx, evt.Request); err != nil {
				log.Printf("slack ack failed envelope=%s err=%v", evt.Request.EnvelopeID, err)
			}
		}
		envelopeID := ""
		if evt.Request != nil {
			envelopeID = evt.Request.EnvelopeID
		}
		log.Printf("slack interactive not implemented envelope=%s", envelopeID)
		return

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
		h.post(workCtx, cmd, "", emptyQuestionMessage)
		return
	}
	if utf8.RuneCountInString(question) > maxQuestionRunes {
		h.post(workCtx, cmd, "", questionTooLongMessage)
		return
	}

	if h.piiMode != "off" {
		red := redact.Text(question)
		if red.Count > 0 {
			log.Printf("slack pii detected user=%s team=%s mode=%s pii_masked_count=%d pii_types=%s",
				cmd.UserID, cmd.TeamID, h.piiMode, red.Count, red.TypesCSV())
			if h.piiMode == "block" {
				h.post(workCtx, cmd, "", piiBlockedMessage)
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
		h.post(workCtx, cmd, "", errorMessage(question, "unknown", err))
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
		h.post(cleanupCtx, cmd, engineReqID, errorMessage(question, engineReqID, err))
		return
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
		h.post(cleanupCtx, cmd, engineReqID, errorMessage(question, engineReqID, err))
		return
	}

	msg := sqlMessage(question, res, engineReqID)
	if err := h.post(workCtx, cmd, engineReqID, msg); err != nil {
		if isNotInChannel(err) {
			cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
			defer cleanupCancel()
			if ferr := h.store.FailDelivery(cleanupCtx, req.ID, h.now()); ferr != nil {
				log.Printf("slack fail delivery failed req_id=%s id=%s err=%v", engineReqID, req.ID, ferr)
			}
		}
		return
	}
	totalMS := h.now().Sub(started).Milliseconds()
	log.Printf("slack posted sql req_id=%s id=%s team=%s channel=%s model=%s ai_latency_ms=%d total_ms=%d",
		engineReqID, req.ID, cmd.TeamID, cmd.ChannelID, res.Model.Name, res.LatencyMS, totalMS)
}

func (h *Handler) post(ctx context.Context, cmd slack.SlashCommand, reqID, text string) error {
	err := h.poster.Post(ctx, cmd.ChannelID, text)
	if err == nil {
		return nil
	}
	log.Printf("slack post failed req_id=%s channel=%s err=%v", reqID, cmd.ChannelID, err)
	if isNotInChannel(err) && cmd.ResponseURL != "" {
		if resp, ok := h.poster.(EphemeralResponder); ok {
			if eerr := resp.PostEphemeralResponse(ctx, cmd.ResponseURL, notInChannelMessage); eerr != nil {
				log.Printf("slack ephemeral fallback failed req_id=%s err=%v", reqID, eerr)
			}
		}
	}
	return err
}

func (h *Handler) workTimeout() time.Duration {
	if h.workBudget > 0 {
		return h.workBudget
	}
	return min(h.aiTimeout+workTimeoutSlack, maxWorkTimeout)
}

func engineRequestID(storeID string) string {
	if len(storeID) >= 12 {
		return "req_" + storeID[:12]
	}
	return "req_" + storeID
}
