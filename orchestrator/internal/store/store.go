package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const (
	timeLayout    = "2006-01-02T15:04:05.000Z"
	maxAttempts   = 2
	defaultTool   = "postgres.query"
	recoveryError = "orchestrator restarted during execution"
)

var (
	ErrNotFound           = errors.New("store: request not found")
	ErrInvalidArgument    = errors.New("store: invalid argument")
	ErrInvalidState       = errors.New("store: invalid state")
	ErrInvalidExecution   = errors.New("store: execution has an error")
	ErrExpired            = errors.New("store: approval expired")
	ErrAlreadyClaimed     = errors.New("store: request already executing")
	ErrAlreadyDecided     = errors.New("store: request already decided")
	ErrArtifactMismatch   = errors.New("store: artifact hash mismatch")
	ErrRetryExhausted     = errors.New("store: retry limit reached")
	ErrFailureNotRecorded = errors.New("store: execution failure not recorded")
)

type Store struct {
	db *sql.DB
}

func Open(ctx context.Context, path string) (*Store, error) {
	db, err := openDB(ctx, path)
	if err != nil {
		return nil, err
	}
	if err := migrate(ctx, db); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &Store{db: db}, nil
}

func Migrate(ctx context.Context, path string) error {
	db, err := openDB(ctx, path)
	if err != nil {
		return err
	}
	defer db.Close()
	return migrate(ctx, db)
}

func openDB(ctx context.Context, path string) (*sql.DB, error) {
	if path == "" {
		return nil, fmt.Errorf("%w: database path is empty", ErrInvalidArgument)
	}

	dir := filepath.Dir(path)
	info, err := os.Stat(dir)
	if err != nil {
		return nil, fmt.Errorf("store: state directory %q: %w", dir, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("store: state directory %q is not a directory", dir)
	}

	db, err := sql.Open("sqlite", dsnFor(path))
	if err != nil {
		return nil, fmt.Errorf("store: open: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: ping: %w", err)
	}
	return db, nil
}

func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func dsnFor(path string) string {
	u := url.URL{Scheme: "file", Path: path}
	q := u.Query()
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "synchronous(FULL)")
	q.Add("_pragma", "foreign_keys(ON)")
	u.RawQuery = q.Encode()
	return u.String()
}

func newID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("store: generate id: %w", err)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return hex.EncodeToString(b[:]), nil
}

func utc(t time.Time) time.Time {
	return t.UTC().Truncate(time.Millisecond)
}

func formatTime(t time.Time) string {
	return utc(t).Format(timeLayout)
}

func parseTime(s string) (time.Time, error) {
	return time.Parse(timeLayout, s)
}

func validateArtifact(a Artifact) error {
	if strings.TrimSpace(a.Kind) == "" {
		return fmt.Errorf("%w: artifact kind is required", ErrInvalidArgument)
	}
	if strings.TrimSpace(a.Tool) == "" {
		return fmt.Errorf("%w: artifact tool is required", ErrInvalidArgument)
	}
	if strings.TrimSpace(a.SQL) == "" {
		return fmt.Errorf("%w: artifact SQL is required", ErrInvalidArgument)
	}
	return nil
}

func validStatus(s Status) bool {
	switch s {
	case StatusGenerating, StatusPendingApproval, StatusExecuting,
		StatusDone, StatusRejected, StatusExpired, StatusFailed:
		return true
	}
	return false
}

func stateError(status Status) error {
	switch status {
	case StatusDone, StatusRejected, StatusExpired, StatusFailed:
		return fmt.Errorf("%w: request is %s", ErrAlreadyDecided, status)
	case StatusExecuting:
		return fmt.Errorf("%w: request is executing", ErrAlreadyClaimed)
	default:
		return fmt.Errorf("%w: request is %s", ErrInvalidState, status)
	}
}

// commitError marks a sentinel that was produced after the transaction wrote
// its state change; withTx commits instead of rolling back.
type commitError struct{ err error }

func (e *commitError) Error() string { return e.err.Error() }
func (e *commitError) Unwrap() error { return e.err }

func commitWith(err error) error { return &commitError{err: err} }

func (s *Store) withTx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin transaction: %w", err)
	}
	if err := fn(tx); err != nil {
		var ce *commitError
		if errors.As(err, &ce) {
			if commitErr := tx.Commit(); commitErr != nil {
				return fmt.Errorf("store: commit transaction: %w", commitErr)
			}
			return ce.err
		}
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit transaction: %w", err)
	}
	return nil
}
