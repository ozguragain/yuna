package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

const (
	// DefaultPageLimit is the default page size for admin list endpoints.
	DefaultPageLimit = 50
	// MaxPageLimit is the hard upper bound for admin list pagination.
	MaxPageLimit = 100
)

// ClampPageLimit enforces the hard pagination bounds (default 50, max 100).
func ClampPageLimit(limit int) int {
	if limit <= 0 {
		return DefaultPageLimit
	}
	if limit > MaxPageLimit {
		return MaxPageLimit
	}
	return limit
}

// AdminSummary holds read-only aggregate operational metrics from SQLite.
// Row data never enters SQLite; this struct contains counts and latencies only.
type AdminSummary struct {
	SchemaVersion         int            `json:"schema_version"`
	TotalRequests         int            `json:"total_requests"`
	RequestsByStatus      map[string]int `json:"requests_by_status"`
	TotalAuditEntries     int            `json:"total_audit_entries"`
	AuditByVerdict        map[string]int `json:"audit_by_verdict"`
	TotalPublishedReports int            `json:"total_published_reports"`
	TotalPIIMasked        int            `json:"total_pii_masked"`
	RequestsWithPII       int            `json:"requests_with_pii"`
	ExecutionErrorCount   int            `json:"execution_error_count"`
	AvgExecutionMS        float64        `json:"avg_execution_ms"`
}

// AuditFilter controls read-only filtering and pagination over the append-only audit log.
type AuditFilter struct {
	Limit      int
	Offset     int
	Verdict    string
	Kind       string
	SlackUser  string
	RequestID  string
	OnlyErrors bool
	OnlyPII    bool
}

// AuditView is a read-only audit entry enriched with request governance metadata.
type AuditView struct {
	ID             int64     `json:"id"`
	RequestID      string    `json:"request_id"`
	SlackUser      string    `json:"slack_user"`
	ActorRole      string    `json:"actor_role"`
	SourceSurface  string    `json:"source_surface"`
	ChannelID      string    `json:"channel_id,omitempty"`
	RequestStatus  string    `json:"request_status,omitempty"`
	PIIMaskedCount int       `json:"pii_masked_count"`
	Question       string    `json:"question"`
	Kind           AuditKind `json:"kind"`
	Tool           string    `json:"tool"`
	ArgsHash       string    `json:"args_hash"`
	SQL            string    `json:"sql,omitempty"`
	Attempt        int       `json:"attempt"`
	Verdict        Verdict   `json:"verdict"`
	DurationMS     *int64    `json:"duration_ms,omitempty"`
	RowCount       *int      `json:"row_count,omitempty"`
	Truncated      bool      `json:"truncated"`
	Err            string    `json:"error,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
}

// SummaryStats returns read-only aggregate KPIs across requests, audit, and published_reports.
func (s *Store) SummaryStats(ctx context.Context) (AdminSummary, error) {
	out := AdminSummary{
		RequestsByStatus: map[string]int{},
		AuditByVerdict:   map[string]int{},
	}

	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&out.SchemaVersion); err != nil {
		return AdminSummary{}, fmt.Errorf("store: summary schema version: %w", err)
	}

	rows, err := s.db.QueryContext(ctx, `
		SELECT status, COUNT(*)
		  FROM requests
		 GROUP BY status`)
	if err != nil {
		return AdminSummary{}, fmt.Errorf("store: summary requests by status: %w", err)
	}
	for rows.Next() {
		var (
			status string
			n      int
		)
		if err := rows.Scan(&status, &n); err != nil {
			_ = rows.Close()
			return AdminSummary{}, fmt.Errorf("store: scan request status count: %w", err)
		}
		out.RequestsByStatus[status] = n
		out.TotalRequests += n
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return AdminSummary{}, fmt.Errorf("store: iterate request status counts: %w", err)
	}
	_ = rows.Close()

	if err := s.db.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(pii_masked_count), 0),
		       COALESCE(SUM(CASE WHEN pii_masked_count > 0 THEN 1 ELSE 0 END), 0)
		  FROM requests`).Scan(&out.TotalPIIMasked, &out.RequestsWithPII); err != nil {
		return AdminSummary{}, fmt.Errorf("store: summary pii counts: %w", err)
	}

	auditRows, err := s.db.QueryContext(ctx, `
		SELECT verdict, COUNT(*)
		  FROM audit
		 GROUP BY verdict`)
	if err != nil {
		return AdminSummary{}, fmt.Errorf("store: summary audit by verdict: %w", err)
	}
	for auditRows.Next() {
		var (
			verdict string
			n       int
		)
		if err := auditRows.Scan(&verdict, &n); err != nil {
			_ = auditRows.Close()
			return AdminSummary{}, fmt.Errorf("store: scan audit verdict count: %w", err)
		}
		out.AuditByVerdict[verdict] = n
		out.TotalAuditEntries += n
	}
	if err := auditRows.Err(); err != nil {
		_ = auditRows.Close()
		return AdminSummary{}, fmt.Errorf("store: iterate audit verdict counts: %w", err)
	}
	_ = auditRows.Close()

	var avgMS sql.NullFloat64
	if err := s.db.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(CASE WHEN error IS NOT NULL AND error <> '' THEN 1 ELSE 0 END), 0),
		       AVG(duration_ms)
		  FROM audit
		 WHERE kind = ?`, string(AuditKindExecution)).Scan(&out.ExecutionErrorCount, &avgMS); err != nil {
		return AdminSummary{}, fmt.Errorf("store: summary execution stats: %w", err)
	}
	if avgMS.Valid {
		out.AvgExecutionMS = avgMS.Float64
	}

	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM published_reports`).Scan(&out.TotalPublishedReports); err != nil {
		return AdminSummary{}, fmt.Errorf("store: summary published reports: %w", err)
	}

	return out, nil
}

// ListAudit returns read-only, newest-first audit rows enriched with request metadata
// and the total matching row count. Page size is hard-clamped to [1..MaxPageLimit].
func (s *Store) ListAudit(ctx context.Context, f AuditFilter) ([]AuditView, int, error) {
	limit := ClampPageLimit(f.Limit)
	offset := f.Offset
	if offset < 0 {
		offset = 0
	}

	var (
		where []string
		args  []any
	)

	if v := strings.TrimSpace(f.Verdict); v != "" {
		switch Verdict(v) {
		case VerdictApproved, VerdictRejected, VerdictExpired:
			where = append(where, "a.verdict = ?")
			args = append(args, v)
		default:
			return nil, 0, fmt.Errorf("%w: invalid verdict %q", ErrInvalidArgument, v)
		}
	}
	if k := strings.TrimSpace(f.Kind); k != "" {
		switch AuditKind(k) {
		case AuditKindApproval, AuditKindExecution:
			where = append(where, "a.kind = ?")
			args = append(args, k)
		default:
			return nil, 0, fmt.Errorf("%w: invalid audit kind %q", ErrInvalidArgument, k)
		}
	}
	if u := strings.TrimSpace(f.SlackUser); u != "" {
		where = append(where, "a.slack_user = ?")
		args = append(args, u)
	}
	if reqID := strings.TrimSpace(f.RequestID); reqID != "" {
		where = append(where, "a.request_id = ?")
		args = append(args, reqID)
	}
	if f.OnlyErrors {
		where = append(where, "a.error IS NOT NULL AND a.error <> ''")
	}
	if f.OnlyPII {
		where = append(where, "COALESCE(r.pii_masked_count, 0) > 0")
	}

	whereClause := ""
	if len(where) > 0 {
		whereClause = " WHERE " + strings.Join(where, " AND ")
	}

	var total int
	countSQL := `SELECT COUNT(*) FROM audit a LEFT JOIN requests r ON r.id = a.request_id` + whereClause
	if err := s.db.QueryRowContext(ctx, countSQL, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("store: count audit: %w", err)
	}

	querySQL := `
		SELECT a.id, a.request_id, a.slack_user,
		       COALESCE(r.actor_role, 'member'),
		       COALESCE(r.source_surface, 'slash_query'),
		       COALESCE(r.channel_id, ''),
		       COALESCE(r.status, ''),
		       COALESCE(r.pii_masked_count, 0),
		       a.question, a.kind, a.tool, a.args_hash, a.sql,
		       a.attempt, a.verdict, a.duration_ms, a.row_count, a.truncated,
		       a.error, a.created_at
		  FROM audit a
		  LEFT JOIN requests r ON r.id = a.request_id` +
		whereClause + `
		 ORDER BY a.id DESC
		 LIMIT ? OFFSET ?`

	queryArgs := append(append([]any(nil), args...), limit, offset)
	rows, err := s.db.QueryContext(ctx, querySQL, queryArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("store: list audit views: %w", err)
	}
	defer rows.Close()

	items := make([]AuditView, 0)
	for rows.Next() {
		var (
			v          AuditView
			kind       string
			verdict    string
			sqlText    sql.NullString
			durationMS sql.NullInt64
			rowCount   sql.NullInt64
			truncated  int
			errText    sql.NullString
			createdAt  string
		)
		if err := rows.Scan(
			&v.ID, &v.RequestID, &v.SlackUser,
			&v.ActorRole, &v.SourceSurface, &v.ChannelID, &v.RequestStatus, &v.PIIMaskedCount,
			&v.Question, &kind, &v.Tool, &v.ArgsHash, &sqlText,
			&v.Attempt, &verdict, &durationMS, &rowCount, &truncated,
			&errText, &createdAt,
		); err != nil {
			return nil, 0, fmt.Errorf("store: scan audit view: %w", err)
		}
		v.Kind = AuditKind(kind)
		v.Verdict = Verdict(verdict)
		if sqlText.Valid {
			v.SQL = sqlText.String
		}
		if durationMS.Valid {
			ms := durationMS.Int64
			v.DurationMS = &ms
		}
		if rowCount.Valid {
			rc := int(rowCount.Int64)
			v.RowCount = &rc
		}
		v.Truncated = truncated == 1
		if errText.Valid {
			v.Err = errText.String
		}
		v.CreatedAt, err = parseTime(createdAt)
		if err != nil {
			return nil, 0, fmt.Errorf("store: parse audit view created_at: %w", err)
		}
		items = append(items, v)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("store: iterate audit views: %w", err)
	}
	return items, total, nil
}

// ListPublishedReports returns read-only, newest-first published report metadata
// and the total row count. Page size is hard-clamped to [1..MaxPageLimit].
func (s *Store) ListPublishedReports(ctx context.Context, limit, offset int) ([]PublishedReport, int, error) {
	limit = ClampPageLimit(limit)
	if offset < 0 {
		offset = 0
	}

	var total int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM published_reports`).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("store: count published reports: %w", err)
	}

	rows, err := s.db.QueryContext(ctx, `
		SELECT id, request_id, channel_id, root_thread_ts, message_ts, slack_user,
		       actor_role, question, sql, explanation, columns_json, tables_json,
		       row_count, truncated, created_at
		  FROM published_reports
		 ORDER BY id DESC
		 LIMIT ? OFFSET ?`, limit, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("store: list published reports: %w", err)
	}
	defer rows.Close()

	items := make([]PublishedReport, 0)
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
			return nil, 0, fmt.Errorf("store: scan published report: %w", err)
		}
		if err := json.Unmarshal([]byte(colsJSON), &rep.Columns); err != nil {
			return nil, 0, fmt.Errorf("store: decode published columns: %w", err)
		}
		if err := json.Unmarshal([]byte(tablesJSON), &rep.Tables); err != nil {
			return nil, 0, fmt.Errorf("store: decode published tables: %w", err)
		}
		rep.Truncated = truncated == 1
		rep.CreatedAt, err = parseTime(createdAt)
		if err != nil {
			return nil, 0, fmt.Errorf("store: parse published created_at: %w", err)
		}
		items = append(items, rep)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("store: iterate published reports: %w", err)
	}
	return items, total, nil
}
