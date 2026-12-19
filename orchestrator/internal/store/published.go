package store

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// PublishedReport is the metadata-only record of a channel-published query result
// used to ground follow-up @Yuna mentions in the same thread without storing row data.
type PublishedReport struct {
	ID           int64
	RequestID    string
	ChannelID    string
	RootThreadTS string
	MessageTS    string
	SlackUser    string
	ActorRole    string
	Question     string
	SQL          string
	Explanation  string
	Columns      []string
	Tables       []string
	RowCount     int
	Truncated    bool
	CreatedAt    time.Time
}

// NewPublishedReport describes a newly published channel report.
type NewPublishedReport struct {
	RequestID    string
	ChannelID    string
	RootThreadTS string
	MessageTS    string
	SlackUser    string
	ActorRole    string
	Question     string
	SQL          string
	Explanation  string
	Columns      []string
	Tables       []string
	RowCount     int
	Truncated    bool
}

// SavePublishedReport persists metadata for a report published to a Slack channel
// or thread. Ephemeral ("private") results must never call this method.
func (s *Store) SavePublishedReport(ctx context.Context, in NewPublishedReport, now time.Time) (PublishedReport, error) {
	if strings.TrimSpace(in.RequestID) == "" ||
		strings.TrimSpace(in.ChannelID) == "" ||
		strings.TrimSpace(in.MessageTS) == "" ||
		strings.TrimSpace(in.SlackUser) == "" ||
		strings.TrimSpace(in.Question) == "" ||
		strings.TrimSpace(in.SQL) == "" {
		return PublishedReport{}, fmt.Errorf("%w: request_id, channel_id, message_ts, slack_user, question, and sql are required", ErrInvalidArgument)
	}
	if in.RowCount < 0 {
		return PublishedReport{}, fmt.Errorf("%w: row_count must be non-negative", ErrInvalidArgument)
	}

	rootThreadTS := strings.TrimSpace(in.RootThreadTS)
	if rootThreadTS == "" {
		rootThreadTS = in.MessageTS
	}
	actorRole := strings.TrimSpace(in.ActorRole)
	if actorRole == "" {
		actorRole = DefaultActorRole
	}

	cols := in.Columns
	if cols == nil {
		cols = []string{}
	}
	tables := in.Tables
	if tables == nil {
		tables = []string{}
	}

	colsJSON, err := json.Marshal(cols)
	if err != nil {
		return PublishedReport{}, fmt.Errorf("store: encode published columns: %w", err)
	}
	tablesJSON, err := json.Marshal(tables)
	if err != nil {
		return PublishedReport{}, fmt.Errorf("store: encode published tables: %w", err)
	}

	now = utc(now)
	truncatedInt := 0
	if in.Truncated {
		truncatedInt = 1
	}

	res, err := s.db.ExecContext(ctx, `
		INSERT INTO published_reports (
			request_id, channel_id, root_thread_ts, message_ts, slack_user, actor_role,
			question, sql, explanation, columns_json, tables_json, row_count, truncated, created_at
		)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		in.RequestID, in.ChannelID, rootThreadTS, in.MessageTS, in.SlackUser, actorRole,
		in.Question, in.SQL, in.Explanation, string(colsJSON), string(tablesJSON),
		in.RowCount, truncatedInt, formatTime(now))
	if err != nil {
		return PublishedReport{}, fmt.Errorf("store: save published report: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return PublishedReport{}, fmt.Errorf("store: published report id: %w", err)
	}

	return PublishedReport{
		ID:           id,
		RequestID:    in.RequestID,
		ChannelID:    in.ChannelID,
		RootThreadTS: rootThreadTS,
		MessageTS:    in.MessageTS,
		SlackUser:    in.SlackUser,
		ActorRole:    actorRole,
		Question:     in.Question,
		SQL:          in.SQL,
		Explanation:  in.Explanation,
		Columns:      append([]string(nil), cols...),
		Tables:       append([]string(nil), tables...),
		RowCount:     in.RowCount,
		Truncated:    in.Truncated,
		CreatedAt:    now,
	}, nil
}

// LatestPublishedReportForThread returns the most recently published report in
// the given channel and thread (matching either root_thread_ts or message_ts).
func (s *Store) LatestPublishedReportForThread(ctx context.Context, channelID, rootThreadTS string) (PublishedReport, bool, error) {
	reports, err := s.RecentPublishedReportsForThread(ctx, channelID, rootThreadTS, 1)
	if err != nil {
		return PublishedReport{}, false, err
	}
	if len(reports) == 0 {
		return PublishedReport{}, false, nil
	}
	return reports[len(reports)-1], true, nil
}

// RecentPublishedReportsForThread returns up to limit most recently published
// reports in the given channel and thread (strictly isolated by channel_id and
// root_thread_ts/message_ts), ordered chronologically from oldest to newest.
func (s *Store) RecentPublishedReportsForThread(ctx context.Context, channelID, rootThreadTS string, limit int) ([]PublishedReport, error) {
	if strings.TrimSpace(channelID) == "" || strings.TrimSpace(rootThreadTS) == "" {
		return nil, fmt.Errorf("%w: channel_id and root_thread_ts are required", ErrInvalidArgument)
	}
	if limit <= 0 {
		limit = 3
	}
	if limit > 10 {
		limit = 10
	}

	rows, err := s.db.QueryContext(ctx, `
		SELECT id, request_id, channel_id, root_thread_ts, message_ts, slack_user,
		       actor_role, question, sql, explanation, columns_json, tables_json,
		       row_count, truncated, created_at
		  FROM published_reports
		 WHERE channel_id = ? AND (root_thread_ts = ? OR message_ts = ?)
		 ORDER BY id DESC
		 LIMIT ?`,
		channelID, rootThreadTS, rootThreadTS, limit)
	if err != nil {
		return nil, fmt.Errorf("store: recent published reports: %w", err)
	}
	defer rows.Close()

	var desc []PublishedReport
	for rows.Next() {
		var (
			rep        PublishedReport
			colsJSON   string
			tablesJSON string
			truncated  int
			createdAt  string
		)
		if err := rows.Scan(
			&rep.ID, &rep.RequestID, &rep.ChannelID, &rep.RootThreadTS, &rep.MessageTS,
			&rep.SlackUser, &rep.ActorRole, &rep.Question, &rep.SQL, &rep.Explanation,
			&colsJSON, &tablesJSON, &rep.RowCount, &truncated, &createdAt,
		); err != nil {
			return nil, fmt.Errorf("store: scan published report: %w", err)
		}
		if err := json.Unmarshal([]byte(colsJSON), &rep.Columns); err != nil {
			return nil, fmt.Errorf("store: decode published columns: %w", err)
		}
		if err := json.Unmarshal([]byte(tablesJSON), &rep.Tables); err != nil {
			return nil, fmt.Errorf("store: decode published tables: %w", err)
		}
		rep.Truncated = truncated == 1
		rep.CreatedAt, err = parseTime(createdAt)
		if err != nil {
			return nil, fmt.Errorf("store: parse published created_at: %w", err)
		}
		desc = append(desc, rep)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: recent published reports rows: %w", err)
	}

	// Reverse into chronological order (oldest -> newest) for conversational history.
	for i, j := 0, len(desc)-1; i < j; i, j = i+1, j-1 {
		desc[i], desc[j] = desc[j], desc[i]
	}
	return desc, nil
}
