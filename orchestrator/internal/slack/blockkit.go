package slack

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
	"unicode/utf8"

	"github.com/slack-go/slack"

	"github.com/ozguragain/yuna/orchestrator/internal/ai"
	"github.com/ozguragain/yuna/orchestrator/internal/dbexec"
	"github.com/ozguragain/yuna/orchestrator/internal/store"
)

const (
	ActionApproveChannel = "yuna_approve_channel"
	ActionApprovePrivate = "yuna_approve_private"
	ActionReject         = "yuna_reject"
	BlockApprovalActions = "yuna_approval_actions"
	BlockResultTable     = "yuna_result_table"

	defaultMaxTableRows = 20
	maxSlackTableRows   = 99   // Slack TableBlock allows max 100 rows including header
	maxTableCols        = 20   // Slack TableBlock allows max 20 columns
	maxTableCellRunes   = 80   // keeps cells readable on desktop and mobile
	maxTableTotalRunes  = 9500 // safe margin below Slack's 10,000 aggregate table char limit
	maxHeaderRunes      = 150  // Slack header block plain_text limit
	maxSectionRunes     = 2900 // safe margin below Slack's 3,000 section.text limit
	maxSQLBodyRunes     = 2000 // keeps SQL readable and reduces Slack "See more" folding
	maxCodeTableRunes   = 2800 // leaves room for code fence + truncation suffix inside 3,000 cap
	maxWarningRunes     = 800
)

type resultCardOptions struct {
	ForceCodeTable bool
	Private        bool
	ChannelNote    string
}

type approvalCardOptions struct {
	Attempt       int
	AutoFixed     bool
	PreviousError string
}

func approvalActionsBlockID(attempt int) string {
	if attempt >= 2 {
		return fmt.Sprintf("%s_attempt_%d", BlockApprovalActions, attempt)
	}
	return BlockApprovalActions
}

// approvalCardBlocks builds the clean corporate ephemeral HITL approval card.
// Button values carry only the store request ID (32-char UUID hex), never SQL.
func approvalCardBlocks(
	question string,
	res ai.Response,
	preview *dbexec.Preview,
	engineReqID, storeID string,
	ttl time.Duration,
) []slack.Block {
	return approvalCardBlocksWithOptions(question, res, preview, engineReqID, storeID, ttl, approvalCardOptions{})
}

func approvalCardBlocksWithOptions(
	question string,
	res ai.Response,
	preview *dbexec.Preview,
	engineReqID, storeID string,
	ttl time.Duration,
	opts approvalCardOptions,
) []slack.Block {
	title := "Sorgu Onayı"
	if opts.Attempt >= 2 {
		title = fmt.Sprintf("Sorgu Onayı (Deneme %d/2)", opts.Attempt)
	}
	blocks := []slack.Block{
		headerBlock(title),
		questionSectionBlock(question, res.Explanation),
	}
	if prev := strings.TrimSpace(opts.PreviousError); prev != "" {
		blocks = append(blocks, contextBlock(truncateRunes("Önceki deneme hatası: "+sanitizeInline(prev), maxWarningRunes)))
	}
	blocks = append(blocks,
		sqlSectionBlock(res.SQL),
		slack.NewDividerBlock(),
	)

	model := res.Model.Name
	if model == "" {
		model = "unknown"
	}
	secs := float64(res.LatencyMS) / 1000.0
	parts := []string{
		model,
		fmt.Sprintf("%.1f s", secs),
	}
	if opts.AutoFixed {
		parts = append(parts, "1 otomatik düzeltme")
	}
	if preview != nil {
		parts = append(parts, fmt.Sprintf("Tahmini ~%d satır (maliyet %.1f)", preview.PlanRows, preview.EstCost))
	}
	if mins := int(ttl / time.Minute); mins > 0 {
		parts = append(parts, fmt.Sprintf("%d dk geçerli", mins))
	}
	parts = append(parts, fmt.Sprintf("`%s`", engineReqID))
	blocks = append(blocks, contextBlock(strings.Join(parts, " · ")))

	if preview != nil && len(preview.Warnings) > 0 {
		warnText := "Uyarı: " + strings.Join(preview.Warnings, " | ")
		blocks = append(blocks, contextBlock(truncateRunes(sanitizeInline(warnText), maxWarningRunes)))
	}

	approveChannelBtn := slack.NewButtonBlockElement(
		ActionApproveChannel,
		storeID,
		slack.NewTextBlockObject(slack.PlainTextType, "Onayla ve Kanala Paylaş", false, false),
	).WithStyle(slack.StylePrimary)

	approvePrivateBtn := slack.NewButtonBlockElement(
		ActionApprovePrivate,
		storeID,
		slack.NewTextBlockObject(slack.PlainTextType, "Sadece Bana Göster", false, false),
	)

	rejectBtn := slack.NewButtonBlockElement(
		ActionReject,
		storeID,
		slack.NewTextBlockObject(slack.PlainTextType, "Reddet", false, false),
	).WithStyle(slack.StyleDanger)

	blocks = append(blocks, slack.NewActionBlock(
		approvalActionsBlockID(opts.Attempt),
		approveChannelBtn,
		approvePrivateBtn,
		rejectBtn,
	))
	return blocks
}

// retryingCardBlocks replaces the ephemeral card in place while ai-engine
// generates a repaired SQL statement after a retryable execution failure.
func retryingCardBlocks(req store.Request, engineReqID string) []slack.Block {
	return statusCardBlocks(
		"Sorgu Düzeltiliyor",
		req,
		fmt.Sprintf("İlk deneme veritabanında hata verdi, düzeltilmiş SQL üretiliyor… · `%s`", engineReqID),
	)
}

// executingCardBlocks replaces the ephemeral approval card immediately after
// store.Claim so buttons disappear while PostgreSQL runs the query.
func executingCardBlocks(req store.Request, engineReqID, actorUserID string) []slack.Block {
	return statusCardBlocks(
		"Sorgu Çalıştırılıyor",
		req,
		fmt.Sprintf("%s onayladı, sorgu çalıştırılıyor… · `%s`", formatActor(actorUserID), engineReqID),
	)
}

// resultCardBlocks renders the answer-first result card:
// header -> question -> result table (or 0-row note) -> truncation/channel notes -> divider -> SQL -> metadata.
func resultCardBlocks(
	req store.Request,
	engineReqID, actorUserID string,
	res dbexec.Result,
	maxRows int,
	opts resultCardOptions,
) []slack.Block {
	limit := clampTableRows(maxRows)
	blocks := []slack.Block{
		headerBlock("Sorgu Sonucu"),
		questionSectionBlock(req.Question, ""),
	}

	if res.RowCount == 0 || len(res.Columns) == 0 {
		blocks = append(blocks, mrkdwnSection("_Sorgu 0 satır döndürdü._"))
	} else {
		shown := min(len(res.Rows), limit)
		visibleRows := res.Rows[:shown]

		if !opts.ForceCodeTable && len(res.Columns) <= maxTableCols {
			if tbl, ok := buildTableBlock(tableBlockID(engineReqID), res.Columns, visibleRows); ok {
				blocks = append(blocks, tbl)
			} else {
				blocks = append(blocks, mrkdwnSection(buildCodeTable(res.Columns, visibleRows)))
			}
		} else {
			blocks = append(blocks, mrkdwnSection(buildCodeTable(res.Columns, visibleRows)))
		}

		if note := truncationNote(res.RowCount, shown, res.Truncated); note != "" {
			blocks = append(blocks, contextBlock(note))
		}
	}

	if note := strings.TrimSpace(opts.ChannelNote); note != "" {
		blocks = append(blocks, contextBlock(truncateRunes(note, maxSectionRunes)))
	}

	blocks = append(blocks, slack.NewDividerBlock())

	if req.Artifact != nil && strings.TrimSpace(req.Artifact.SQL) != "" {
		blocks = append(blocks, sqlSectionBlock(req.Artifact.SQL))
	}

	metaParts := []string{
		fmt.Sprintf("%s sordu ve onayladı", formatActor(actorUserID)),
		fmt.Sprintf("%d satır", res.RowCount),
		fmt.Sprintf("%d ms", res.Duration.Milliseconds()),
		fmt.Sprintf("`%s`", engineReqID),
	}
	if opts.Private {
		metaParts = append(metaParts, "Geçici görünüm (yenilenince kaybolur)")
	}
	blocks = append(blocks, contextBlock(strings.Join(metaParts, " · ")))
	return blocks
}

// rejectedCardBlocks replaces the ephemeral approval card when the requester rejects.
func rejectedCardBlocks(req store.Request, engineReqID, actorUserID string) []slack.Block {
	return statusCardBlocks(
		"Sorgu Reddedildi",
		req,
		fmt.Sprintf("%s reddetti · `%s`", formatActor(actorUserID), engineReqID),
	)
}

// expiredCardBlocks replaces an expired approval card when clicked past its TTL.
func expiredCardBlocks(req store.Request, engineReqID string) []slack.Block {
	return statusCardBlocks(
		"Onay Süresi Doldu",
		req,
		fmt.Sprintf("Onay süresi doldu (15 dk) · `%s`", engineReqID),
	)
}

func statusCardBlocks(title string, req store.Request, statusLine string) []slack.Block {
	blocks := []slack.Block{
		headerBlock(title),
		questionSectionBlock(req.Question, ""),
	}
	if req.Artifact != nil && strings.TrimSpace(req.Artifact.SQL) != "" {
		blocks = append(blocks, sqlSectionBlock(req.Artifact.SQL))
	}
	return append(blocks, slack.NewDividerBlock(), contextBlock(statusLine))
}

// execErrorCardBlocks replaces the ephemeral card when PostgreSQL execution fails.
func execErrorCardBlocks(req store.Request, engineReqID string, err error) []slack.Block {
	blocks := []slack.Block{
		headerBlock("Sorgu Çalıştırılamadı"),
		questionSectionBlock(req.Question, ""),
		mrkdwnSection(truncateMessage(dbErrorMessage(err), maxSectionRunes)),
		slack.NewDividerBlock(),
	}
	if req.Artifact != nil && strings.TrimSpace(req.Artifact.SQL) != "" {
		blocks = append(blocks, sqlSectionBlock(req.Artifact.SQL))
	}
	blocks = append(blocks, contextBlock(fmt.Sprintf("`%s`", engineReqID)))
	return blocks
}

// integrityErrorCardBlocks replaces the card when SQLite artifact hash
// verification fails during store.Claim.
func integrityErrorCardBlocks(req store.Request, engineReqID string) []slack.Block {
	return []slack.Block{
		headerBlock("Güvenlik Doğrulaması Başarısız"),
		questionSectionBlock(req.Question, ""),
		mrkdwnSection("Sorgu bütünlük doğrulaması başarısız oldu; güvenlik nedeniyle çalıştırılmadı."),
		contextBlock(fmt.Sprintf("`%s`", engineReqID)),
	}
}

func headerBlock(title string) *slack.HeaderBlock {
	return slack.NewHeaderBlock(
		slack.NewTextBlockObject(slack.PlainTextType, truncateRunes(title, maxHeaderRunes), false, false),
	)
}

func questionSectionBlock(question, explanation string) *slack.SectionBlock {
	text := fmt.Sprintf("*%s*", formatQuestion(question))
	if exp := formatExplanation(explanation); exp != "" {
		text += "\n_" + exp + "_"
	}
	return mrkdwnSection(truncateRunes(text, maxSectionRunes))
}

func sqlSectionBlock(sqlText string) *slack.SectionBlock {
	clean := strings.TrimSpace(sqlText)
	clean = strings.ReplaceAll(clean, "```", "'''")
	body := truncateCodeBody(clean, maxSQLBodyRunes)
	return mrkdwnSection("```\n" + body + "\n```")
}

func tableBlockID(engineReqID string) string {
	return BlockResultTable + "_" + engineReqID
}

// buildTableBlock builds a Slack TableBlock with column_settings and enforces
// Slack's 10,000 aggregate character limit across all cells (capped at 9,500).
// Returns (nil, false) when the table exceeds the aggregate character budget so
// callers fall back cleanly to the monospace code table.
func buildTableBlock(blockID string, cols []string, rows [][]string) (*slack.TableBlock, bool) {
	tbl := slack.NewTableBlock(blockID)
	totalRunes := 0

	header := make([]slack.TableCell, len(cols))
	for i, col := range cols {
		text := formatTableCell(col)
		totalRunes += utf8.RuneCountInString(text)
		if totalRunes > maxTableTotalRunes {
			return nil, false
		}
		header[i] = slack.NewTableRawTextCell(text)
	}
	tbl.AddRow(header...)

	colNumeric := make([]bool, len(cols))
	colSeenNonNull := make([]bool, len(cols))
	for i := range colNumeric {
		colNumeric[i] = true
	}

	for _, row := range rows {
		cells := make([]slack.TableCell, len(cols))
		for i := range cols {
			val := ""
			if i < len(row) {
				val = row[i]
			}
			text := formatTableCell(val)
			totalRunes += utf8.RuneCountInString(text)
			if totalRunes > maxTableTotalRunes {
				return nil, false
			}
			cells[i] = slack.NewTableRawTextCell(text)

			if text != "—" && text != "NULL" {
				colSeenNonNull[i] = true
				if colNumeric[i] && !isNumericCell(text) {
					colNumeric[i] = false
				}
			}
		}
		tbl.AddRow(cells...)
	}

	settings := make([]slack.ColumnSetting, len(cols))
	for i := range cols {
		if colSeenNonNull[i] && colNumeric[i] {
			settings[i] = slack.ColumnSetting{Align: slack.ColumnAlignmentRight}
		} else {
			settings[i] = slack.ColumnSetting{Align: slack.ColumnAlignmentLeft, IsWrapped: true}
		}
	}
	tbl.WithColumnSettings(settings...)
	return tbl, true
}

func isNumericCell(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return false
	}
	s = strings.TrimSuffix(s, "%")
	_, err := strconv.ParseFloat(s, 64)
	return err == nil
}

func buildCodeTable(cols []string, rows [][]string) string {
	var buf bytes.Buffer
	tw := tabwriter.NewWriter(&buf, 0, 0, 2, ' ', 0)

	cleanCols := make([]string, len(cols))
	for i, col := range cols {
		cleanCols[i] = sanitizeCodeCell(formatTableCell(col))
	}
	fmt.Fprintln(tw, strings.Join(cleanCols, "\t"))

	for _, row := range rows {
		cells := make([]string, len(cols))
		for i := range cols {
			val := ""
			if i < len(row) {
				val = row[i]
			}
			cells[i] = sanitizeCodeCell(formatTableCell(val))
		}
		fmt.Fprintln(tw, strings.Join(cells, "\t"))
	}
	_ = tw.Flush()

	body := strings.TrimRight(buf.String(), "\n")
	body = truncateCodeBody(body, maxCodeTableRunes)
	return "```\n" + body + "\n```"
}

func truncationNote(rowCount, shown int, dbTruncated bool) string {
	switch {
	case dbTruncated && shown < rowCount:
		return fmt.Sprintf("İlk %d satır gösteriliyor (veritabanı %d satır sınırında kısaltıldı).", shown, rowCount)
	case dbTruncated:
		return fmt.Sprintf("Veritabanı %d satır sınırında kısaltıldı.", rowCount)
	case rowCount > shown:
		return fmt.Sprintf("Toplam %d satırdan ilk %d satır gösteriliyor.", rowCount, shown)
	default:
		return ""
	}
}

func mrkdwnSection(text string) *slack.SectionBlock {
	if strings.TrimSpace(text) == "" {
		text = "—"
	}
	return slack.NewSectionBlock(
		slack.NewTextBlockObject(slack.MarkdownType, truncateRunes(text, maxSectionRunes), false, false),
		nil,
		nil,
	)
}

func contextBlock(text string) *slack.ContextBlock {
	if strings.TrimSpace(text) == "" {
		text = "—"
	}
	return slack.NewContextBlock(
		"",
		slack.NewTextBlockObject(slack.MarkdownType, truncateRunes(text, maxSectionRunes), false, false),
	)
}

func clampTableRows(n int) int {
	if n <= 0 {
		return defaultMaxTableRows
	}
	if n > maxSlackTableRows {
		return maxSlackTableRows
	}
	return n
}

func formatActor(userID string) string {
	if id := strings.TrimSpace(userID); id != "" {
		return fmt.Sprintf("<@%s>", id)
	}
	return "Kullanıcı"
}

func formatExplanation(s string) string {
	clean := sanitizeInline(s)
	clean = strings.ReplaceAll(clean, "_", "-")
	return clean
}

func sanitizeInline(s string) string {
	clean := strings.Join(strings.Fields(s), " ")
	clean = strings.ReplaceAll(clean, "```", "'''")
	return clean
}

func formatTableCell(s string) string {
	clean := strings.Join(strings.Fields(s), " ")
	if clean == "" {
		return "—"
	}
	return truncateRunes(clean, maxTableCellRunes)
}

func sanitizeCodeCell(s string) string {
	return strings.ReplaceAll(s, "```", "'''")
}

func truncateRunes(s string, limit int) string {
	if limit <= 0 || utf8.RuneCountInString(s) <= limit {
		return s
	}
	runes := []rune(s)
	if limit == 1 {
		return "…"
	}
	return string(runes[:limit-1]) + "…"
}

func truncateCodeBody(s string, limit int) string {
	total := utf8.RuneCountInString(s)
	if total <= limit {
		return s
	}
	runes := []rune(s)
	dropped := total - limit
	return fmt.Sprintf("%s\n… %d karakter kısaltıldı", string(runes[:limit]), dropped)
}
