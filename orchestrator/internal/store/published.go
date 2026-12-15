package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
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
	if strings.TrimSpace(channelID) == "" || strings.TrimSpace(rootThreadTS) == "" {
		return PublishedReport{}, false, fmt.Errorf("%w: channel_id and root_thread_ts are required", ErrInvalidArgument)
	}

	row := s.db.QueryRowContext(ctx, `
		SELECT id, request_id, channel_id, root_thread_ts, message_ts, slack_user,
		       actor_role, question, sql, explanation, columns_json, tables_json,
		       row_count, truncated, created_at
		  FROM published_reports
		 WHERE channel_id = ? AND (root_thread_ts = ? OR message_ts = ?)
		 ORDER BY id DESC
		 LIMIT 1`,
		channelID, rootThreadTS, rootThreadTS)

	var (
		rep        PublishedReport
		colsJSON   string
		tablesJSON string
		truncated  int
		createdAt  string
	)
	if err := row.Scan(
		&rep.ID, &rep.RequestID, &rep.ChannelID, &rep.RootThreadTS, &rep.MessageTS,
		&rep.SlackUser, &rep.ActorRole, &rep.Question, &rep.SQL, &rep.Explanation,
		&colsJSON, &tablesJSON, &rep.RowCount, &truncated, &createdAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return PublishedReport{}, false, nil
		}
		return PublishedReport{}, false, fmt.Errorf("store: latest published report: %w", err)
	}

	if err := json.Unmarshal([]byte(colsJSON), &rep.Columns); err != nil {
		return PublishedReport{}, false, fmt.Errorf("store: decode published columns: %w", err)
	}
	if err := json.Unmarshal([]byte(tablesJSON), &rep.Tables); err != nil {
		return PublishedReport{}, false, fmt.Errorf("store: decode published tables: %w", err)
	}
	rep.Truncated = truncated == 1

	var err error
	rep.CreatedAt, err = parseTime(createdAt)
	if err != nil {
		return PublishedReport{}, false, fmt.Errorf("store: parse published created_at: %w", err)
	}
	return rep, true, nil
}
