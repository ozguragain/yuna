package store

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestClampPageLimit(t *testing.T) {
	cases := []struct {
		in, want int
	}{
		{-10, DefaultPageLimit},
		{0, DefaultPageLimit},
		{1, 1},
		{25, 25},
		{100, MaxPageLimit},
		{101, MaxPageLimit},
		{500, MaxPageLimit},
	}
	for _, tc := range cases {
		if got := ClampPageLimit(tc.in); got != tc.want {
			t.Errorf("ClampPageLimit(%d) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestAdminSummaryAndListAuditFilters(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	// 1) Approved + executed successfully, with PII redacted from mention surface.
	r1, err := s.Create(ctx, NewRequest{
		SlackUser:      "U_ALICE",
		Question:       "[REDACTED_EMAIL] sipariş toplamı?",
		ChannelID:      "C_SALES",
		ThreadTS:       "1700000001.000100",
		SourceSurface:  SourceSurfaceMention,
		ActorRole:      "member",
		PIIMaskedCount: 2,
	}, testNow)
	if err != nil {
		t.Fatalf("Create r1: %v", err)
	}
	if err := s.SetPending(ctx, r1.ID, testArtifact("SELECT COUNT(*) FROM orders"), testNow.Add(15*time.Minute), testNow); err != nil {
		t.Fatalf("SetPending r1: %v", err)
	}
	if _, err := s.Claim(ctx, r1.ID, testNow.Add(time.Minute)); err != nil {
		t.Fatalf("Claim r1: %v", err)
	}
	if err := s.Complete(ctx, r1.ID, Execution{Duration: 40 * time.Millisecond, RowCount: 1}, testNow.Add(2*time.Minute)); err != nil {
		t.Fatalf("Complete r1: %v", err)
	}
	if _, err := s.SavePublishedReport(ctx, NewPublishedReport{
		RequestID:    r1.ID,
		ChannelID:    "C_SALES",
		RootThreadTS: "1700000001.000100",
		MessageTS:    "1700000002.000200",
		SlackUser:    "U_ALICE",
		Question:     r1.Question,
		SQL:          "SELECT COUNT(*) FROM orders",
		Columns:      []string{"count"},
		Tables:       []string{"orders"},
		RowCount:     1,
	}, testNow.Add(2*time.Minute)); err != nil {
		t.Fatalf("SavePublishedReport r1: %v", err)
	}

	// 2) Rejected request.
	r2, err := s.Create(ctx, NewRequest{
		SlackUser:     "U_BOB",
		Question:      "iptal edilen siparişler",
		ChannelID:     "C_OPS",
		SourceSurface: SourceSurfaceSlashQuery,
	}, testNow.Add(3*time.Minute))
	if err != nil {
		t.Fatalf("Create r2: %v", err)
	}
	if err := s.SetPending(ctx, r2.ID, testArtifact("SELECT * FROM orders WHERE status = 'cancelled'"), testNow.Add(20*time.Minute), testNow.Add(3*time.Minute)); err != nil {
		t.Fatalf("SetPending r2: %v", err)
	}
	if err := s.Reject(ctx, r2.ID, testNow.Add(4*time.Minute)); err != nil {
		t.Fatalf("Reject r2: %v", err)
	}

	// 3) Failed execution request (error recorded in audit).
	r3, err := s.Create(ctx, NewRequest{
		SlackUser:     "U_ALICE",
		Question:      "bozuk sorgu",
		ChannelID:     "C_SALES",
		SourceSurface: SourceSurfaceSlashQuery,
	}, testNow.Add(5*time.Minute))
	if err != nil {
		t.Fatalf("Create r3: %v", err)
	}
	if err := s.SetPending(ctx, r3.ID, testArtifact("SELECT bad_col FROM orders"), testNow.Add(25*time.Minute), testNow.Add(5*time.Minute)); err != nil {
		t.Fatalf("SetPending r3: %v", err)
	}
	if _, err := s.Claim(ctx, r3.ID, testNow.Add(6*time.Minute)); err != nil {
		t.Fatalf("Claim r3: %v", err)
	}
	if err := s.FailExecution(ctx, r3.ID, Execution{Duration: 20 * time.Millisecond, Err: "column bad_col does not exist"}, testNow.Add(7*time.Minute)); err != nil {
		t.Fatalf("FailExecution r3: %v", err)
	}

	// SummaryStats assertions.
	sum, err := s.SummaryStats(ctx)
	if err != nil {
		t.Fatalf("SummaryStats: %v", err)
	}
	if sum.SchemaVersion != 3 {
		t.Errorf("SchemaVersion = %d, want 3", sum.SchemaVersion)
	}
	if sum.TotalRequests != 3 {
		t.Errorf("TotalRequests = %d, want 3", sum.TotalRequests)
	}
	if sum.RequestsByStatus[string(StatusDone)] != 1 || sum.RequestsByStatus[string(StatusRejected)] != 1 || sum.RequestsByStatus[string(StatusFailed)] != 1 {
		t.Errorf("RequestsByStatus = %+v", sum.RequestsByStatus)
	}
	if sum.TotalAuditEntries != 3 {
		t.Errorf("TotalAuditEntries = %d, want 3", sum.TotalAuditEntries)
	}
	if sum.AuditByVerdict[string(VerdictApproved)] != 2 || sum.AuditByVerdict[string(VerdictRejected)] != 1 {
		t.Errorf("AuditByVerdict = %+v", sum.AuditByVerdict)
	}
	if sum.TotalPIIMasked != 2 || sum.RequestsWithPII != 1 {
		t.Errorf("PII stats = total:%d reqs:%d, want 2 / 1", sum.TotalPIIMasked, sum.RequestsWithPII)
	}
	if sum.ExecutionErrorCount != 1 {
		t.Errorf("ExecutionErrorCount = %d, want 1", sum.ExecutionErrorCount)
	}
	if sum.AvgExecutionMS != 30 {
		t.Errorf("AvgExecutionMS = %v, want 30", sum.AvgExecutionMS)
	}
	if sum.TotalPublishedReports != 1 {
		t.Errorf("TotalPublishedReports = %d, want 1", sum.TotalPublishedReports)
	}

	// ListAudit newest-first + enriched fields.
	all, total, err := s.ListAudit(ctx, AuditFilter{})
	if err != nil {
		t.Fatalf("ListAudit all: %v", err)
	}
	if total != 3 || len(all) != 3 {
		t.Fatalf("ListAudit all = %d/%d, want 3/3", len(all), total)
	}
	if all[0].RequestID != r3.ID || all[1].RequestID != r2.ID || all[2].RequestID != r1.ID {
		t.Fatalf("order mismatch: got [%s, %s, %s]", all[0].RequestID, all[1].RequestID, all[2].RequestID)
	}
	if all[2].SourceSurface != SourceSurfaceMention || all[2].PIIMaskedCount != 2 || all[2].ChannelID != "C_SALES" {
		t.Errorf("enriched r1 = %+v", all[2])
	}
	if all[1].DurationMS != nil || all[1].RowCount != nil {
		t.Errorf("approval audit should have nil duration/rowcount, got %+v", all[1])
	}
	if all[2].DurationMS == nil || *all[2].DurationMS != 40 || all[2].RowCount == nil || *all[2].RowCount != 1 {
		t.Errorf("execution audit r1 duration/rowcount = %+v", all[2])
	}

	// Filter: only_errors
	errsOnly, errTotal, err := s.ListAudit(ctx, AuditFilter{OnlyErrors: true})
	if err != nil || errTotal != 1 || len(errsOnly) != 1 || errsOnly[0].RequestID != r3.ID {
		t.Fatalf("OnlyErrors = %d/%d err=%v", len(errsOnly), errTotal, err)
	}

	// Filter: only_pii
	piiOnly, piiTotal, err := s.ListAudit(ctx, AuditFilter{OnlyPII: true})
	if err != nil || piiTotal != 1 || len(piiOnly) != 1 || piiOnly[0].RequestID != r1.ID {
		t.Fatalf("OnlyPII = %d/%d err=%v", len(piiOnly), piiTotal, err)
	}

	// Filter: verdict + slack_user + kind
	bobRej, bobTotal, err := s.ListAudit(ctx, AuditFilter{Verdict: "rejected", Kind: "approval", SlackUser: "U_BOB"})
	if err != nil || bobTotal != 1 || len(bobRej) != 1 || bobRej[0].RequestID != r2.ID {
		t.Fatalf("bob rejected = %d/%d err=%v", len(bobRej), bobTotal, err)
	}

	// Invalid filter values fail cleanly.
	if _, _, err := s.ListAudit(ctx, AuditFilter{Verdict: "bogus"}); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("invalid verdict err = %v, want ErrInvalidArgument", err)
	}
	if _, _, err := s.ListAudit(ctx, AuditFilter{Kind: "bogus"}); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("invalid kind err = %v, want ErrInvalidArgument", err)
	}

	// Append-only trigger must remain intact.
	if _, err := s.db.ExecContext(ctx, `DELETE FROM audit WHERE id = ?`, all[0].ID); err == nil {
		t.Fatal("expected append-only trigger to block DELETE on audit")
	}
}

func TestAdminHardPaginationLimit100(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	// Insert 105 audit entries + 105 published reports to prove hard clamping at 100.
	const totalItems = 105
	for i := 0; i < totalItems; i++ {
		ts := testNow.Add(time.Duration(i) * time.Second)
		req, err := s.Create(ctx, NewRequest{
			SlackUser: "U_BULK",
			Question:  fmt.Sprintf("soru %d", i),
			ChannelID: "C_BULK",
		}, ts)
		if err != nil {
			t.Fatalf("Create %d: %v", i, err)
		}
		if err := s.SetPending(ctx, req.ID, testArtifact("SELECT 1"), ts.Add(time.Hour), ts); err != nil {
			t.Fatalf("SetPending %d: %v", i, err)
		}
		if _, err := s.Claim(ctx, req.ID, ts); err != nil {
			t.Fatalf("Claim %d: %v", i, err)
		}
		if err := s.Complete(ctx, req.ID, Execution{Duration: time.Millisecond, RowCount: 1}, ts); err != nil {
			t.Fatalf("Complete %d: %v", i, err)
		}
		if _, err := s.SavePublishedReport(ctx, NewPublishedReport{
			RequestID:    req.ID,
			ChannelID:    "C_BULK",
			RootThreadTS: fmt.Sprintf("1700000%03d.000001", i),
			MessageTS:    fmt.Sprintf("1700000%03d.000001", i),
			SlackUser:    "U_BULK",
			Question:     req.Question,
			SQL:          "SELECT 1",
			Columns:      []string{"one"},
			Tables:       []string{"orders"},
			RowCount:     1,
		}, ts); err != nil {
			t.Fatalf("SavePublishedReport %d: %v", i, err)
		}
	}

	// Default limit (0 -> 50).
	defAudit, auditTotal, err := s.ListAudit(ctx, AuditFilter{Limit: 0})
	if err != nil {
		t.Fatalf("ListAudit default: %v", err)
	}
	if auditTotal != totalItems || len(defAudit) != DefaultPageLimit {
		t.Fatalf("ListAudit default = %d/%d, want %d/%d", len(defAudit), auditTotal, DefaultPageLimit, totalItems)
	}

	// Hard max limit (500 -> 100).
	maxAudit, auditTotal, err := s.ListAudit(ctx, AuditFilter{Limit: 500})
	if err != nil {
		t.Fatalf("ListAudit max: %v", err)
	}
	if auditTotal != totalItems || len(maxAudit) != MaxPageLimit {
		t.Fatalf("ListAudit max = %d/%d, want %d/%d", len(maxAudit), auditTotal, MaxPageLimit, totalItems)
	}

	// Second page with offset 100 -> 5 remaining items.
	page2, _, err := s.ListAudit(ctx, AuditFilter{Limit: 50, Offset: 100})
	if err != nil {
		t.Fatalf("ListAudit page2: %v", err)
	}
	if len(page2) != 5 {
		t.Fatalf("ListAudit page2 len = %d, want 5", len(page2))
	}

	// Published reports: default 50, max 100, page 2 = 5.
	defPub, pubTotal, err := s.ListPublishedReports(ctx, 0, -5)
	if err != nil {
		t.Fatalf("ListPublishedReports default: %v", err)
	}
	if pubTotal != totalItems || len(defPub) != DefaultPageLimit {
		t.Fatalf("ListPublishedReports default = %d/%d, want %d/%d", len(defPub), pubTotal, DefaultPageLimit, totalItems)
	}
	maxPub, pubTotal, err := s.ListPublishedReports(ctx, 500, 0)
	if err != nil {
		t.Fatalf("ListPublishedReports max: %v", err)
	}
	if pubTotal != totalItems || len(maxPub) != MaxPageLimit {
		t.Fatalf("ListPublishedReports max = %d/%d, want %d/%d", len(maxPub), pubTotal, MaxPageLimit, totalItems)
	}
	pubPage2, _, err := s.ListPublishedReports(ctx, 50, 100)
	if err != nil {
		t.Fatalf("ListPublishedReports page2: %v", err)
	}
	if len(pubPage2) != 5 {
		t.Fatalf("ListPublishedReports page2 len = %d, want 5", len(pubPage2))
	}
}
