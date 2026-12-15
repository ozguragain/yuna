package store

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// MarkSeen records a Slack envelope once and reports whether it was unseen.
// It runs as a single statement without an explicit transaction to keep the
// SQLite write lock short on the ack path.
func (s *Store) MarkSeen(ctx context.Context, envelopeID, source string, now time.Time) (bool, error) {
	if strings.TrimSpace(envelopeID) == "" {
		return false, fmt.Errorf("%w: envelope id is required", ErrInvalidArgument)
	}
	if source != "slash" && source != "interactive" && source != "events_api" {
		return false, fmt.Errorf("%w: invalid envelope source %q", ErrInvalidArgument, source)
	}

	res, err := s.db.ExecContext(ctx, `
		INSERT INTO envelopes (envelope_id, source, received_at)
		VALUES (?, ?, ?)
		ON CONFLICT (envelope_id) DO NOTHING`,
		envelopeID, source, formatTime(now))
	if err != nil {
		return false, fmt.Errorf("store: mark envelope seen: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("store: mark envelope seen rows: %w", err)
	}
	return n == 1, nil
}

// PruneEnvelopes deletes dedupe rows recorded strictly before cutoff.
func (s *Store) PruneEnvelopes(ctx context.Context, cutoff time.Time) (int, error) {
	res, err := s.db.ExecContext(ctx, `
		DELETE FROM envelopes
		 WHERE received_at < ?`,
		formatTime(cutoff))
	if err != nil {
		return 0, fmt.Errorf("store: prune envelopes: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("store: prune envelopes rows: %w", err)
	}
	return int(n), nil
}
