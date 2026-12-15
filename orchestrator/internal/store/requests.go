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

type NewRequest struct {
	SlackUser      string
	Question       string
	ChannelID      string
	ThreadTS       string
	SourceSurface  string
	ActorRole      string
	PIIMaskedCount int
}

func (s *Store) Create(ctx context.Context, in NewRequest, now time.Time) (Request, error) {
	if strings.TrimSpace(in.SlackUser) == "" || strings.TrimSpace(in.Question) == "" {
		return Request{}, fmt.Errorf("%w: slack user and question are required", ErrInvalidArgument)
	}
	sourceSurface := strings.TrimSpace(in.SourceSurface)
	if sourceSurface == "" {
		sourceSurface = SourceSurfaceSlashQuery
	}
	if sourceSurface != SourceSurfaceSlashQuery && sourceSurface != SourceSurfaceMention {
		return Request{}, fmt.Errorf("%w: invalid source surface %q", ErrInvalidArgument, sourceSurface)
	}
	actorRole := strings.TrimSpace(in.ActorRole)
	if actorRole == "" {
		actorRole = DefaultActorRole
	}
	if in.PIIMaskedCount < 0 {
		return Request{}, fmt.Errorf("%w: pii masked count must be non-negative", ErrInvalidArgument)
	}

	id, err := newID()
	if err != nil {
		return Request{}, err
	}
	now = utc(now)
	req := Request{
		ID:             id,
		SlackUser:      in.SlackUser,
		Question:       in.Question,
		Status:         StatusGenerating,
		ChannelID:      in.ChannelID,
		ThreadTS:       in.ThreadTS,
		SourceSurface:  sourceSurface,
		ActorRole:      actorRole,
		PIIMaskedCount: in.PIIMaskedCount,
		CreatedAt:      now,
	}

	_, err = s.db.ExecContext(ctx, `
		INSERT INTO requests (
			id, slack_user, question, status, tool, attempt,
			channel_id, thread_ts, source_surface, actor_role, pii_masked_count,
			created_at
		)
		VALUES (?, ?, ?, ?, ?, 0, ?, ?, ?, ?, ?, ?)`,
		req.ID, req.SlackUser, req.Question, string(req.Status), defaultTool,
		req.ChannelID, req.ThreadTS, req.SourceSurface, req.ActorRole, req.PIIMaskedCount,
		formatTime(now))
	if err != nil {
		return Request{}, fmt.Errorf("store: create request: %w", err)
	}
	return req, nil
}

func (s *Store) SetPending(ctx context.Context, id string, a Artifact, expiresAt, now time.Time) error {
	if err := validateArtifact(a); err != nil {
		return err
	}
	now, expiresAt = utc(now), utc(expiresAt)
	if !expiresAt.After(now) {
		return fmt.Errorf("%w: expiry must be after now", ErrInvalidArgument)
	}

	artifactJSON, err := json.Marshal(a)
	if err != nil {
		return fmt.Errorf("store: encode artifact: %w", err)
	}

	res, err := s.db.ExecContext(ctx, `
		UPDATE requests
		   SET status = ?, artifact_json = ?, tool = ?, args_hash = ?, expires_at = ?
		 WHERE id = ? AND status = ?`,
		string(StatusPendingApproval), string(artifactJSON), a.Tool, a.Hash(),
		formatTime(expiresAt), id, string(StatusGenerating))
	if err != nil {
		return fmt.Errorf("store: set pending: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: set pending rows: %w", err)
	}
	if n == 1 {
		return nil
	}

	req, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	return stateError(req.Status)
}

func (s *Store) Claim(ctx context.Context, id string, now time.Time) (Request, error) {
	now = utc(now)
	var claimed Request

	err := s.withTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE requests
			   SET status = ?, attempt = attempt + 1
			 WHERE id = ? AND status = ? AND expires_at > ?`,
			string(StatusExecuting), id, string(StatusPendingApproval), formatTime(now))
		if err != nil {
			return fmt.Errorf("store: claim: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("store: claim rows: %w", err)
		}

		if n == 1 {
			req, err := loadRequestTx(ctx, tx, id)
			if err != nil {
				return err
			}
			if req.Artifact == nil || req.ArgsHash == "" || req.ArgsHash != req.Artifact.Hash() {
				rec := auditRecord{
					Kind:      AuditKindExecution,
					Verdict:   VerdictApproved,
					Err:       "artifact hash mismatch",
					CreatedAt: now,
				}
				if err := failExecutingTx(ctx, tx, req, now, rec); err != nil {
					return err
				}
				return commitWith(ErrArtifactMismatch)
			}
			claimed = req
			return nil
		}

		req, err := loadRequestTx(ctx, tx, id)
		if err != nil {
			return err
		}
		if req.Status == StatusPendingApproval && req.ExpiresAt != nil && !req.ExpiresAt.After(now) {
			ok, err := expireTx(ctx, tx, id, now)
			if err != nil {
				return err
			}
			if ok {
				return commitWith(ErrExpired)
			}
			req, err = loadRequestTx(ctx, tx, id)
			if err != nil {
				return err
			}
		}
		return stateError(req.Status)
	})
	if err != nil {
		return Request{}, err
	}
	return claimed, nil
}

func (s *Store) Reject(ctx context.Context, id string, now time.Time) error {
	now = utc(now)
	return s.withTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE requests
			   SET status = ?, decided_at = ?
			 WHERE id = ? AND status = ? AND expires_at > ?`,
			string(StatusRejected), formatTime(now), id,
			string(StatusPendingApproval), formatTime(now))
		if err != nil {
			return fmt.Errorf("store: reject: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("store: reject rows: %w", err)
		}

		if n == 1 {
			req, err := loadRequestTx(ctx, tx, id)
			if err != nil {
				return err
			}
			return insertAuditTx(ctx, tx, req, auditRecord{
				Kind:      AuditKindApproval,
				Verdict:   VerdictRejected,
				CreatedAt: now,
			})
		}

		req, err := loadRequestTx(ctx, tx, id)
		if err != nil {
			return err
		}
		if req.Status == StatusPendingApproval && req.ExpiresAt != nil && !req.ExpiresAt.After(now) {
			ok, err := expireTx(ctx, tx, id, now)
			if err != nil {
				return err
			}
			if ok {
				return commitWith(ErrExpired)
			}
			req, err = loadRequestTx(ctx, tx, id)
			if err != nil {
				return err
			}
		}
		return stateError(req.Status)
	})
}

func (s *Store) Complete(ctx context.Context, id string, e Execution, now time.Time) error {
	if e.Err != "" {
		return fmt.Errorf("%w: use RecordFailure or FailExecution", ErrInvalidExecution)
	}
	if err := validateExecution(e); err != nil {
		return err
	}
	now = utc(now)
	return s.withTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE requests
			   SET status = ?, decided_at = ?
			 WHERE id = ? AND status = ?`,
			string(StatusDone), formatTime(now), id, string(StatusExecuting))
		if err != nil {
			return fmt.Errorf("store: complete: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("store: complete rows: %w", err)
		}
		if n != 1 {
			req, err := loadRequestTx(ctx, tx, id)
			if err != nil {
				return err
			}
			return stateError(req.Status)
		}

		req, err := loadRequestTx(ctx, tx, id)
		if err != nil {
			return err
		}
		recorded, err := hasExecutionAuditTx(ctx, tx, req.ID, req.Attempt)
		if err != nil {
			return err
		}
		if recorded {
			return fmt.Errorf("%w: execution already recorded", ErrInvalidState)
		}
		return insertAuditTx(ctx, tx, req, executionAudit(e, VerdictApproved, now))
	})
}

func (s *Store) RecordFailure(ctx context.Context, id string, e Execution, now time.Time) error {
	if err := validateExecution(e); err != nil {
		return err
	}
	now = utc(now)
	return s.withTx(ctx, func(tx *sql.Tx) error {
		req, err := loadRequestTx(ctx, tx, id)
		if err != nil {
			return err
		}
		if req.Status != StatusExecuting {
			return stateError(req.Status)
		}
		exists, err := hasExecutionAuditTx(ctx, tx, req.ID, req.Attempt)
		if err != nil {
			return err
		}
		if exists {
			return nil
		}
		return insertAuditTx(ctx, tx, req, executionAudit(e, VerdictApproved, now))
	})
}

func (s *Store) Retry(ctx context.Context, id string, a Artifact, expiresAt, now time.Time) error {
	if err := validateArtifact(a); err != nil {
		return err
	}
	now, expiresAt = utc(now), utc(expiresAt)
	if !expiresAt.After(now) {
		return fmt.Errorf("%w: expiry must be after now", ErrInvalidArgument)
	}

	artifactJSON, err := json.Marshal(a)
	if err != nil {
		return fmt.Errorf("store: encode artifact: %w", err)
	}

	return s.withTx(ctx, func(tx *sql.Tx) error {
		req, err := loadRequestTx(ctx, tx, id)
		if err != nil {
			return err
		}
		if req.Status != StatusExecuting {
			return stateError(req.Status)
		}
		if req.Attempt >= maxAttempts {
			return fmt.Errorf("%w: attempt %d", ErrRetryExhausted, req.Attempt)
		}
		recorded, err := hasExecutionAuditTx(ctx, tx, req.ID, req.Attempt)
		if err != nil {
			return err
		}
		if !recorded {
			return fmt.Errorf("%w: attempt %d", ErrFailureNotRecorded, req.Attempt)
		}

		res, err := tx.ExecContext(ctx, `
			UPDATE requests
			   SET status = ?, artifact_json = ?, tool = ?, args_hash = ?,
			       expires_at = ?, decided_at = NULL
			 WHERE id = ? AND status = ? AND attempt < ?`,
			string(StatusPendingApproval), string(artifactJSON), a.Tool, a.Hash(),
			formatTime(expiresAt), id, string(StatusExecuting), maxAttempts)
		if err != nil {
			return fmt.Errorf("store: retry: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("store: retry rows: %w", err)
		}
		if n != 1 {
			return fmt.Errorf("%w: request changed during retry", ErrInvalidState)
		}
		return nil
	})
}

func (s *Store) FailExecution(ctx context.Context, id string, e Execution, now time.Time) error {
	if err := validateExecution(e); err != nil {
		return err
	}
	now = utc(now)
	return s.withTx(ctx, func(tx *sql.Tx) error {
		req, err := loadRequestTx(ctx, tx, id)
		if err != nil {
			return err
		}
		if req.Status != StatusExecuting {
			return stateError(req.Status)
		}
		return failExecutingTx(ctx, tx, req, now, executionAudit(e, VerdictApproved, now))
	})
}

func (s *Store) FailGeneration(ctx context.Context, id string, now time.Time) error {
	now = utc(now)
	res, err := s.db.ExecContext(ctx, `
		UPDATE requests
		   SET status = ?, decided_at = ?
		 WHERE id = ? AND status = ?`,
		string(StatusFailed), formatTime(now), id, string(StatusGenerating))
	if err != nil {
		return fmt.Errorf("store: fail generation: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: fail generation rows: %w", err)
	}
	if n == 1 {
		return nil
	}

	req, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	return stateError(req.Status)
}

// FailDelivery marks a PENDING_APPROVAL request as FAILED when the approval
// message could not be delivered to the channel (e.g. not_in_channel).
func (s *Store) FailDelivery(ctx context.Context, id string, now time.Time) error {
	now = utc(now)
	res, err := s.db.ExecContext(ctx, `
		UPDATE requests
		   SET status = ?, decided_at = ?
		 WHERE id = ? AND status = ?`,
		string(StatusFailed), formatTime(now), id, string(StatusPendingApproval))
	if err != nil {
		return fmt.Errorf("store: fail delivery: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: fail delivery rows: %w", err)
	}
	if n == 1 {
		return nil
	}

	req, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	return stateError(req.Status)
}

func (s *Store) SweepExpired(ctx context.Context, now time.Time) (int, error) {
	now = utc(now)
	count := 0
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		ids, err := pendingExpiredIDsTx(ctx, tx, now)
		if err != nil {
			return err
		}
		for _, id := range ids {
			ok, err := expireTx(ctx, tx, id, now)
			if err != nil {
				return err
			}
			if ok {
				count++
			}
		}
		return nil
	})
	return count, err
}

func (s *Store) Recover(ctx context.Context, now time.Time) (int, error) {
	now = utc(now)
	count := 0
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE requests
			   SET status = ?, decided_at = ?
			 WHERE status = ?`,
			string(StatusFailed), formatTime(now), string(StatusGenerating))
		if err != nil {
			return fmt.Errorf("store: recover generating: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("store: recover generating rows: %w", err)
		}
		count += int(n)

		ids, err := executingIDsTx(ctx, tx)
		if err != nil {
			return err
		}
		for _, id := range ids {
			req, err := loadRequestTx(ctx, tx, id)
			if err != nil {
				return err
			}
			if req.Status != StatusExecuting {
				continue
			}
			rec := auditRecord{
				Kind:      AuditKindExecution,
				Verdict:   VerdictApproved,
				Err:       recoveryError,
				CreatedAt: now,
			}
			if err := failExecutingTx(ctx, tx, req, now, rec); err != nil {
				return err
			}
			count++
		}
		return nil
	})
	return count, err
}

func (s *Store) Get(ctx context.Context, id string) (Request, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+requestColumns+` FROM requests WHERE id = ?`, id)
	req, err := scanRequest(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Request{}, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	if err != nil {
		return Request{}, fmt.Errorf("store: get request %s: %w", id, err)
	}
	return req, nil
}

const requestColumns = `id, slack_user, question, status, artifact_json, args_hash, attempt, channel_id, thread_ts, source_surface, actor_role, pii_masked_count, created_at, expires_at, decided_at`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanRequest(row rowScanner) (Request, error) {
	var (
		req          Request
		status       string
		artifactJSON sql.NullString
		argsHash     sql.NullString
		createdAt    string
		expiresAt    sql.NullString
		decidedAt    sql.NullString
	)

	if err := row.Scan(
		&req.ID, &req.SlackUser, &req.Question, &status, &artifactJSON,
		&argsHash, &req.Attempt,
		&req.ChannelID, &req.ThreadTS, &req.SourceSurface, &req.ActorRole, &req.PIIMaskedCount,
		&createdAt, &expiresAt, &decidedAt,
	); err != nil {
		return Request{}, err
	}

	req.Status = Status(status)
	if !validStatus(req.Status) {
		return Request{}, fmt.Errorf("store: unknown request status %q", status)
	}
	if artifactJSON.Valid && artifactJSON.String != "null" {
		var a Artifact
		if err := json.Unmarshal([]byte(artifactJSON.String), &a); err != nil {
			return Request{}, fmt.Errorf("store: decode artifact: %w", err)
		}
		req.Artifact = &a
	}
	if argsHash.Valid {
		req.ArgsHash = argsHash.String
	}

	var err error
	req.CreatedAt, err = parseTime(createdAt)
	if err != nil {
		return Request{}, fmt.Errorf("store: parse created_at: %w", err)
	}
	if expiresAt.Valid {
		t, err := parseTime(expiresAt.String)
		if err != nil {
			return Request{}, fmt.Errorf("store: parse expires_at: %w", err)
		}
		req.ExpiresAt = &t
	}
	if decidedAt.Valid {
		t, err := parseTime(decidedAt.String)
		if err != nil {
			return Request{}, fmt.Errorf("store: parse decided_at: %w", err)
		}
		req.DecidedAt = &t
	}
	return req, nil
}

func loadRequestTx(ctx context.Context, tx *sql.Tx, id string) (Request, error) {
	row := tx.QueryRowContext(ctx, `SELECT `+requestColumns+` FROM requests WHERE id = ?`, id)
	req, err := scanRequest(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Request{}, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	if err != nil {
		return Request{}, fmt.Errorf("store: load request %s: %w", id, err)
	}
	return req, nil
}

func expireTx(ctx context.Context, tx *sql.Tx, id string, now time.Time) (bool, error) {
	res, err := tx.ExecContext(ctx, `
		UPDATE requests
		   SET status = ?, decided_at = ?
		 WHERE id = ? AND status = ? AND expires_at <= ?`,
		string(StatusExpired), formatTime(now), id,
		string(StatusPendingApproval), formatTime(now))
	if err != nil {
		return false, fmt.Errorf("store: expire: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("store: expire rows: %w", err)
	}
	if n == 0 {
		return false, nil
	}

	req, err := loadRequestTx(ctx, tx, id)
	if err != nil {
		return false, err
	}
	if err := insertAuditTx(ctx, tx, req, auditRecord{
		Kind:      AuditKindApproval,
		Verdict:   VerdictExpired,
		CreatedAt: now,
	}); err != nil {
		return false, err
	}
	return true, nil
}

func failExecutingTx(ctx context.Context, tx *sql.Tx, req Request, now time.Time, rec auditRecord) error {
	res, err := tx.ExecContext(ctx, `
		UPDATE requests
		   SET status = ?, decided_at = ?
		 WHERE id = ? AND status = ?`,
		string(StatusFailed), formatTime(now), req.ID, string(StatusExecuting))
	if err != nil {
		return fmt.Errorf("store: fail request: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: fail request rows: %w", err)
	}
	if n != 1 {
		return fmt.Errorf("%w: request is no longer executing", ErrInvalidState)
	}

	if req.Artifact == nil || req.ArgsHash == "" {
		return nil
	}
	exists, err := hasExecutionAuditTx(ctx, tx, req.ID, req.Attempt)
	if err != nil {
		return err
	}
	if exists {
		return nil
	}
	return insertAuditTx(ctx, tx, req, rec)
}

func pendingExpiredIDsTx(ctx context.Context, tx *sql.Tx, now time.Time) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT id FROM requests
		 WHERE status = ? AND expires_at <= ?
		 ORDER BY id`,
		string(StatusPendingApproval), formatTime(now))
	if err != nil {
		return nil, fmt.Errorf("store: list expired: %w", err)
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("store: scan expired: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list expired: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: close expired: %w", err)
	}
	return ids, nil
}

func executingIDsTx(ctx context.Context, tx *sql.Tx) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT id FROM requests
		 WHERE status = ?
		 ORDER BY id`,
		string(StatusExecuting))
	if err != nil {
		return nil, fmt.Errorf("store: list executing: %w", err)
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("store: scan executing: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list executing: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: close executing: %w", err)
	}
	return ids, nil
}
