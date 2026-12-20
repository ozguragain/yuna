package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

var testNow = time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	return openStoreAt(t, filepath.Join(t.TempDir(), "state.db"))
}

func openStoreAt(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(context.Background(), path)
	if err != nil {
		t.Fatalf("Open(%q): %v", path, err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func testArtifact(sqlText string) Artifact {
	return Artifact{Kind: "query", Tool: "postgres.query", SQL: sqlText}
}

func newPending(t *testing.T, s *Store, sqlText string) Request {
	t.Helper()
	return newPendingAt(t, s, sqlText, testNow.Add(time.Hour))
}

func newPendingAt(t *testing.T, s *Store, sqlText string, expiresAt time.Time) Request {
	t.Helper()
	ctx := context.Background()
	req, err := s.Create(ctx, NewRequest{SlackUser: "U123", Question: "how many users?"}, testNow)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	a := testArtifact(sqlText)
	if err := s.SetPending(ctx, req.ID, a, expiresAt, testNow); err != nil {
		t.Fatalf("SetPending: %v", err)
	}
	got, err := s.Get(ctx, req.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	return got
}

func auditFor(t *testing.T, s *Store, id string) []AuditEntry {
	t.Helper()
	entries, err := s.AuditFor(context.Background(), id)
	if err != nil {
		t.Fatalf("AuditFor: %v", err)
	}
	return entries
}

func TestOpenMigrateAndRoundTrip(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	s := openStoreAt(t, path)

	var version int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		t.Fatalf("read user_version: %v", err)
	}
	if version != 3 {
		t.Fatalf("user_version = %d, want 3", version)
	}

	var journal string
	if err := s.db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journal); err != nil {
		t.Fatalf("read journal_mode: %v", err)
	}
	if journal != "wal" {
		t.Fatalf("journal_mode = %q, want wal", journal)
	}

	if err := migrate(ctx, s.db); err != nil {
		t.Fatalf("migrate is not idempotent: %v", err)
	}

	req, err := s.Create(ctx, NewRequest{SlackUser: "U123", Question: "how many users?"}, testNow)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if req.Status != StatusGenerating || req.Artifact != nil || req.Attempt != 0 {
		t.Fatalf("unexpected created request: %+v", req)
	}

	got, err := s.Get(ctx, req.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != StatusGenerating || got.Artifact != nil || got.ArgsHash != "" || got.ExpiresAt != nil || got.DecidedAt != nil {
		t.Fatalf("unexpected generating request: %+v", got)
	}
	if !got.CreatedAt.Equal(testNow) {
		t.Fatalf("CreatedAt = %v, want %v", got.CreatedAt, testNow)
	}
	if entries := auditFor(t, s, req.ID); len(entries) != 0 {
		t.Fatalf("generating request has audit entries: %+v", entries)
	}

	a := testArtifact("select count(*) from users")
	expires := testNow.Add(time.Hour)
	if err := s.SetPending(ctx, req.ID, a, expires, testNow); err != nil {
		t.Fatalf("SetPending: %v", err)
	}
	got, err = s.Get(ctx, req.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != StatusPendingApproval {
		t.Fatalf("Status = %s, want %s", got.Status, StatusPendingApproval)
	}
	if got.Artifact == nil || !reflect.DeepEqual(*got.Artifact, a) {
		t.Fatalf("Artifact = %+v, want %+v", got.Artifact, a)
	}
	if got.ArgsHash != a.Hash() {
		t.Fatalf("ArgsHash = %q, want %q", got.ArgsHash, a.Hash())
	}
	if got.Artifact.Tool != a.Tool {
		t.Fatalf("Artifact.Tool = %q, want %q", got.Artifact.Tool, a.Tool)
	}
	if got.ExpiresAt == nil || !got.ExpiresAt.Equal(expires) {
		t.Fatalf("ExpiresAt = %v, want %v", got.ExpiresAt, expires)
	}
	if got.DecidedAt != nil {
		t.Fatalf("DecidedAt = %v, want nil", got.DecidedAt)
	}
	if got.Attempt != 0 {
		t.Fatalf("Attempt = %d, want 0", got.Attempt)
	}
	if entries := auditFor(t, s, req.ID); len(entries) != 0 {
		t.Fatalf("pending request has audit entries: %+v", entries)
	}

	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	s = openStoreAt(t, path)
	got, err = s.Get(ctx, req.ID)
	if err != nil {
		t.Fatalf("Get after reopen: %v", err)
	}
	if got.Status != StatusPendingApproval || got.Artifact == nil || !reflect.DeepEqual(*got.Artifact, a) {
		t.Fatalf("request did not survive reopen: %+v", got)
	}
}

func TestMigrateCreatesSchema(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	if err := Migrate(ctx, path); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	db, err := sql.Open("sqlite", dsnFor(path))
	if err != nil {
		t.Fatalf("open raw db: %v", err)
	}
	defer db.Close()

	var version int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		t.Fatalf("read user_version: %v", err)
	}
	if version != 3 {
		t.Fatalf("user_version = %d, want 3", version)
	}

	if _, err := db.ExecContext(ctx, `
		INSERT INTO requests (id, slack_user, question, status, created_at)
		VALUES ('r1', 'U1', 'q', 'GENERATING', '2026-11-10T12:00:00.000Z')`); err != nil {
		t.Fatalf("insert request: %v", err)
	}
	var status string
	if err := db.QueryRowContext(ctx,
		"SELECT status FROM requests WHERE id = 'r1'").Scan(&status); err != nil {
		t.Fatalf("select request: %v", err)
	}
	if status != string(StatusGenerating) {
		t.Fatalf("status = %q, want %q", status, StatusGenerating)
	}

	if err := db.Close(); err != nil {
		t.Fatalf("close raw db: %v", err)
	}
	if err := Migrate(ctx, path); err != nil {
		t.Fatalf("second Migrate: %v", err)
	}
}

func TestOpenErrors(t *testing.T) {
	ctx := context.Background()
	if _, err := Open(ctx, ""); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("Open empty path error = %v, want ErrInvalidArgument", err)
	}
	missing := filepath.Join(t.TempDir(), "missing", "state.db")
	if _, err := Open(ctx, missing); err == nil {
		t.Fatal("Open with missing parent directory succeeded")
	}
}

func TestMigrationVersionGuard(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	s := openStoreAt(t, path)
	if _, err := s.db.ExecContext(ctx, "PRAGMA user_version = 99"); err != nil {
		t.Fatalf("set user_version: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := Open(ctx, path); err == nil || !strings.Contains(err.Error(), "newer") {
		t.Fatalf("Open with newer schema error = %v, want newer-version error", err)
	}
}

func TestArtifactHash(t *testing.T) {
	a := testArtifact("select 1")
	h1, h2 := a.Hash(), a.Hash()
	if h1 != h2 {
		t.Fatal("Artifact.Hash is not deterministic")
	}
	if !strings.HasPrefix(h1, "sha256:") || len(h1) != len("sha256:")+64 {
		t.Fatalf("unexpected hash shape: %q", h1)
	}

	b := a
	b.SQL = "select 2"
	if a.Hash() == b.Hash() {
		t.Fatal("different SQL produced the same hash")
	}

	x := Artifact{Kind: "ab", Tool: "c", SQL: "d"}
	y := Artifact{Kind: "a", Tool: "bc", SQL: "d"}
	if x.Hash() == y.Hash() {
		t.Fatal("length-prefixed hash collided on field boundaries")
	}
}

func TestClaimOnlyOnce(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	req := newPending(t, s, "select 1")

	claimed, err := s.Claim(ctx, req.ID, testNow)
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	if claimed.Status != StatusExecuting || claimed.Attempt != 1 || claimed.Artifact == nil {
		t.Fatalf("unexpected claimed request: %+v", claimed)
	}

	if _, err := s.Claim(ctx, req.ID, testNow); !errors.Is(err, ErrAlreadyClaimed) {
		t.Fatalf("second Claim error = %v, want ErrAlreadyClaimed", err)
	}
	if err := s.Reject(ctx, req.ID, testNow); !errors.Is(err, ErrAlreadyClaimed) {
		t.Fatalf("Reject while executing error = %v, want ErrAlreadyClaimed", err)
	}
	if err := s.SetPending(ctx, req.ID, testArtifact("select 3"), testNow.Add(time.Hour), testNow); !errors.Is(err, ErrAlreadyClaimed) {
		t.Fatalf("SetPending while executing error = %v, want ErrAlreadyClaimed", err)
	}

	got, err := s.Get(ctx, req.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != StatusExecuting || got.Attempt != 1 || got.DecidedAt != nil {
		t.Fatalf("unexpected executing request: %+v", got)
	}
}

func TestConcurrentClaim(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	req := newPending(t, s, "select 1")

	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.Claim(ctx, req.ID, testNow)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)

	succeeded := 0
	for err := range errs {
		switch {
		case err == nil:
			succeeded++
		case errors.Is(err, ErrAlreadyClaimed):
		default:
			t.Errorf("unexpected Claim error: %v", err)
		}
	}
	if succeeded != 1 {
		t.Fatalf("successful claims = %d, want 1", succeeded)
	}
	got, err := s.Get(ctx, req.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != StatusExecuting || got.Attempt != 1 {
		t.Fatalf("unexpected request after concurrent claim: %+v", got)
	}
}

func TestExpiry(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	expires := testNow.Add(time.Minute)
	req := newPendingAt(t, s, "select 1", expires)

	if n, err := s.SweepExpired(ctx, expires.Add(-time.Second)); err != nil || n != 0 {
		t.Fatalf("SweepExpired before expiry = %d, %v; want 0, nil", n, err)
	}
	if n, err := s.SweepExpired(ctx, expires); err != nil || n != 1 {
		t.Fatalf("SweepExpired at expiry = %d, %v; want 1, nil", n, err)
	}
	got, err := s.Get(ctx, req.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != StatusExpired || got.DecidedAt == nil || !got.DecidedAt.Equal(expires) {
		t.Fatalf("unexpected expired request: %+v", got)
	}
	entries := auditFor(t, s, req.ID)
	if len(entries) != 1 || entries[0].Kind != AuditKindApproval || entries[0].Verdict != VerdictExpired {
		t.Fatalf("unexpected expiry audit: %+v", entries)
	}
	if n, err := s.SweepExpired(ctx, expires.Add(time.Hour)); err != nil || n != 0 {
		t.Fatalf("second SweepExpired = %d, %v; want 0, nil", n, err)
	}

	claimExpired := newPendingAt(t, s, "select 2", expires)
	if _, err := s.Claim(ctx, claimExpired.ID, expires); !errors.Is(err, ErrExpired) {
		t.Fatalf("Claim at expiry error = %v, want ErrExpired", err)
	}
	got, err = s.Get(ctx, claimExpired.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != StatusExpired {
		t.Fatalf("Status = %s, want EXPIRED", got.Status)
	}
	if entries := auditFor(t, s, claimExpired.ID); len(entries) != 1 || entries[0].Verdict != VerdictExpired {
		t.Fatalf("unexpected claim-expiry audit: %+v", entries)
	}

	rejectExpired := newPendingAt(t, s, "select 3", expires)
	if err := s.Reject(ctx, rejectExpired.ID, expires); !errors.Is(err, ErrExpired) {
		t.Fatalf("Reject at expiry error = %v, want ErrExpired", err)
	}
	got, err = s.Get(ctx, rejectExpired.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != StatusExpired {
		t.Fatalf("Status = %s, want EXPIRED", got.Status)
	}

	stillValid := newPendingAt(t, s, "select 4", expires)
	if _, err := s.Claim(ctx, stillValid.ID, expires.Add(-time.Second)); err != nil {
		t.Fatalf("Claim before expiry: %v", err)
	}
}

func TestClaimArtifactMismatch(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	req := newPending(t, s, "select 1")

	tampered := *req.Artifact
	tampered.SQL = "select 2"
	body, err := json.Marshal(tampered)
	if err != nil {
		t.Fatalf("marshal tampered artifact: %v", err)
	}
	if _, err := s.db.ExecContext(ctx,
		"UPDATE requests SET artifact_json = ? WHERE id = ?", string(body), req.ID); err != nil {
		t.Fatalf("tamper artifact: %v", err)
	}

	if _, err := s.Claim(ctx, req.ID, testNow); !errors.Is(err, ErrArtifactMismatch) {
		t.Fatalf("Claim error = %v, want ErrArtifactMismatch", err)
	}
	got, err := s.Get(ctx, req.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != StatusFailed || got.Attempt != 1 || got.DecidedAt == nil {
		t.Fatalf("unexpected failed request: %+v", got)
	}
	entries := auditFor(t, s, req.ID)
	if len(entries) != 1 {
		t.Fatalf("audit entries = %d, want 1", len(entries))
	}
	if entries[0].Kind != AuditKindExecution || entries[0].SQL != "select 2" ||
		entries[0].Err != "artifact hash mismatch" || entries[0].Attempt != 1 {
		t.Fatalf("unexpected mismatch audit: %+v", entries[0])
	}
	if _, err := s.Claim(ctx, req.ID, testNow); !errors.Is(err, ErrAlreadyDecided) {
		t.Fatalf("Claim after mismatch error = %v, want ErrAlreadyDecided", err)
	}
}

func TestRejectAndComplete(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	rejected := newPending(t, s, "select 1")
	if err := s.Reject(ctx, rejected.ID, testNow); err != nil {
		t.Fatalf("Reject: %v", err)
	}
	got, err := s.Get(ctx, rejected.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != StatusRejected || got.DecidedAt == nil || !got.DecidedAt.Equal(testNow) {
		t.Fatalf("unexpected rejected request: %+v", got)
	}
	entries := auditFor(t, s, rejected.ID)
	if len(entries) != 1 {
		t.Fatalf("audit entries = %d, want 1", len(entries))
	}
	e := entries[0]
	if e.Kind != AuditKindApproval || e.Verdict != VerdictRejected ||
		e.Tool != rejected.Artifact.Tool || e.ArgsHash != rejected.Artifact.Hash() ||
		e.SQL != rejected.Artifact.SQL || e.Attempt != 0 ||
		e.Duration != 0 || e.RowCount != 0 || e.Truncated || e.Err != "" {
		t.Fatalf("unexpected rejection audit: %+v", e)
	}
	if !e.CreatedAt.Equal(testNow) {
		t.Fatalf("audit CreatedAt = %v, want %v", e.CreatedAt, testNow)
	}
	if err := s.Reject(ctx, rejected.ID, testNow); !errors.Is(err, ErrAlreadyDecided) {
		t.Fatalf("second Reject error = %v, want ErrAlreadyDecided", err)
	}

	completed := newPending(t, s, "select 2")
	if err := s.Complete(ctx, completed.ID, Execution{}, testNow); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("Complete before claim error = %v, want ErrInvalidState", err)
	}
	if _, err := s.Claim(ctx, completed.ID, testNow); err != nil {
		t.Fatalf("Claim: %v", err)
	}
	if err := s.Complete(ctx, completed.ID, Execution{Err: "boom"}, testNow); !errors.Is(err, ErrInvalidExecution) {
		t.Fatalf("Complete with error = %v, want ErrInvalidExecution", err)
	}
	if err := s.Complete(ctx, completed.ID, Execution{
		Duration:  12 * time.Millisecond,
		RowCount:  3,
		Truncated: true,
	}, testNow); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	got, err = s.Get(ctx, completed.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != StatusDone || got.DecidedAt == nil {
		t.Fatalf("unexpected completed request: %+v", got)
	}
	entries = auditFor(t, s, completed.ID)
	if len(entries) != 1 {
		t.Fatalf("execution audit entries = %d, want 1", len(entries))
	}
	e = entries[0]
	if e.Kind != AuditKindExecution || e.Verdict != VerdictApproved ||
		e.Duration != 12*time.Millisecond || e.RowCount != 3 || !e.Truncated || e.Err != "" {
		t.Fatalf("unexpected execution audit: %+v", e)
	}
	if err := s.Complete(ctx, completed.ID, Execution{}, testNow); !errors.Is(err, ErrAlreadyDecided) {
		t.Fatalf("second Complete error = %v, want ErrAlreadyDecided", err)
	}
}

func TestRecordFailureAndRetry(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	req := newPending(t, s, "select 1")
	if _, err := s.Claim(ctx, req.ID, testNow); err != nil {
		t.Fatalf("Claim: %v", err)
	}

	if err := s.Retry(ctx, req.ID, testArtifact("select 2"), testNow.Add(time.Hour), testNow); !errors.Is(err, ErrFailureNotRecorded) {
		t.Fatalf("Retry before failure error = %v, want ErrFailureNotRecorded", err)
	}

	failure := Execution{Duration: 5 * time.Millisecond, Err: "timeout"}
	if err := s.RecordFailure(ctx, req.ID, failure, testNow); err != nil {
		t.Fatalf("RecordFailure: %v", err)
	}
	got, err := s.Get(ctx, req.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != StatusExecuting || got.Attempt != 1 || got.DecidedAt != nil {
		t.Fatalf("RecordFailure changed state: %+v", got)
	}
	entries := auditFor(t, s, req.ID)
	if len(entries) != 1 || entries[0].Err != "timeout" || entries[0].Attempt != 1 {
		t.Fatalf("unexpected failure audit: %+v", entries)
	}

	if err := s.RecordFailure(ctx, req.ID, Execution{Err: "again"}, testNow); err != nil {
		t.Fatalf("second RecordFailure: %v", err)
	}
	if entries := auditFor(t, s, req.ID); len(entries) != 1 {
		t.Fatalf("RecordFailure was not idempotent: %+v", entries)
	}

	next := testArtifact("select 2")
	nextExpiry := testNow.Add(2 * time.Hour)
	if err := s.Retry(ctx, req.ID, next, nextExpiry, testNow); err != nil {
		t.Fatalf("Retry: %v", err)
	}
	got, err = s.Get(ctx, req.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != StatusPendingApproval || got.Attempt != 1 ||
		got.Artifact == nil || !reflect.DeepEqual(*got.Artifact, next) || got.ArgsHash != next.Hash() ||
		got.ExpiresAt == nil || !got.ExpiresAt.Equal(nextExpiry) || got.DecidedAt != nil {
		t.Fatalf("unexpected retried request: %+v", got)
	}

	claimed, err := s.Claim(ctx, req.ID, testNow)
	if err != nil {
		t.Fatalf("Claim after retry: %v", err)
	}
	if claimed.Attempt != 2 || claimed.Status != StatusExecuting {
		t.Fatalf("unexpected second claim: %+v", claimed)
	}
	if err := s.RecordFailure(ctx, req.ID, Execution{Err: "second timeout"}, testNow); err != nil {
		t.Fatalf("RecordFailure on attempt 2: %v", err)
	}
	if entries := auditFor(t, s, req.ID); len(entries) != 2 || entries[1].Attempt != 2 {
		t.Fatalf("unexpected audits after second failure: %+v", entries)
	}
	if err := s.Retry(ctx, req.ID, testArtifact("select 3"), testNow.Add(time.Hour), testNow); !errors.Is(err, ErrRetryExhausted) {
		t.Fatalf("Retry at limit error = %v, want ErrRetryExhausted", err)
	}
	if err := s.FailExecution(ctx, req.ID, Execution{Duration: 7 * time.Millisecond, Err: "gave up"}, testNow); err != nil {
		t.Fatalf("FailExecution: %v", err)
	}
	got, err = s.Get(ctx, req.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != StatusFailed || got.DecidedAt == nil {
		t.Fatalf("unexpected failed request: %+v", got)
	}
	if entries := auditFor(t, s, req.ID); len(entries) != 2 {
		t.Fatalf("FailExecution duplicated audit: %+v", entries)
	}
	if err := s.FailExecution(ctx, req.ID, Execution{Err: "again"}, testNow); !errors.Is(err, ErrAlreadyDecided) {
		t.Fatalf("second FailExecution error = %v, want ErrAlreadyDecided", err)
	}
}

func TestCompleteAfterFailureRejected(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	req := newPending(t, s, "select 1")
	if _, err := s.Claim(ctx, req.ID, testNow); err != nil {
		t.Fatalf("Claim: %v", err)
	}
	if err := s.RecordFailure(ctx, req.ID, Execution{Err: "timeout"}, testNow); err != nil {
		t.Fatalf("RecordFailure: %v", err)
	}

	if err := s.Complete(ctx, req.ID, Execution{}, testNow); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("Complete after failure error = %v, want ErrInvalidState", err)
	}
	got, err := s.Get(ctx, req.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != StatusExecuting {
		t.Fatalf("Status = %s, want EXECUTING", got.Status)
	}
	if entries := auditFor(t, s, req.ID); len(entries) != 1 {
		t.Fatalf("audit entries = %d, want 1", len(entries))
	}
	if err := s.Retry(ctx, req.ID, testArtifact("select 2"), testNow.Add(time.Hour), testNow); err != nil {
		t.Fatalf("Retry after rejected Complete: %v", err)
	}
}

func TestFailExecution(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	req := newPending(t, s, "select 1")
	if _, err := s.Claim(ctx, req.ID, testNow); err != nil {
		t.Fatalf("Claim: %v", err)
	}
	if err := s.FailExecution(ctx, req.ID, Execution{
		Duration:  7 * time.Millisecond,
		RowCount:  0,
		Truncated: false,
		Err:       "fatal",
	}, testNow); err != nil {
		t.Fatalf("FailExecution: %v", err)
	}
	got, err := s.Get(ctx, req.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != StatusFailed || got.DecidedAt == nil {
		t.Fatalf("unexpected failed request: %+v", got)
	}
	entries := auditFor(t, s, req.ID)
	if len(entries) != 1 || entries[0].Kind != AuditKindExecution ||
		entries[0].Err != "fatal" || entries[0].Duration != 7*time.Millisecond {
		t.Fatalf("unexpected failure audit: %+v", entries)
	}
	if err := s.FailExecution(ctx, req.ID, Execution{Err: "again"}, testNow); !errors.Is(err, ErrAlreadyDecided) {
		t.Fatalf("second FailExecution error = %v, want ErrAlreadyDecided", err)
	}
	if err := s.Complete(ctx, req.ID, Execution{}, testNow); !errors.Is(err, ErrAlreadyDecided) {
		t.Fatalf("Complete after failure error = %v, want ErrAlreadyDecided", err)
	}
}

func TestFailGeneration(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	req, err := s.Create(ctx, NewRequest{SlackUser: "U123", Question: "will fail"}, testNow)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := s.FailGeneration(ctx, req.ID, testNow); err != nil {
		t.Fatalf("FailGeneration: %v", err)
	}
	got, err := s.Get(ctx, req.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != StatusFailed || got.DecidedAt == nil {
		t.Fatalf("unexpected failed request: %+v", got)
	}
	if entries := auditFor(t, s, req.ID); len(entries) != 0 {
		t.Fatalf("generation failure has audit: %+v", entries)
	}
	if err := s.FailGeneration(ctx, req.ID, testNow); !errors.Is(err, ErrAlreadyDecided) {
		t.Fatalf("second FailGeneration error = %v, want ErrAlreadyDecided", err)
	}
	if err := s.SetPending(ctx, req.ID, testArtifact("select 1"), testNow.Add(time.Hour), testNow); !errors.Is(err, ErrAlreadyDecided) {
		t.Fatalf("SetPending after generation failure error = %v, want ErrAlreadyDecided", err)
	}
}

func TestRecover(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	generating, err := s.Create(ctx, NewRequest{SlackUser: "U123", Question: "generating"}, testNow)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	exec1 := newPending(t, s, "select 1")
	if _, err := s.Claim(ctx, exec1.ID, testNow); err != nil {
		t.Fatalf("Claim exec1: %v", err)
	}

	exec2 := newPending(t, s, "select 2")
	if _, err := s.Claim(ctx, exec2.ID, testNow); err != nil {
		t.Fatalf("Claim exec2: %v", err)
	}
	if err := s.RecordFailure(ctx, exec2.ID, Execution{Err: "timeout"}, testNow); err != nil {
		t.Fatalf("RecordFailure exec2: %v", err)
	}

	n, err := s.Recover(ctx, testNow.Add(time.Hour))
	if err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if n != 3 {
		t.Fatalf("Recover count = %d, want 3", n)
	}

	for _, id := range []string{generating.ID, exec1.ID, exec2.ID} {
		got, err := s.Get(ctx, id)
		if err != nil {
			t.Fatalf("Get %s: %v", id, err)
		}
		if got.Status != StatusFailed || got.DecidedAt == nil {
			t.Fatalf("request %s not failed: %+v", id, got)
		}
	}
	if entries := auditFor(t, s, generating.ID); len(entries) != 0 {
		t.Fatalf("generating recovery has audit: %+v", entries)
	}
	entries1 := auditFor(t, s, exec1.ID)
	if len(entries1) != 1 || entries1[0].Err != recoveryError {
		t.Fatalf("unexpected exec1 recovery audit: %+v", entries1)
	}
	entries2 := auditFor(t, s, exec2.ID)
	if len(entries2) != 1 || entries2[0].Err != "timeout" {
		t.Fatalf("exec2 recovery replaced existing audit: %+v", entries2)
	}

	if n, err := s.Recover(ctx, testNow.Add(2*time.Hour)); err != nil || n != 0 {
		t.Fatalf("second Recover = %d, %v; want 0, nil", n, err)
	}
}

func TestAuditAppendOnly(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	req := newPending(t, s, "select 1")
	if err := s.Reject(ctx, req.ID, testNow); err != nil {
		t.Fatalf("Reject: %v", err)
	}

	if _, err := s.db.ExecContext(ctx, "UPDATE audit SET error = 'tampered'"); err == nil || !strings.Contains(err.Error(), "append-only") {
		t.Fatalf("UPDATE audit error = %v, want append-only", err)
	}
	if _, err := s.db.ExecContext(ctx, "DELETE FROM audit"); err == nil || !strings.Contains(err.Error(), "append-only") {
		t.Fatalf("DELETE audit error = %v, want append-only", err)
	}
	if entries := auditFor(t, s, req.ID); len(entries) != 1 {
		t.Fatalf("audit changed after rejected writes: %+v", entries)
	}
}

func TestAuditFor(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	req := newPending(t, s, "select 1")
	if err := s.Reject(ctx, req.ID, testNow); err != nil {
		t.Fatalf("Reject: %v", err)
	}

	entries, err := s.AuditFor(ctx, req.ID)
	if err != nil {
		t.Fatalf("AuditFor: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("audit entries = %d, want 1", len(entries))
	}
	if entries[0].ID <= 0 || entries[0].RequestID != req.ID ||
		entries[0].SlackUser != req.SlackUser || entries[0].Question != req.Question {
		t.Fatalf("unexpected audit entry: %+v", entries[0])
	}
	if entries, err := s.AuditFor(ctx, "missing"); err != nil || len(entries) != 0 {
		t.Fatalf("AuditFor missing = %+v, %v; want empty, nil", entries, err)
	}
	if _, err := s.AuditFor(ctx, " "); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("AuditFor blank error = %v, want ErrInvalidArgument", err)
	}
}

func TestInvalidArguments(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	req, err := s.Create(ctx, NewRequest{SlackUser: " ", Question: "q"}, testNow)
	if err == nil || req.ID != "" {
		t.Fatalf("Create with blank user = %+v, %v; want error", req, err)
	}
	req, err = s.Create(ctx, NewRequest{SlackUser: "U123", Question: " "}, testNow)
	if err == nil || req.ID != "" {
		t.Fatalf("Create with blank question = %+v, %v; want error", req, err)
	}
	req, err = s.Create(ctx, NewRequest{SlackUser: "U123", Question: "q"}, testNow)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := s.SetPending(ctx, req.ID, Artifact{Kind: "query", Tool: "postgres.query"}, testNow.Add(time.Hour), testNow); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("SetPending with empty SQL error = %v, want ErrInvalidArgument", err)
	}
	if err := s.SetPending(ctx, req.ID, testArtifact("select 1"), testNow, testNow); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("SetPending with non-future expiry error = %v, want ErrInvalidArgument", err)
	}
	if err := s.Complete(ctx, req.ID, Execution{Duration: -time.Millisecond}, testNow); !errors.Is(err, ErrInvalidExecution) {
		t.Fatalf("Complete with negative duration error = %v, want ErrInvalidExecution", err)
	}
	if err := s.RecordFailure(ctx, req.ID, Execution{RowCount: -1}, testNow); !errors.Is(err, ErrInvalidExecution) {
		t.Fatalf("RecordFailure with negative row count error = %v, want ErrInvalidExecution", err)
	}
	if err := s.FailExecution(ctx, req.ID, Execution{Duration: -1}, testNow); !errors.Is(err, ErrInvalidExecution) {
		t.Fatalf("FailExecution with negative duration error = %v, want ErrInvalidExecution", err)
	}
}

func TestMarkSeenAndPruneEnvelopes(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	if _, err := s.MarkSeen(ctx, "", "slash", testNow); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("MarkSeen empty id error = %v, want ErrInvalidArgument", err)
	}
	if _, err := s.MarkSeen(ctx, "env_bad", "unknown", testNow); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("MarkSeen invalid source error = %v, want ErrInvalidArgument", err)
	}

	fresh, err := s.MarkSeen(ctx, "env_1", "slash", testNow.Add(-25*time.Hour))
	if err != nil || !fresh {
		t.Fatalf("first MarkSeen = (%v, %v), want (true, nil)", fresh, err)
	}
	fresh, err = s.MarkSeen(ctx, "env_1", "slash", testNow)
	if err != nil || fresh {
		t.Fatalf("duplicate MarkSeen = (%v, %v), want (false, nil)", fresh, err)
	}

	fresh, err = s.MarkSeen(ctx, "env_2", "interactive", testNow.Add(-24*time.Hour))
	if err != nil || !fresh {
		t.Fatalf("second MarkSeen = (%v, %v), want (true, nil)", fresh, err)
	}
	fresh, err = s.MarkSeen(ctx, "env_3", "slash", testNow.Add(-time.Hour))
	if err != nil || !fresh {
		t.Fatalf("third MarkSeen = (%v, %v), want (true, nil)", fresh, err)
	}

	pruned, err := s.PruneEnvelopes(ctx, testNow.Add(-24*time.Hour))
	if err != nil {
		t.Fatalf("PruneEnvelopes: %v", err)
	}
	if pruned != 1 {
		t.Fatalf("pruned = %d, want 1", pruned)
	}

	// Pruned envelope can be seen again; kept envelopes are still deduplicated.
	fresh, err = s.MarkSeen(ctx, "env_1", "slash", testNow)
	if err != nil || !fresh {
		t.Fatalf("MarkSeen after prune = (%v, %v), want (true, nil)", fresh, err)
	}
	fresh, err = s.MarkSeen(ctx, "env_2", "interactive", testNow)
	if err != nil || fresh {
		t.Fatalf("MarkSeen at cutoff = (%v, %v), want (false, nil)", fresh, err)
	}
	fresh, err = s.MarkSeen(ctx, "env_3", "slash", testNow)
	if err != nil || fresh {
		t.Fatalf("MarkSeen recent = (%v, %v), want (false, nil)", fresh, err)
	}

	// events_api source is accepted after migration 0003.
	fresh, err = s.MarkSeen(ctx, "event:Ev0123456", "events_api", testNow)
	if err != nil || !fresh {
		t.Fatalf("MarkSeen events_api = (%v, %v), want (true, nil)", fresh, err)
	}
	fresh, err = s.MarkSeen(ctx, "event:Ev0123456", "events_api", testNow)
	if err != nil || fresh {
		t.Fatalf("duplicate MarkSeen events_api = (%v, %v), want (false, nil)", fresh, err)
	}
}

func TestArtifactTablesDoNotChangeHash(t *testing.T) {
	base := Artifact{Kind: "query", Tool: "postgres.query", SQL: "SELECT id FROM orders"}
	withTables := Artifact{
		Kind:   "query",
		Tool:   "postgres.query",
		SQL:    "SELECT id FROM orders",
		Tables: []string{"orders"},
	}
	if base.Hash() != withTables.Hash() {
		t.Fatalf("Artifact.Hash() changed when Tables was set: %s vs %s", base.Hash(), withTables.Hash())
	}

	ctx := context.Background()
	s := openTestStore(t)
	req, err := s.Create(ctx, NewRequest{
		SlackUser:      "U1",
		Question:       "kaç sipariş?",
		ChannelID:      "C1",
		ThreadTS:       "1700000000.000100",
		SourceSurface:  SourceSurfaceMention,
		ActorRole:      "analyst",
		PIIMaskedCount: 2,
	}, testNow)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := s.SetPending(ctx, req.ID, withTables, testNow.Add(time.Hour), testNow); err != nil {
		t.Fatalf("SetPending: %v", err)
	}
	got, err := s.Get(ctx, req.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.ChannelID != "C1" || got.ThreadTS != "1700000000.000100" ||
		got.SourceSurface != SourceSurfaceMention || got.ActorRole != "analyst" || got.PIIMaskedCount != 2 {
		t.Fatalf("unexpected request metadata: %+v", got)
	}
	if got.Artifact == nil || len(got.Artifact.Tables) != 1 || got.Artifact.Tables[0] != "orders" {
		t.Fatalf("Artifact.Tables not persisted: %+v", got.Artifact)
	}
}

func TestPublishedReportsRoundTripAndThreadIsolation(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	r1 := newPending(t, s, "SELECT id FROM orders")
	r2 := newPending(t, s, "SELECT id FROM orders WHERE status = 'paid'")

	// Root channel post: empty RootThreadTS defaults to MessageTS.
	rep1, err := s.SavePublishedReport(ctx, NewPublishedReport{
		RequestID:   r1.ID,
		ChannelID:   "C1",
		MessageTS:   "1700000001.000001",
		SlackUser:   "U1",
		Question:    "En çok satan 5 ürün?",
		SQL:         "SELECT id FROM orders",
		Explanation: "Siparişleri listeler.",
		Columns:     []string{"name", "adet"},
		Tables:      []string{"orders", "products"},
		RowCount:    5,
		Truncated:   false,
	}, testNow)
	if err != nil {
		t.Fatalf("SavePublishedReport rep1: %v", err)
	}
	if rep1.RootThreadTS != "1700000001.000001" || rep1.ActorRole != DefaultActorRole {
		t.Fatalf("rep1 defaults = %+v", rep1)
	}

	got, ok, err := s.LatestPublishedReportForThread(ctx, "C1", "1700000001.000001")
	if err != nil || !ok {
		t.Fatalf("LatestPublishedReportForThread(rep1) = (%+v, %v, %v)", got, ok, err)
	}
	if got.ID != rep1.ID || got.SQL != rep1.SQL || len(got.Tables) != 2 || got.Tables[0] != "orders" || got.Tables[1] != "products" {
		t.Fatalf("unexpected rep1 lookup: %+v", got)
	}

	// Follow-up published in the same thread must win as latest.
	rep2, err := s.SavePublishedReport(ctx, NewPublishedReport{
		RequestID:    r2.ID,
		ChannelID:    "C1",
		RootThreadTS: "1700000001.000001",
		MessageTS:    "1700000002.000002",
		SlackUser:    "U2",
		ActorRole:    "member",
		Question:     "Sadece ödenenler?",
		SQL:          "SELECT id FROM orders WHERE status = 'paid'",
		Explanation:  "Ödenmiş siparişleri filtreler.",
		Columns:      []string{"id"},
		Tables:       []string{"orders"},
		RowCount:     3,
		Truncated:    true,
	}, testNow.Add(time.Minute))
	if err != nil {
		t.Fatalf("SavePublishedReport rep2: %v", err)
	}

	latest, ok, err := s.LatestPublishedReportForThread(ctx, "C1", "1700000001.000001")
	if err != nil || !ok {
		t.Fatalf("LatestPublishedReportForThread(latest) = (%+v, %v, %v)", latest, ok, err)
	}
	if latest.ID != rep2.ID || latest.RowCount != 3 || !latest.Truncated || latest.SlackUser != "U2" {
		t.Fatalf("latest = %+v, want rep2 (%+v)", latest, rep2)
	}

	// Different channel or different thread must not match.
	if _, ok, err := s.LatestPublishedReportForThread(ctx, "C2", "1700000001.000001"); err != nil || ok {
		t.Fatalf("other channel leaked report: ok=%v err=%v", ok, err)
	}
	if _, ok, err := s.LatestPublishedReportForThread(ctx, "C1", "1700009999.000000"); err != nil || ok {
		t.Fatalf("other thread leaked report: ok=%v err=%v", ok, err)
	}

	// Invalid arguments rejected.
	if _, err := s.SavePublishedReport(ctx, NewPublishedReport{RequestID: r1.ID}, testNow); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("missing fields err = %v, want ErrInvalidArgument", err)
	}
	if _, _, err := s.LatestPublishedReportForThread(ctx, "", "1700.1"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("blank channel err = %v, want ErrInvalidArgument", err)
	}
}

func TestMigration0003PreservesWeek7Data(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "week7.db")

	// 1. Seed a real Week 7 database (0001 + 0002 only, user_version = 2).
	rawDB, err := openDB(ctx, path)
	if err != nil {
		t.Fatalf("openDB: %v", err)
	}
	m1, err := migrationsFS.ReadFile("migrations/0001_init.sql")
	if err != nil {
		t.Fatalf("read 0001: %v", err)
	}
	m2, err := migrationsFS.ReadFile("migrations/0002_envelopes.sql")
	if err != nil {
		t.Fatalf("read 0002: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, string(m1)); err != nil {
		t.Fatalf("exec 0001: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, string(m2)); err != nil {
		t.Fatalf("exec 0002: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, "PRAGMA user_version = 2"); err != nil {
		t.Fatalf("set user_version=2: %v", err)
	}

	artDone := testArtifact("SELECT COUNT(*) FROM orders")
	artDoneJSON, _ := json.Marshal(artDone)
	artPending := testArtifact("SELECT id FROM products LIMIT 5")
	artPendingJSON, _ := json.Marshal(artPending)

	created := formatTime(testNow)
	expires := formatTime(testNow.Add(15 * time.Minute))
	decided := formatTime(testNow.Add(time.Minute))

	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{
			`INSERT INTO requests (id, slack_user, question, status, artifact_json, tool, args_hash, attempt, created_at, expires_at, decided_at)
			 VALUES (?, ?, ?, 'DONE', ?, 'postgres.query', ?, 1, ?, ?, ?)`,
			[]any{"req_done_w7", "U100", "Toplam sipariş?", string(artDoneJSON), artDone.Hash(), created, expires, decided},
		},
		{
			`INSERT INTO requests (id, slack_user, question, status, artifact_json, tool, args_hash, attempt, created_at, expires_at, decided_at)
			 VALUES (?, ?, ?, 'PENDING_APPROVAL', ?, 'postgres.query', ?, 0, ?, ?, NULL)`,
			[]any{"req_pend_w7", "U200", "İlk 5 ürün?", string(artPendingJSON), artPending.Hash(), created, expires},
		},
		{
			`INSERT INTO requests (id, slack_user, question, status, artifact_json, tool, args_hash, attempt, created_at, expires_at, decided_at)
			 VALUES (?, ?, ?, 'FAILED', NULL, 'postgres.query', NULL, 0, ?, NULL, ?)`,
			[]any{"req_fail_w7", "U300", "Maaşlar?", created, decided},
		},
		{
			`INSERT INTO audit (request_id, slack_user, question, kind, tool, args_hash, sql, attempt, verdict, duration_ms, row_count, truncated, error, created_at)
			 VALUES (?, ?, ?, 'execution', 'postgres.query', ?, ?, 1, 'approved', 42, 5, 0, NULL, ?)`,
			[]any{"req_done_w7", "U100", "Toplam sipariş?", artDone.Hash(), artDone.SQL, decided},
		},
		{
			`INSERT INTO audit (request_id, slack_user, question, kind, tool, args_hash, sql, attempt, verdict, duration_ms, row_count, truncated, error, created_at)
			 VALUES (?, ?, ?, 'approval', 'postgres.query', ?, ?, 0, 'rejected', NULL, NULL, 0, NULL, ?)`,
			[]any{"req_pend_w7", "U200", "İlk 5 ürün?", artPending.Hash(), artPending.SQL, decided},
		},
		{
			`INSERT INTO envelopes (envelope_id, source, received_at) VALUES (?, 'slash', ?)`,
			[]any{"env_w7_slash", created},
		},
		{
			`INSERT INTO envelopes (envelope_id, source, received_at) VALUES (?, 'interactive', ?)`,
			[]any{"env_w7_inter", decided},
		},
	} {
		if _, err := rawDB.ExecContext(ctx, stmt.sql, stmt.args...); err != nil {
			t.Fatalf("seed week7 row (%s): %v", stmt.sql, err)
		}
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close rawDB: %v", err)
	}

	// 2. Upgrade via store.Open (applies 0003_mentions_and_prep.sql).
	s := openStoreAt(t, path)

	var version int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		t.Fatalf("read user_version: %v", err)
	}
	if version != 3 {
		t.Fatalf("user_version after upgrade = %d, want 3", version)
	}

	// Invariant 1: Zero row loss across requests, audit, envelopes.
	for table, wantCount := range map[string]int{
		"requests":  3,
		"audit":     2,
		"envelopes": 2,
	} {
		var got int
		if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&got); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		if got != wantCount {
			t.Fatalf("%s count after upgrade = %d, want %d", table, got, wantCount)
		}
	}

	// Invariant 2: Existing rows preserved & backfilled with safe defaults.
	for _, id := range []string{"req_done_w7", "req_pend_w7", "req_fail_w7"} {
		req, err := s.Get(ctx, id)
		if err != nil {
			t.Fatalf("Get(%s) after upgrade: %v", id, err)
		}
		if req.ActorRole != DefaultActorRole {
			t.Errorf("%s actor_role = %q, want %q", id, req.ActorRole, DefaultActorRole)
		}
		if req.SourceSurface != SourceSurfaceSlashQuery {
			t.Errorf("%s source_surface = %q, want %q", id, req.SourceSurface, SourceSurfaceSlashQuery)
		}
		if req.PIIMaskedCount != 0 || req.ChannelID != "" || req.ThreadTS != "" {
			t.Errorf("%s unexpected defaults: pii=%d channel=%q thread=%q", id, req.PIIMaskedCount, req.ChannelID, req.ThreadTS)
		}
	}
	doneReq, _ := s.Get(ctx, "req_done_w7")
	if doneReq.Status != StatusDone || doneReq.Artifact == nil || doneReq.Artifact.SQL != artDone.SQL || doneReq.ArgsHash != artDone.Hash() {
		t.Fatalf("migrated DONE request corrupted: %+v", doneReq)
	}
	// Existing envelopes still deduplicate.
	if fresh, err := s.MarkSeen(ctx, "env_w7_slash", "slash", testNow); err != nil || fresh {
		t.Fatalf("migrated slash envelope lost: fresh=%v err=%v", fresh, err)
	}
	if fresh, err := s.MarkSeen(ctx, "env_w7_inter", "interactive", testNow); err != nil || fresh {
		t.Fatalf("migrated interactive envelope lost: fresh=%v err=%v", fresh, err)
	}

	// Invariant 3: All expected indexes exist in sqlite_master.
	wantIndexes := []string{
		"requests_pending_expiry",
		"audit_request",
		"audit_execution",
		"audit_created",
		"envelopes_received_at",
		"published_reports_thread_lookup",
	}
	rows, err := s.db.QueryContext(ctx, "SELECT name FROM sqlite_master WHERE type = 'index'")
	if err != nil {
		t.Fatalf("query sqlite_master indexes: %v", err)
	}
	gotIndexes := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan index: %v", err)
		}
		gotIndexes[name] = true
	}
	_ = rows.Close()
	for _, idx := range wantIndexes {
		if !gotIndexes[idx] {
			t.Errorf("missing expected index %q after 0003 upgrade", idx)
		}
	}

	// Invariant 4: audit_no_update and audit_no_delete triggers still fire.
	if _, err := s.db.ExecContext(ctx, "UPDATE audit SET question = 'tampered' WHERE request_id = 'req_done_w7'"); err == nil {
		t.Fatal("audit UPDATE succeeded after 0003 upgrade; audit_no_update trigger broken")
	}
	if _, err := s.db.ExecContext(ctx, "DELETE FROM audit WHERE request_id = 'req_done_w7'"); err == nil {
		t.Fatal("audit DELETE succeeded after 0003 upgrade; audit_no_delete trigger broken")
	}

	// Invariant 5: PRAGMA foreign_key_check returns 0 rows.
	fkRows, err := s.db.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		t.Fatalf("PRAGMA foreign_key_check: %v", err)
	}
	defer fkRows.Close()
	if fkRows.Next() {
		t.Fatal("PRAGMA foreign_key_check returned violations after 0003 upgrade")
	}

	// Post-upgrade: new events_api envelope and published_reports referencing migrated request work.
	if fresh, err := s.MarkSeen(ctx, "event:Ev999", "events_api", testNow); err != nil || !fresh {
		t.Fatalf("post-upgrade events_api MarkSeen = (%v, %v), want (true, nil)", fresh, err)
	}
	if _, err := s.SavePublishedReport(ctx, NewPublishedReport{
		RequestID: "req_done_w7",
		ChannelID: "C1",
		MessageTS: "1700000100.000001",
		SlackUser: "U100",
		Question:  "Toplam sipariş?",
		SQL:       artDone.SQL,
		Columns:   []string{"count"},
		Tables:    []string{"orders"},
		RowCount:  1,
	}, testNow); err != nil {
		t.Fatalf("post-upgrade SavePublishedReport: %v", err)
	}
}

func TestRecentPublishedReportsForThreadChronologicalAndIsolated(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	saveTurn := func(ch, rootTS, msgTS, q, sql string, tables []string) {
		req, err := s.Create(ctx, NewRequest{
			SlackUser:     "U1",
			Question:      q,
			ChannelID:     ch,
			ThreadTS:      rootTS,
			SourceSurface: SourceSurfaceMention,
		}, testNow)
		if err != nil {
			t.Fatalf("Create(%s): %v", q, err)
		}
		if _, err := s.SavePublishedReport(ctx, NewPublishedReport{
			RequestID:    req.ID,
			ChannelID:    ch,
			RootThreadTS: rootTS,
			MessageTS:    msgTS,
			SlackUser:    "U1",
			Question:     q,
			SQL:          sql,
			Columns:      []string{"val"},
			Tables:       tables,
			RowCount:     3,
		}, testNow); err != nil {
			t.Fatalf("SavePublishedReport(%s): %v", q, err)
		}
	}

	// 4 turns in thread T1, plus 1 turn in another thread T2 and another channel C2.
	saveTurn("C1", "1700000001.000001", "1700000001.000001", "Tur 1", "SELECT 1 FROM orders", []string{"orders"})
	saveTurn("C1", "1700000001.000001", "1700000002.000001", "Tur 2", "SELECT 2 FROM orders", []string{"orders", "products"})
	saveTurn("C1", "1700000099.000001", "1700000099.000001", "Diğer Thread", "SELECT 9 FROM customers", []string{"customers"})
	saveTurn("C2", "1700000001.000001", "1700000003.000001", "Diğer Kanal", "SELECT 8 FROM customers", []string{"customers"})
	saveTurn("C1", "1700000001.000001", "1700000004.000001", "Tur 3", "SELECT 3 FROM orders", []string{"order_items", "orders", "products"})
	saveTurn("C1", "1700000001.000001", "1700000005.000001", "Tur 4", "SELECT 4 FROM orders", []string{"customers", "order_items", "orders", "products"})

	got, err := s.RecentPublishedReportsForThread(ctx, "C1", "1700000001.000001", 3)
	if err != nil {
		t.Fatalf("RecentPublishedReportsForThread: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("len = %d, want 3", len(got))
	}
	// Must be chronological (oldest -> newest): Tur 2, Tur 3, Tur 4 (no leakage from T2 or C2).
	wantQuestions := []string{"Tur 2", "Tur 3", "Tur 4"}
	for i, want := range wantQuestions {
		if got[i].Question != want {
			t.Errorf("got[%d].Question = %q, want %q", i, got[i].Question, want)
		}
	}
	if len(got[2].Tables) != 4 || got[2].Tables[0] != "customers" {
		t.Errorf("got[2].Tables = %v, want 4 tables starting with customers", got[2].Tables)
	}
}

func TestArtifactRewriteContextPersistsWithoutChangingHash(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	base := Artifact{Kind: "query", Tool: "postgres.query", SQL: "SELECT id FROM orders"}
	withRW := Artifact{
		Kind:               "query",
		Tool:               "postgres.query",
		SQL:                "SELECT id FROM orders",
		Tables:             []string{"orders"},
		TimeSeriesEligible: true,
		RewriteContext: &RewriteContext{
			IsFollowup:      true,
			IsDiagnostic:    true,
			StandaloneQuery: "2025 Ocak en çok satan 5 ürünün şehre göre kırılımı",
			Keywords:        []string{"şehir", "müşteri"},
		},
	}
	if base.Hash() != withRW.Hash() {
		t.Fatalf("RewriteContext changed Artifact.Hash(): %s vs %s", base.Hash(), withRW.Hash())
	}

	req, err := s.Create(ctx, NewRequest{SlackUser: "U1", Question: "bunu şehre göre böl"}, testNow)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := s.SetPending(ctx, req.ID, withRW, testNow.Add(time.Hour), testNow); err != nil {
		t.Fatalf("SetPending: %v", err)
	}
	got, err := s.Get(ctx, req.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Artifact == nil || got.Artifact.RewriteContext == nil {
		t.Fatalf("RewriteContext lost on SQLite roundtrip: %+v", got.Artifact)
	}
	if !got.Artifact.TimeSeriesEligible ||
		!got.Artifact.RewriteContext.IsFollowup ||
		!got.Artifact.RewriteContext.IsDiagnostic ||
		got.Artifact.RewriteContext.StandaloneQuery != withRW.RewriteContext.StandaloneQuery ||
		len(got.Artifact.RewriteContext.Keywords) != 2 {
		t.Fatalf("unexpected RewriteContext after Get: %+v", got.Artifact.RewriteContext)
	}
}
