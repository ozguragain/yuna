package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

type AuditKind string

const (
	AuditKindApproval  AuditKind = "approval"
	AuditKindExecution AuditKind = "execution"
)

type Verdict string

const (
	VerdictApproved Verdict = "approved"
	VerdictRejected Verdict = "rejected"
	VerdictExpired  Verdict = "expired"
)

type AuditEntry struct {
	ID        int64
	RequestID string
	SlackUser string
	Question  string
	Kind      AuditKind
	Tool      string
	ArgsHash  string
	SQL       string
	Attempt   int
	Verdict   Verdict
	Duration  time.Duration
	RowCount  int
	Truncated bool
	Err       string
	CreatedAt time.Time
}

type auditRecord struct {
	Kind      AuditKind
	Verdict   Verdict
	Duration  time.Duration
	RowCount  int
	Truncated bool
	Err       string
	CreatedAt time.Time
}

func executionAudit(e Execution, verdict Verdict, now time.Time) auditRecord {
	return auditRecord{
		Kind:      AuditKindExecution,
		Verdict:   verdict,
		Duration:  e.Duration,
		RowCount:  e.RowCount,
		Truncated: e.Truncated,
		Err:       e.Err,
		CreatedAt: now,
	}
}

func validateExecution(e Execution) error {
	if e.Duration < 0 {
		return fmt.Errorf("%w: negative duration", ErrInvalidExecution)
	}
	if e.RowCount < 0 {
		return fmt.Errorf("%w: negative row count", ErrInvalidExecution)
	}
	return nil
}

func insertAuditTx(ctx context.Context, tx *sql.Tx, req Request, rec auditRecord) error {
	if req.Artifact == nil || req.ArgsHash == "" {
		return fmt.Errorf("%w: request has no artifact", ErrInvalidState)
	}
	if rec.Kind != AuditKindApproval && rec.Kind != AuditKindExecution {
		return fmt.Errorf("%w: unknown audit kind %q", ErrInvalidArgument, rec.Kind)
	}
	switch rec.Verdict {
	case VerdictApproved, VerdictRejected, VerdictExpired:
	default:
		return fmt.Errorf("%w: unknown verdict %q", ErrInvalidArgument, rec.Verdict)
	}

	var (
		duration  any
		rowCount  any
		truncated int
	)
	if rec.Kind == AuditKindExecution {
		duration = int64(rec.Duration / time.Millisecond)
		rowCount = rec.RowCount
		if rec.Truncated {
			truncated = 1
		}
	}

	var sqlText, errText any
	if req.Artifact.SQL != "" {
		sqlText = req.Artifact.SQL
	}
	if rec.Err != "" {
		errText = rec.Err
	}

	_, err := tx.ExecContext(ctx, `
		INSERT INTO audit (
			request_id, slack_user, question, kind, tool, args_hash, sql,
			attempt, verdict, duration_ms, row_count, truncated, error, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		req.ID, req.SlackUser, req.Question, string(rec.Kind), req.Artifact.Tool,
		req.ArgsHash, sqlText, req.Attempt, string(rec.Verdict), duration,
		rowCount, truncated, errText, formatTime(rec.CreatedAt))
	if err != nil {
		return fmt.Errorf("store: insert audit: %w", err)
	}
	return nil
}

func hasExecutionAuditTx(ctx context.Context, tx *sql.Tx, requestID string, attempt int) (bool, error) {
	var found int
	err := tx.QueryRowContext(ctx, `
		SELECT 1 FROM audit
		 WHERE request_id = ? AND attempt = ? AND kind = ?
		 LIMIT 1`,
		requestID, attempt, string(AuditKindExecution)).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("store: find execution audit: %w", err)
	}
	return true, nil
}

func (s *Store) AuditFor(ctx context.Context, requestID string) ([]AuditEntry, error) {
	if strings.TrimSpace(requestID) == "" {
		return nil, fmt.Errorf("%w: request id is required", ErrInvalidArgument)
	}

	rows, err := s.db.QueryContext(ctx, `
		SELECT id, request_id, slack_user, question, kind, tool, args_hash, sql,
		       attempt, verdict, duration_ms, row_count, truncated, error, created_at
		  FROM audit
		 WHERE request_id = ?
		 ORDER BY id`, requestID)
	if err != nil {
		return nil, fmt.Errorf("store: list audit: %w", err)
	}
	defer rows.Close()

	entries := make([]AuditEntry, 0)
	for rows.Next() {
		var (
			e          AuditEntry
			kind       string
			verdict    string
			sqlText    sql.NullString
			argsHash   string
			durationMS sql.NullInt64
			rowCount   sql.NullInt64
			errText    sql.NullString
			createdAt  string
		)
		if err := rows.Scan(
			&e.ID, &e.RequestID, &e.SlackUser, &e.Question, &kind, &e.Tool,
			&argsHash, &sqlText, &e.Attempt, &verdict, &durationMS,
			&rowCount, &e.Truncated, &errText, &createdAt,
		); err != nil {
			return nil, fmt.Errorf("store: scan audit: %w", err)
		}
		e.Kind = AuditKind(kind)
		e.Verdict = Verdict(verdict)
		e.ArgsHash = argsHash
		if sqlText.Valid {
			e.SQL = sqlText.String
		}
		if durationMS.Valid {
			e.Duration = time.Duration(durationMS.Int64) * time.Millisecond
		}
		if rowCount.Valid {
			e.RowCount = int(rowCount.Int64)
		}
		if errText.Valid {
			e.Err = errText.String
		}
		e.CreatedAt, err = parseTime(createdAt)
		if err != nil {
			return nil, fmt.Errorf("store: parse audit created_at: %w", err)
		}
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list audit: %w", err)
	}
	return entries, nil
}
