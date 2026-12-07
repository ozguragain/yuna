package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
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
	if version != 2 {
		t.Fatalf("user_version = %d, want 2", version)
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
	if got.Artifact == nil || *got.Artifact != a {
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
	if got.Status != StatusPendingApproval || got.Artifact == nil || *got.Artifact != a {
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
	if version != 2 {
		t.Fatalf("user_version = %d, want 2", version)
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
	if _, err := s.db.ExecContext(ctx, "PRAGMA user_version = 3"); err != nil {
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
		got.Artifact == nil || *got.Artifact != next || got.ArgsHash != next.Hash() ||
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
}
