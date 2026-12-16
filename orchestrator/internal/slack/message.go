package slack

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/slack-go/slack"

	"github.com/ozguragain/yuna/orchestrator/internal/ai"
	"github.com/ozguragain/yuna/orchestrator/internal/dbexec"
)

const (
	maxMessageRunes  = 3000
	maxPostAttempts  = 3
	maxDBDetailRunes = 300
	reactionTimeout  = 2 * time.Second

	emptyQuestionMessage     = "Soru yaz: `/query 2025'te en çok satan 5 ürün?`"
	emptyMentionMessage      = "Merhaba! Şirket verilerini sorgulamak için soruyu `@Yuna` etiketinin yanına yazabilir ya da doğrudan `/query` komutunu kullanabilirsin."
	outOfScopeMessage        = "Bu mesaj bir veritabanı sorgusu gibi görünmüyor. Şema hakkında soru sormak veya benimle sohbet etmek için `@Yuna` etiketini, veri sorgulamak için `/query` komutunu kullanabilirsin."
	questionTooLongMessage   = "Soru en fazla 500 karakter olabilir."
	piiBlockedMessage        = "Soruda kişisel veri (PII) tespit edildi; güvenlik politikası gereği işlenmedi. Kişisel bilgileri çıkarıp tekrar dene."
	queryTimeoutMessage      = "Sorgu zaman aşımına uğradı (15 sn sınırı). Tarih aralığını veya kapsamı daraltıp tekrar dene."
	cacheMissMessage         = "Bu raporun sonuç verisi bellek süresi dolduğu veya servis yeniden başlatıldığı için temizlendi. Tekrar yorumlamam için raporu yeniden çalıştırabilirsin."
	localInsightPrivacyNote  = "🔒 Yerel özet (harici LLM kapalı)"
	localInsightFallbackNote = "Yerel deterministik özet"
	exampleQuestionHint      = `Örnek: "2025 Haziran'da en çok satan 5 ürün?"`
)

// Poster sends and updates messages in a Slack channel, thread, and via response_url.
type Poster interface {
	Post(ctx context.Context, channel, text string) error
	PostInThread(ctx context.Context, channel, threadTS, text string) error
	PostBlocks(ctx context.Context, channel, fallbackText string, blocks ...slack.Block) (string, error)
	PostBlocksInThread(ctx context.Context, channel, threadTS, fallbackText string, blocks ...slack.Block) (string, error)
	UpdateBlocks(ctx context.Context, channel, ts, fallbackText string, blocks ...slack.Block) error
	PostEphemeral(ctx context.Context, channel, user, text string) error
	PostEphemeralBlocks(ctx context.Context, channel, user, fallbackText string, blocks ...slack.Block) error
	PostEphemeralBlocksInThread(ctx context.Context, channel, user, threadTS, fallbackText string, blocks ...slack.Block) error
	PostEphemeralResponse(ctx context.Context, responseURL, text string) error
	PostResponseBlocks(ctx context.Context, responseURL, fallbackText string, replaceOriginal bool, blocks ...slack.Block) error
	DeleteResponse(ctx context.Context, responseURL string) error
}

// Reactor adds and removes best-effort emoji reactions on Slack messages.
type Reactor interface {
	AddReaction(ctx context.Context, channel, ts, emoji string) error
	RemoveReaction(ctx context.Context, channel, ts, emoji string) error
}

// Sender posts messages via chat.postMessage and honours Slack 429 Retry-After
// up to maxPostAttempts times. slack-go does not retry 429 on its own.
type Sender struct {
	api     *slack.Client
	http    *http.Client
	sleepFn func(context.Context, time.Duration) bool
}

// NewSender wraps api for channel posts.
func NewSender(api *slack.Client) *Sender {
	return &Sender{
		api:     api,
		http:    &http.Client{Timeout: 5 * time.Second},
		sleepFn: sleep,
	}
}

// Post sends text as mrkdwn to channel via chat.postMessage.
func (s *Sender) Post(ctx context.Context, channel, text string) error {
	return s.PostInThread(ctx, channel, "", text)
}

// PostInThread sends text as mrkdwn to channel, optionally replying inside threadTS.
func (s *Sender) PostInThread(ctx context.Context, channel, threadTS, text string) error {
	opts := []slack.MsgOption{slack.MsgOptionText(text, false)}
	if threadTS != "" {
		opts = append(opts, slack.MsgOptionTS(threadTS))
	}
	return s.retryOnRateLimit(ctx, "post", channel, func() error {
		_, _, err := s.api.PostMessageContext(ctx, channel, opts...)
		return err
	})
}

// PostBlocks sends a Block Kit message with fallback text via chat.postMessage
// and returns the Slack message timestamp.
func (s *Sender) PostBlocks(ctx context.Context, channel, fallbackText string, blocks ...slack.Block) (string, error) {
	return s.PostBlocksInThread(ctx, channel, "", fallbackText, blocks...)
}

// PostBlocksInThread sends a Block Kit message via chat.postMessage, optionally
// replying inside threadTS, and returns the Slack message timestamp.
func (s *Sender) PostBlocksInThread(ctx context.Context, channel, threadTS, fallbackText string, blocks ...slack.Block) (string, error) {
	opts := []slack.MsgOption{
		slack.MsgOptionText(fallbackText, false),
		slack.MsgOptionBlocks(blocks...),
	}
	if threadTS != "" {
		opts = append(opts, slack.MsgOptionTS(threadTS))
	}
	var ts string
	err := s.retryOnRateLimit(ctx, "post_blocks", channel, func() error {
		var postErr error
		_, ts, postErr = s.api.PostMessageContext(ctx, channel, opts...)
		return postErr
	})
	return ts, err
}

// UpdateBlocks replaces an existing channel message via chat.update.
func (s *Sender) UpdateBlocks(ctx context.Context, channel, ts, fallbackText string, blocks ...slack.Block) error {
	return s.retryOnRateLimit(ctx, "update_blocks", channel, func() error {
		_, _, _, err := s.api.UpdateMessageContext(
			ctx,
			channel,
			ts,
			slack.MsgOptionText(fallbackText, false),
			slack.MsgOptionBlocks(blocks...),
		)
		return err
	})
}

// PostEphemeral sends a user-only notice via chat.postEphemeral.
func (s *Sender) PostEphemeral(ctx context.Context, channel, user, text string) error {
	return s.retryOnRateLimit(ctx, "post_ephemeral", channel, func() error {
		_, err := s.api.PostEphemeralContext(
			ctx,
			channel,
			user,
			slack.MsgOptionText(text, false),
		)
		return err
	})
}

// PostEphemeralBlocks sends a user-only Block Kit card via chat.postEphemeral.
func (s *Sender) PostEphemeralBlocks(ctx context.Context, channel, user, fallbackText string, blocks ...slack.Block) error {
	return s.PostEphemeralBlocksInThread(ctx, channel, user, "", fallbackText, blocks...)
}

// PostEphemeralBlocksInThread sends a user-only Block Kit card via chat.postEphemeral,
// optionally attached to threadTS when threadTS is non-empty.
func (s *Sender) PostEphemeralBlocksInThread(ctx context.Context, channel, user, threadTS, fallbackText string, blocks ...slack.Block) error {
	opts := []slack.MsgOption{
		slack.MsgOptionText(fallbackText, false),
		slack.MsgOptionBlocks(blocks...),
	}
	if threadTS != "" {
		opts = append(opts, slack.MsgOptionTS(threadTS))
	}
	return s.retryOnRateLimit(ctx, "post_ephemeral_blocks", channel, func() error {
		_, err := s.api.PostEphemeralContext(ctx, channel, user, opts...)
		return err
	})
}

// AddReaction adds an emoji reaction with a short timeout and no 429 retry so
// transient reaction errors never delay or block @Yuna responses.
func (s *Sender) AddReaction(ctx context.Context, channel, ts, emoji string) error {
	rctx, cancel := context.WithTimeout(ctx, reactionTimeout)
	defer cancel()
	return s.api.AddReactionContext(rctx, emoji, slack.ItemRef{Channel: channel, Timestamp: ts})
}

// RemoveReaction removes an emoji reaction with a short timeout and no 429 retry.
func (s *Sender) RemoveReaction(ctx context.Context, channel, ts, emoji string) error {
	rctx, cancel := context.WithTimeout(ctx, reactionTimeout)
	defer cancel()
	return s.api.RemoveReactionContext(rctx, emoji, slack.ItemRef{Channel: channel, Timestamp: ts})
}

// PostResponseBlocks posts an ephemeral Block Kit payload to a slash-command
// or block_actions response_url. Setting replaceOriginal=true replaces the
// originating ephemeral card in place.
func (s *Sender) PostResponseBlocks(ctx context.Context, responseURL, fallbackText string, replaceOriginal bool, blocks ...slack.Block) error {
	payload := struct {
		ResponseType    string        `json:"response_type"`
		ReplaceOriginal bool          `json:"replace_original,omitempty"`
		Text            string        `json:"text"`
		Blocks          []slack.Block `json:"blocks"`
	}{
		ResponseType:    "ephemeral",
		ReplaceOriginal: replaceOriginal,
		Text:            fallbackText,
		Blocks:          blocks,
	}
	return s.postResponseJSON(ctx, "response_blocks", responseURL, payload)
}

// DeleteResponse deletes the originating ephemeral message via response_url.
// Per Slack docs, delete_original must be the sole attribute in the JSON body.
func (s *Sender) DeleteResponse(ctx context.Context, responseURL string) error {
	payload := struct {
		DeleteOriginal bool `json:"delete_original"`
	}{
		DeleteOriginal: true,
	}
	return s.postResponseJSON(ctx, "response_delete", responseURL, payload)
}

func (s *Sender) postResponseJSON(ctx context.Context, op, responseURL string, payload any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return s.retryOnRateLimit(ctx, op, "response_url", func() error {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, responseURL, bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := s.http.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()

		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if resp.StatusCode == http.StatusTooManyRequests {
			secs, _ := strconv.Atoi(strings.TrimSpace(resp.Header.Get("Retry-After")))
			return &slack.RateLimitedError{RetryAfter: time.Duration(secs) * time.Second}
		}
		if resp.StatusCode >= 300 {
			return fmt.Errorf("response_url status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
		}
		var slackResp struct {
			OK    bool   `json:"ok"`
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &slackResp) == nil && !slackResp.OK && slackResp.Error != "" {
			return slack.SlackErrorResponse{Err: slackResp.Error}
		}
		return nil
	})
}

func (s *Sender) retryOnRateLimit(ctx context.Context, op, channel string, fn func() error) error {
	for attempt := 0; attempt < maxPostAttempts; attempt++ {
		err := fn()
		if err == nil {
			return nil
		}

		var rl *slack.RateLimitedError
		if !errors.As(err, &rl) || attempt == maxPostAttempts-1 {
			return err
		}

		wait := rl.RetryAfter
		if wait <= 0 {
			wait = time.Second
		}
		log.Printf("slack 429 retry op=%s channel=%s attempt=%d retry_after=%s", op, channel, attempt+1, wait)
		waitFn := s.sleepFn
		if waitFn == nil {
			waitFn = sleep
		}
		if !waitFn(ctx, wait) {
			return ctx.Err()
		}
	}
	return nil
}

// PostEphemeralResponse posts a plain ephemeral notice to a slash command's response_url.
func (s *Sender) PostEphemeralResponse(ctx context.Context, responseURL, text string) error {
	payload := struct {
		ResponseType string `json:"response_type"`
		Text         string `json:"text"`
	}{
		ResponseType: "ephemeral",
		Text:         text,
	}
	return s.postResponseJSON(ctx, "response_ephemeral", responseURL, payload)
}

func isChannelAccessError(err error) bool {
	return isSlackError(err, "not_in_channel") || isSlackError(err, "channel_not_found")
}

func isInvalidBlocks(err error) bool {
	return isSlackError(err, "invalid_blocks")
}

func channelPublishFallbackNote(err error) string {
	if isChannelAccessError(err) {
		return "Sonuç kanala paylaşılamadı (bu kanalda değilim; kanala paylaşmak için önce `/invite @yuna` ile beni davet et). Sonuç yalnızca senin ekranında gösteriliyor."
	}
	return "Sonuç geçici bir hata nedeniyle kanala paylaşılamadı; yalnızca senin ekranında gösteriliyor."
}

func isSlackError(err error, code string) bool {
	if err == nil {
		return false
	}
	var slackErr slack.SlackErrorResponse
	if errors.As(err, &slackErr) {
		return slackErr.Err == code
	}
	return strings.Contains(err.Error(), code)
}

// sqlMessage formats a generated SQL response for the channel in Turkish.
// Slack mrkdwn does not support language tags after triple backticks, so the
// fence stays bare.
func sqlMessage(question string, res ai.Response, reqID string) string {
	model := res.Model.Name
	if model == "" {
		model = "unknown"
	}
	secs := float64(res.LatencyMS) / 1000.0
	body := fmt.Sprintf(
		"*%s*\n```\n%s\n```\n_%s · %.1f s · `%s`_",
		formatQuestion(question),
		strings.TrimSpace(res.SQL),
		model,
		secs,
		reqID,
	)
	return truncateMessage(body, maxMessageRunes)
}

// errorMessage maps engine and transport errors to Turkish user-facing copy.
func errorMessage(question, reqID string, err error) string {
	q := formatQuestion(question)

	var apiErr *ai.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.Code {
		case "OUT_OF_SCOPE":
			return truncateMessage(
				fmt.Sprintf("*%s*\n%s · `%s`", q, outOfScopeMessage, reqID),
				maxMessageRunes,
			)
		case "NO_RELEVANT_SCHEMA":
			detail := strings.TrimSpace(apiErr.Message)
			line := "Bu soru şemayla cevaplanamıyor."
			if detail != "" {
				line = fmt.Sprintf("Bu soru şemayla cevaplanamıyor: %s", detail)
			}
			return truncateMessage(
				fmt.Sprintf("*%s*\n%s\n%s · `%s`", q, line, exampleQuestionHint, reqID),
				maxMessageRunes,
			)
		case "INVALID_OUTPUT":
			return truncateMessage(
				fmt.Sprintf("*%s*\nModel geçerli SQL üretmedi, soruyu somutlaştır. · `%s`", q, reqID),
				maxMessageRunes,
			)
		case "LLM_UNAVAILABLE", "LLM_TIMEOUT", "RETRIEVAL_UNAVAILABLE":
			return truncateMessage(
				fmt.Sprintf("*%s*\nModel yanıt vermedi, birazdan tekrar dene. · `%s`", q, reqID),
				maxMessageRunes,
			)
		}
	}

	var urlErr *url.Error
	if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &urlErr) {
		return truncateMessage(
			fmt.Sprintf("*%s*\nModel yanıt vermedi, birazdan tekrar dene. · `%s`", q, reqID),
			maxMessageRunes,
		)
	}

	return truncateMessage(
		fmt.Sprintf("*%s*\nBeklenmeyen bir hata oluştu. · `%s`", q, reqID),
		maxMessageRunes,
	)
}

// isRetryableDBError reports whether err is a PostgreSQL SQLSTATE error that
// the LLM can reasonably fix on a single previous_attempt retry.
func isRetryableDBError(err error) bool {
	return dbexec.IsRetryable(err)
}

// formatDBErrorForRetry builds a concise, DSN-free PostgreSQL error summary
// suitable for ai-engine's previous_attempt.error field.
func formatDBErrorForRetry(err error) string {
	return dbexec.FormatErrorForRetry(err)
}

// dbErrorMessage maps PostgreSQL SQLSTATE errors and timeouts to concise
// Turkish user-facing copy without leaking connection strings or stack traces.
func dbErrorMessage(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "42501", "25006":
			return "Yetki hatası: sorgu yalnızca izinli `ai` görünümlerini salt okunur okuyabilir."
		case "57014":
			return queryTimeoutMessage
		case "42703", "42P01", "42601", "42883", "42803", "42P10", "42804", "42702", "22007", "22008", "22P02", "22012", "22003":
			detail := truncateRunes(sanitizeInline(pgErr.Message), maxDBDetailRunes)
			if detail != "" {
				return fmt.Sprintf("Sorgu veritabanında doğrulanamadı (`%s`): %s", pgErr.Code, detail)
			}
			return fmt.Sprintf("Sorgu veritabanında doğrulanamadı (`%s`).", pgErr.Code)
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return queryTimeoutMessage
	}
	return "Veritabanı sorguyu çalıştıramadı, birazdan tekrar dene."
}

// previewErrorMessage formats a failed EXPLAIN pre-check for the channel.
func previewErrorMessage(question, reqID string, err error) string {
	return truncateMessage(
		fmt.Sprintf("*%s*\n%s · `%s`", formatQuestion(question), dbErrorMessage(err), reqID),
		maxMessageRunes,
	)
}

func formatQuestion(s string) string {
	q := strings.Join(strings.Fields(s), " ")
	q = strings.ReplaceAll(q, "```", "'''")
	q = strings.ReplaceAll(q, "*", "∗")
	return q
}

func truncateMessage(s string, limit int) string {
	total := utf8.RuneCountInString(s)
	if total <= limit {
		return s
	}
	runes := []rune(s)
	dropped := total - limit
	return fmt.Sprintf("%s\n… %d karakter kısaltıldı", string(runes[:limit]), dropped)
}
