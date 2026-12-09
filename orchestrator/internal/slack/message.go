package slack

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/slack-go/slack"

	"github.com/ozguragain/yuna/orchestrator/internal/ai"
)

const (
	maxMessageRunes = 3000
	maxPostAttempts = 3

	emptyQuestionMessage   = "Soru yaz: `/ask 2025'te en çok satan 5 ürün?`"
	questionTooLongMessage = "Soru en fazla 500 karakter olabilir."
	piiBlockedMessage      = "Soruda kişisel veri (PII) tespit edildi; güvenlik politikası gereği işlenmedi. Kişisel bilgileri çıkarıp tekrar dene."
	notInChannelMessage    = "Bu kanalda değilim. Önce `/invite @yuna` ile beni kanala davet et."
	exampleQuestionHint    = `Örnek: "2025 Haziran'da en çok satan 5 ürün?"`
)

// Poster sends a formatted message to a Slack channel.
type Poster interface {
	Post(ctx context.Context, channel, text string) error
}

// EphemeralResponder sends a one-off ephemeral notice to a slash command's
// response_url. It is only used when chat.postMessage fails with not_in_channel.
type EphemeralResponder interface {
	PostEphemeralResponse(ctx context.Context, responseURL, text string) error
}

// Sender posts messages via chat.postMessage and honours Slack 429 Retry-After
// up to maxPostAttempts times. slack-go does not retry 429 on its own.
type Sender struct {
	api  *slack.Client
	http *http.Client
}

// NewSender wraps api for channel posts.
func NewSender(api *slack.Client) *Sender {
	return &Sender{
		api:  api,
		http: &http.Client{Timeout: 5 * time.Second},
	}
}

// Post sends text as mrkdwn to channel via chat.postMessage.
func (s *Sender) Post(ctx context.Context, channel, text string) error {
	for attempt := 0; attempt < maxPostAttempts; attempt++ {
		_, _, err := s.api.PostMessageContext(
			ctx,
			channel,
			slack.MsgOptionText(text, false),
		)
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
		log.Printf("slack 429 retry channel=%s attempt=%d retry_after=%s", channel, attempt+1, wait)
		if !sleep(ctx, wait) {
			return ctx.Err()
		}
	}
	return nil
}

// PostEphemeralResponse posts an ephemeral notice to a slash command's
// response_url when chat.postMessage cannot reach the channel (not_in_channel).
func (s *Sender) PostEphemeralResponse(ctx context.Context, responseURL, text string) error {
	body, err := json.Marshal(struct {
		ResponseType string `json:"response_type"`
		Text         string `json:"text"`
	}{
		ResponseType: "ephemeral",
		Text:         text,
	})
	if err != nil {
		return err
	}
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
	if resp.StatusCode >= 300 {
		return fmt.Errorf("response_url status %d", resp.StatusCode)
	}
	return nil
}

func isNotInChannel(err error) bool {
	if err == nil {
		return false
	}
	var slackErr slack.SlackErrorResponse
	if errors.As(err, &slackErr) {
		return slackErr.Err == "not_in_channel"
	}
	return strings.Contains(err.Error(), "not_in_channel")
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
