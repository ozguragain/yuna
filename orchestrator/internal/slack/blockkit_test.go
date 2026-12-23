package slack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/slack-go/slack"

	"github.com/ozguragain/yuna/orchestrator/internal/ai"
	"github.com/ozguragain/yuna/orchestrator/internal/dbexec"
	"github.com/ozguragain/yuna/orchestrator/internal/store"
)

func TestApprovalCardBlocks(t *testing.T) {
	storeID := "0123456789abcdef0123456789abcdef"
	engineID := engineRequestID(storeID)
	res := ai.Response{
		RequestID:   engineID,
		SQL:         "SELECT p.name, SUM(oi.quantity) AS adet FROM order_items oi JOIN products p ON p.id = oi.product_id GROUP BY p.name LIMIT 5",
		Explanation: "En çok satan 5 ürünü listeler.",
		Model:       ai.Model{Provider: "external_api", Name: "nemotron-3.5"},
		LatencyMS:   1240,
	}
	preview := &dbexec.Preview{
		PlanRows: 5,
		EstCost:  14.2,
		Warnings: []string{"NOTICE: sequential scan on orders"},
	}

	blocks := approvalCardBlocks("2025 Haziran'da en çok satan 5 ürün?", res, preview, engineID, storeID, 15*time.Minute)
	raw, err := json.Marshal(blocks)
	if err != nil {
		t.Fatalf("json.Marshal(blocks): %v", err)
	}
	wire := string(raw)

	if _, ok := blocks[0].(*slack.HeaderBlock); !ok {
		t.Fatalf("blocks[0] = %T, want *slack.HeaderBlock", blocks[0])
	}

	for _, want := range []string{
		"Sorgu Onayı",
		"2025 Haziran'da en çok satan 5 ürün?",
		"En çok satan 5 ürünü listeler.",
		"nemotron-3.5",
		"1.2 s",
		"Tahmini ~5 satır (maliyet 14.2)",
		"15 dk geçerli",
		engineID,
		"NOTICE: sequential scan on orders",
	} {
		if !strings.Contains(wire, want) {
			t.Errorf("approval card JSON missing %q:\n%s", want, wire)
		}
	}
	if strings.Contains(wire, "```sql") {
		t.Errorf("approval card must use bare code fence, got:\n%s", wire)
	}

	var foundActions bool
	for _, b := range blocks {
		act, ok := b.(*slack.ActionBlock)
		if !ok {
			continue
		}
		foundActions = true
		if act.BlockID != BlockApprovalActions {
			t.Errorf("action block_id = %q, want %q", act.BlockID, BlockApprovalActions)
		}
		if len(act.Elements.ElementSet) != 3 {
			t.Fatalf("action elements = %d, want 3 (channel, private, reject)", len(act.Elements.ElementSet))
		}
		btnChannel := act.Elements.ElementSet[0].(*slack.ButtonBlockElement)
		btnPrivate := act.Elements.ElementSet[1].(*slack.ButtonBlockElement)
		btnReject := act.Elements.ElementSet[2].(*slack.ButtonBlockElement)

		if btnChannel.ActionID != ActionApproveChannel || btnChannel.Style != slack.StylePrimary || btnChannel.Value != storeID {
			t.Errorf("channel button = (%q, %q, %q)", btnChannel.ActionID, btnChannel.Style, btnChannel.Value)
		}
		if btnPrivate.ActionID != ActionApprovePrivate || btnPrivate.Style != slack.StyleDefault || btnPrivate.Value != storeID {
			t.Errorf("private button = (%q, %q, %q)", btnPrivate.ActionID, btnPrivate.Style, btnPrivate.Value)
		}
		if btnReject.ActionID != ActionReject || btnReject.Style != slack.StyleDanger || btnReject.Value != storeID {
			t.Errorf("reject button = (%q, %q, %q)", btnReject.ActionID, btnReject.Style, btnReject.Value)
		}
		for _, btn := range []*slack.ButtonBlockElement{btnChannel, btnPrivate, btnReject} {
			if strings.Contains(btn.Value, "SELECT") {
				t.Fatalf("button value must never carry SQL: %q", btn.Value)
			}
		}
	}
	if !foundActions {
		t.Fatal("approval card missing ActionBlock")
	}
}

func TestApprovalCardLongSQLRespectsSlackSectionLimit(t *testing.T) {
	longSQL := "SELECT " + strings.Repeat("col_name, ", 500) + "1 FROM orders"
	blocks := approvalCardBlocks(
		"Çok uzun sorgu?",
		ai.Response{SQL: longSQL, Model: ai.Model{Name: "m"}, LatencyMS: 500},
		nil,
		"req_0123456789ab",
		"0123456789abcdef0123456789abcdef",
		15*time.Minute,
	)

	sqlSec, ok := blocks[2].(*slack.SectionBlock)
	if !ok {
		t.Fatalf("blocks[2] = %T, want *slack.SectionBlock", blocks[2])
	}
	text := sqlSec.Text.Text
	if runes := utf8.RuneCountInString(text); runes > 3000 {
		t.Fatalf("SQL section length = %d runes, want <= 3000", runes)
	}
	if !strings.HasPrefix(text, "```\n") || !strings.HasSuffix(text, "\n```") {
		t.Fatalf("truncated SQL section broke code fence: %q", text)
	}
	if !strings.Contains(text, "karakter kısaltıldı") {
		t.Fatalf("truncated SQL section missing truncation note: %q", text)
	}
}

func TestResultCardBlocksAnswerFirstTableAndLimits(t *testing.T) {
	req := store.Request{
		ID:       "0123456789abcdef0123456789abcdef",
		Question: "Sipariş özeti",
		Artifact: &store.Artifact{Kind: "query", Tool: "postgres.query", SQL: "SELECT id, name FROM orders"},
	}

	t.Run("zero rows omits table block", func(t *testing.T) {
		blocks := resultCardBlocks(req, "req_0123456789ab", "U1", dbexec.Result{
			Columns:  []string{"id", "name"},
			RowCount: 0,
			Duration: 12 * time.Millisecond,
		}, 20, resultCardOptions{})

		for _, b := range blocks {
			if _, isTbl := b.(*slack.TableBlock); isTbl {
				t.Fatal("zero-row result must not include TableBlock")
			}
		}
		raw, _ := json.Marshal(blocks)
		if !strings.Contains(string(raw), "kayıt bulunamadı") {
			t.Fatalf("missing zero-row notice: %s", string(raw))
		}
	})

	t.Run("answer-first layout, column_settings and cell normalization", func(t *testing.T) {
		longVal := strings.Repeat("ş", maxTableCellRunes+15)
		res := dbexec.Result{
			Columns: []string{"ürün", "not", "adet"},
			Rows: [][]string{
				{"Pamuklu Gömlek", "", "12"},
				{longVal, "NULL", "45.5"},
			},
			RowCount: 2,
			Duration: 25 * time.Millisecond,
		}
		blocks := resultCardBlocks(req, "req_0123456789ab", "U1", res, 20, resultCardOptions{Private: true})

		tableIdx, sqlIdx := -1, -1
		var tbl *slack.TableBlock
		for i, b := range blocks {
			if tb, ok := b.(*slack.TableBlock); ok {
				tableIdx = i
				tbl = tb
			}
			if sec, ok := b.(*slack.SectionBlock); ok && sec.Text != nil && strings.Contains(sec.Text.Text, "SELECT id, name") {
				sqlIdx = i
			}
		}
		if tbl == nil {
			t.Fatal("expected *slack.TableBlock")
		}
		if tableIdx != 1 || sqlIdx != -1 {
			t.Fatalf("expected clean 3-layer card (insight -> table -> context, no raw SQL), got tableIdx=%d sqlIdx=%d", tableIdx, sqlIdx)
		}
		if tbl.BlockID != BlockResultTable+"_req_0123456789ab" {
			t.Errorf("table block_id = %q, want unique per request", tbl.BlockID)
		}
		if len(tbl.ColumnSettings) != 3 {
			t.Fatalf("column_settings len = %d, want 3", len(tbl.ColumnSettings))
		}
		if !tbl.ColumnSettings[0].IsWrapped || tbl.ColumnSettings[0].Align != slack.ColumnAlignmentLeft {
			t.Errorf("text col setting = %+v, want left+wrapped", tbl.ColumnSettings[0])
		}
		if tbl.ColumnSettings[2].Align != slack.ColumnAlignmentRight {
			t.Errorf("numeric col setting = %+v, want right aligned", tbl.ColumnSettings[2])
		}

		// Empty cell normalized to "—"
		if got := tbl.Rows[1][1].(*slack.TableRawTextCell).Text; got != "—" {
			t.Errorf("empty cell = %q, want %q", got, "—")
		}
		// Long Turkish cell truncated cleanly on rune boundary
		longCell := tbl.Rows[2][0].(*slack.TableRawTextCell).Text
		if runes := utf8.RuneCountInString(longCell); runes != maxTableCellRunes || !strings.HasSuffix(longCell, "…") {
			t.Errorf("long cell = (%d runes, %q), want %d runes ending with …", runes, longCell, maxTableCellRunes)
		}

		raw, err := json.Marshal(blocks)
		if err != nil {
			t.Fatalf("json.Marshal(blocks): %v", err)
		}
		if !strings.Contains(string(raw), "Geçici görünüm") {
			t.Errorf("private card missing ephemeral notice:\n%s", string(raw))
		}
	})

	t.Run("aggregate table chars exceeding 9500 falls back to monospace code table", func(t *testing.T) {
		cols := make([]string, 10)
		for i := range cols {
			cols[i] = fmt.Sprintf("col_%d", i)
		}
		// 10 cols * 15 rows * 75 chars = 11,250 chars > maxTableTotalRunes (9500)
		rows := make([][]string, 15)
		cellVal := strings.Repeat("a", 75)
		for r := range rows {
			row := make([]string, 10)
			for c := range row {
				row[c] = cellVal
			}
			rows[r] = row
		}
		blocks := resultCardBlocks(req, "req_0123456789ab", "U1", dbexec.Result{
			Columns:  cols,
			Rows:     rows,
			RowCount: 15,
		}, 20, resultCardOptions{})

		for _, b := range blocks {
			if _, isTbl := b.(*slack.TableBlock); isTbl {
				t.Fatal("table exceeding 9500 aggregate chars must fall back to code table")
			}
		}
	})

	t.Run("display cap and db truncation notes", func(t *testing.T) {
		rows25 := make([][]string, 25)
		for i := range rows25 {
			rows25[i] = []string{fmt.Sprintf("%d", i+1)}
		}
		blocks := resultCardBlocks(req, "req_0123456789ab", "U1", dbexec.Result{
			Columns:  []string{"id"},
			Rows:     rows25,
			RowCount: 25,
		}, 20, resultCardOptions{})
		raw, _ := json.Marshal(blocks)
		if !strings.Contains(string(raw), "Toplam 25 satırdan ilk 20 satır gösteriliyor.") {
			t.Fatalf("missing display truncation note: %s", string(raw))
		}

		rows100 := make([][]string, 100)
		for i := range rows100 {
			rows100[i] = []string{fmt.Sprintf("%d", i+1)}
		}
		blocks = resultCardBlocks(req, "req_0123456789ab", "U1", dbexec.Result{
			Columns:   []string{"id"},
			Rows:      rows100,
			RowCount:  100,
			Truncated: true,
		}, 20, resultCardOptions{})
		raw, _ = json.Marshal(blocks)
		if !strings.Contains(string(raw), "İlk 20 satır gösteriliyor (veritabanı 100 satır sınırında kısaltıldı).") {
			t.Fatalf("missing DB truncation note: %s", string(raw))
		}
	})
}

func TestResultCardBlocksWideTableAndForceFallback(t *testing.T) {
	req := store.Request{
		ID:       "0123456789abcdef0123456789abcdef",
		Question: "Geniş tablo",
		Artifact: &store.Artifact{Kind: "query", Tool: "postgres.query", SQL: "SELECT * FROM wide"},
	}

	cols := make([]string, maxTableCols+1)
	row := make([]string, maxTableCols+1)
	for i := range cols {
		cols[i] = fmt.Sprintf("c%d", i+1)
		row[i] = fmt.Sprintf("v%d", i+1)
	}

	for _, tc := range []struct {
		name  string
		cols  []string
		rows  [][]string
		force bool
	}{
		{"21 columns triggers monospace fallback", cols, [][]string{row}, false},
		{"forceCodeTable triggers monospace fallback", []string{"a", "b"}, [][]string{{"1", "2"}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			blocks := resultCardBlocks(req, "req_0123456789ab", "U1", dbexec.Result{
				Columns:  tc.cols,
				Rows:     tc.rows,
				RowCount: len(tc.rows),
			}, 20, resultCardOptions{ForceCodeTable: tc.force})

			var hasCodeTable bool
			for _, b := range blocks {
				if _, isTbl := b.(*slack.TableBlock); isTbl {
					t.Fatal("fallback must not emit TableBlock")
				}
				if sec, ok := b.(*slack.SectionBlock); ok && sec.Text != nil {
					if runes := utf8.RuneCountInString(sec.Text.Text); runes > 3000 {
						t.Fatalf("section exceeds 3000 runes: %d", runes)
					}
					if strings.Contains(sec.Text.Text, tc.cols[0]) && strings.HasPrefix(sec.Text.Text, "```\n") && strings.HasSuffix(sec.Text.Text, "\n```") {
						hasCodeTable = true
					}
				}
			}
			if !hasCodeTable {
				t.Fatal("expected monospace code table section")
			}
		})
	}
}

func TestStatusCardsHaveNoActionButtons(t *testing.T) {
	req := store.Request{
		ID:       "0123456789abcdef0123456789abcdef",
		Question: "Toplam sipariş?",
		Artifact: &store.Artifact{Kind: "query", Tool: "postgres.query", SQL: "SELECT count(*) FROM orders"},
	}
	engineID := "req_0123456789ab"

	cases := []struct {
		name   string
		blocks []slack.Block
		want   string
	}{
		{"executing", executingCardBlocks(req, engineID, "U1"), "çalıştırılıyor"},
		{"rejected", rejectedCardBlocks(req, engineID, "U1"), "reddetti"},
		{"expired", expiredCardBlocks(req, engineID), "süresi doldu"},
		{"exec error", execErrorCardBlocks(req, engineID, &pgconn.PgError{Code: "42501", Message: "permission denied"}), "Yetki hatası"},
		{"integrity error", integrityErrorCardBlocks(req, engineID), "bütünlük doğrulaması"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, b := range tc.blocks {
				if _, ok := b.(*slack.ActionBlock); ok {
					t.Fatalf("%s card must not include ActionBlock", tc.name)
				}
			}
			raw, err := json.Marshal(tc.blocks)
			if err != nil {
				t.Fatalf("json.Marshal: %v", err)
			}
			if !strings.Contains(string(raw), tc.want) || !strings.Contains(string(raw), engineID) {
				t.Fatalf("%s card missing %q or %q:\n%s", tc.name, tc.want, engineID, string(raw))
			}
		})
	}
}

func TestDBErrorMessageMapping(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		want   string
		forbid string
	}{
		{
			name: "42501 permission denied",
			err:  fmt.Errorf("query: %w", &pgconn.PgError{Code: "42501", Message: "permission denied for table employees"}),
			want: "Yetki hatası",
		},
		{
			name: "25006 read-only transaction",
			err:  fmt.Errorf("query: %w", &pgconn.PgError{Code: "25006", Message: "cannot execute INSERT in a read-only transaction"}),
			want: "Yetki hatası",
		},
		{
			name: "57014 statement timeout",
			err:  fmt.Errorf("query: %w", &pgconn.PgError{Code: "57014", Message: "canceling statement due to statement timeout"}),
			want: "zaman aşımına uğradı",
		},
		{
			name: "context deadline exceeded",
			err:  fmt.Errorf("query: %w", context.DeadlineExceeded),
			want: "zaman aşımına uğradı",
		},
		{
			name: "42703 undefined column",
			err:  fmt.Errorf("explain: %w", &pgconn.PgError{Code: "42703", Message: `column "foo" does not exist`}),
			want: "`42703`",
		},
		{
			name: "42P01 undefined table",
			err:  fmt.Errorf("explain: %w", &pgconn.PgError{Code: "42P01", Message: `relation "secret" does not exist`}),
			want: "`42P01`",
		},
		{
			name:   "generic error hides internal DSN/details",
			err:    errors.New("dial tcp postgres://ai_readonly:secret@postgres:5432/company: connection refused"),
			want:   "Veritabanı sorguyu çalıştıramadı",
			forbid: "secret",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := dbErrorMessage(tc.err)
			if !strings.Contains(got, tc.want) {
				t.Errorf("dbErrorMessage() = %q, want substring %q", got, tc.want)
			}
			if tc.forbid != "" && strings.Contains(got, tc.forbid) {
				t.Errorf("dbErrorMessage() leaked %q in %q", tc.forbid, got)
			}
		})
	}
}

func TestSlackErrorHelpers(t *testing.T) {
	if !isInvalidBlocks(slack.SlackErrorResponse{Err: "invalid_blocks"}) {
		t.Error("expected true for invalid_blocks")
	}
	if !isChannelAccessError(slack.SlackErrorResponse{Err: "not_in_channel"}) {
		t.Error("expected true for not_in_channel")
	}
	if !isChannelAccessError(slack.SlackErrorResponse{Err: "channel_not_found"}) {
		t.Error("expected true for channel_not_found")
	}
	if isChannelAccessError(slack.SlackErrorResponse{Err: "ratelimited"}) {
		t.Error("expected false for ratelimited")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSenderBlocksResponseDeleteAndRetry(t *testing.T) {
	calls := make(map[string]int)
	var updateBlocksRaw string
	var deleteBody string

	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		path := r.URL.Path
		calls[path]++

		if path == "/api/chat.update" && calls[path] == 1 {
			return &http.Response{
				StatusCode: http.StatusTooManyRequests,
				Header:     http.Header{"Retry-After": []string{"1"}, "Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"ok":false,"error":"ratelimited"}`)),
			}, nil
		}

		switch path {
		case "/api/chat.postMessage":
			return jsonResp(`{"ok":true,"channel":"C1","ts":"1700000000.000100"}`), nil
		case "/api/chat.update":
			_ = r.ParseForm()
			updateBlocksRaw = r.FormValue("blocks")
			return jsonResp(`{"ok":true,"channel":"C1","ts":"1700000000.000100"}`), nil
		case "/api/chat.postEphemeral":
			return jsonResp(`{"ok":true,"message_ts":"1700000000.000200"}`), nil
		case "/response_delete":
			raw, _ := io.ReadAll(r.Body)
			deleteBody = strings.TrimSpace(string(raw))
			return jsonResp(`{"ok":true}`), nil
		case "/response_blocks":
			return jsonResp(`{"ok":true}`), nil
		default:
			return jsonResp(`{"ok":false,"error":"unknown_method"}`), nil
		}
	})

	api := slack.New(
		"xoxb-test",
		slack.OptionAPIURL("https://slack.test/api/"),
		slack.OptionHTTPClient(&http.Client{Transport: transport}),
	)

	sender := NewSender(api)
	sender.http = &http.Client{Transport: transport}
	sender.sleepFn = func(context.Context, time.Duration) bool { return true }
	ctx := context.Background()

	ts, err := sender.PostBlocks(ctx, "C1", "fallback", mrkdwnSection("hello"))
	if err != nil || ts != "1700000000.000100" {
		t.Fatalf("PostBlocks = (%q, %v)", ts, err)
	}
	if err := sender.UpdateBlocks(ctx, "C1", ts, "updated", mrkdwnSection("done")); err != nil {
		t.Fatalf("UpdateBlocks: %v", err)
	}
	if calls["/api/chat.update"] != 2 || !strings.Contains(updateBlocksRaw, "done") {
		t.Fatalf("chat.update calls=%d blocks=%q", calls["/api/chat.update"], updateBlocksRaw)
	}
	if err := sender.PostEphemeralBlocks(ctx, "C1", "U1", "fallback", mrkdwnSection("ephemeral")); err != nil {
		t.Fatalf("PostEphemeralBlocks: %v", err)
	}
	if err := sender.PostResponseBlocks(ctx, "https://slack.test/response_blocks", "fallback", true, mrkdwnSection("ok")); err != nil {
		t.Fatalf("PostResponseBlocks: %v", err)
	}
	if err := sender.DeleteResponse(ctx, "https://slack.test/response_delete"); err != nil {
		t.Fatalf("DeleteResponse: %v", err)
	}
	// Per Slack docs, delete_original must be the sole JSON attribute.
	if deleteBody != `{"delete_original":true}` {
		t.Fatalf("DeleteResponse body = %q, want sole attribute {\"delete_original\":true}", deleteBody)
	}
}

func jsonResp(body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestApprovalCardRetryOptionsAndRetryableClassifier(t *testing.T) {
	storeID := "0123456789abcdef0123456789abcdef"
	engineID := engineRequestID(storeID)
	res := ai.Response{
		RequestID:   engineID,
		SQL:         "SELECT id FROM orders",
		Explanation: "Düzeltilmiş sorgu.",
		Model:       ai.Model{Provider: "external_api", Name: "nemotron-3.5"},
		LatencyMS:   2100,
	}

	autoFixed := approvalCardBlocksWithOptions("Toplam sipariş?", res, nil, engineID, storeID, 15*time.Minute, approvalCardOptions{
		Attempt:   1,
		AutoFixed: true,
	})
	rawAuto, _ := json.Marshal(autoFixed)
	if !strings.Contains(string(rawAuto), "1 otomatik düzeltme") {
		t.Fatalf("missing auto-fix context note: %s", string(rawAuto))
	}

	attempt2 := approvalCardBlocksWithOptions("Toplam sipariş?", res, nil, engineID, storeID, 15*time.Minute, approvalCardOptions{
		Attempt:       2,
		PreviousError: "Sorgu veritabanında doğrulanamadı (`22012`): division by zero",
	})
	raw2, _ := json.Marshal(attempt2)
	wire2 := string(raw2)
	for _, want := range []string{"Sorgu Onayı (Deneme 2/2)", "Önceki deneme hatası:", "division by zero", "yuna_approval_actions_attempt_2"} {
		if !strings.Contains(wire2, want) {
			t.Errorf("attempt 2 card missing %q:\n%s", want, wire2)
		}
	}

	retrying := retryingCardBlocks(store.Request{
		ID:       storeID,
		Question: "Toplam sipariş?",
		Artifact: &store.Artifact{Kind: "query", Tool: "postgres.query", SQL: "SELECT 1/0"},
	}, engineID)
	rawRetrying, _ := json.Marshal(retrying)
	if !strings.Contains(string(rawRetrying), "Sorgu Düzeltiliyor") {
		t.Fatalf("retrying card missing title: %s", string(rawRetrying))
	}

	for _, code := range []string{"42601", "42703", "42P01", "42883", "42803", "22008", "22P02", "22012"} {
		err := &pgconn.PgError{Code: code, Message: "boom"}
		if !isRetryableDBError(err) {
			t.Errorf("SQLSTATE %s should be retryable", code)
		}
		if got := formatDBErrorForRetry(err); !strings.Contains(got, "PostgreSQL "+code) {
			t.Errorf("formatDBErrorForRetry(%s) = %q", code, got)
		}
	}
	for _, err := range []error{
		&pgconn.PgError{Code: "42501", Message: "permission denied"},
		&pgconn.PgError{Code: "25006", Message: "read only"},
		&pgconn.PgError{Code: "57014", Message: "statement timeout"},
		context.DeadlineExceeded,
		errors.New("dial tcp refused"),
	} {
		if isRetryableDBError(err) {
			t.Errorf("error %v must NOT be retryable", err)
		}
	}
}

func TestFormatTableCellLongDecimalsSafetyNet(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"10292.901818181817", "10292.90"},
		{"-123.456789", "-123.46"},
		{"1.00001", "1.00"},
		{"0.0035", "0.0035"},     // |v| < 1 preserved
		{"-0.0035", "-0.0035"},   // |v| < 1 preserved
		{"1.2.3.4", "1.2.3.4"},   // IP/version preserved
		{"123.45", "123.45"},     // < 4 decimal places preserved
		{"123.456", "123.456"},   // < 4 decimal places preserved
		{"v2.00001", "v2.00001"}, // non-numeric string preserved
	}
	for _, tc := range cases {
		if got := formatTableCell(tc.in); got != tc.want {
			t.Errorf("formatTableCell(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestFeedbackQuestionFollowupAndFallback(t *testing.T) {
	// 1. Follow-up with clean standalone_query -> use standalone_query.
	reqClean := store.Request{
		Question: "Bunun arkasındaki sebep nedir?",
		Artifact: &store.Artifact{
			RewriteContext: &store.RewriteContext{
				IsFollowup:      true,
				StandaloneQuery: "2025 Q1 en yüksek tutarlı 5 satışın kırılımı",
			},
		},
	}
	if q, ok := feedbackQuestion(reqClean); !ok || q != "2025 Q1 en yüksek tutarlı 5 satışın kırılımı" {
		t.Fatalf("clean follow-up: got (%q, %v)", q, ok)
	}

	// 2. Follow-up with rewrite_fallback=true -> skip feedback.
	reqFallback := store.Request{
		Question: "Bunun arkasındaki sebep nedir?",
		Artifact: &store.Artifact{
			RewriteContext: &store.RewriteContext{
				IsFollowup:      true,
				Fallback:        true,
				StandaloneQuery: "Bunun arkasındaki sebep nedir?\nÖnceki soru",
			},
		},
	}
	if q, ok := feedbackQuestion(reqFallback); ok {
		t.Fatalf("fallback follow-up must skip feedback, got (%q, %v)", q, ok)
	}

	// 3. Follow-up with empty standalone_query -> skip feedback.
	reqEmpty := store.Request{
		Question: "Bunu şehre böl",
		Artifact: &store.Artifact{
			RewriteContext: &store.RewriteContext{
				IsFollowup:      true,
				StandaloneQuery: "   ",
			},
		},
	}
	if q, ok := feedbackQuestion(reqEmpty); ok {
		t.Fatalf("empty standalone follow-up must skip feedback, got (%q, %v)", q, ok)
	}

	// 4. Standalone query (no RewriteContext) -> use req.Question.
	reqStandalone := store.Request{Question: "2025 Q1 en yüksek 5 satış"}
	if q, ok := feedbackQuestion(reqStandalone); !ok || q != reqStandalone.Question {
		t.Fatalf("standalone query: got (%q, %v)", q, ok)
	}
}
