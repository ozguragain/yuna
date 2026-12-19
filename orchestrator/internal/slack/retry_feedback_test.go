package slack

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/ozguragain/yuna/orchestrator/internal/ai"
	"github.com/ozguragain/yuna/orchestrator/internal/dbexec"
	"github.com/ozguragain/yuna/orchestrator/internal/store"
)

type stubFeedback struct {
	mu    sync.Mutex
	calls []ai.FeedbackRequest
	fn    func(context.Context, ai.FeedbackRequest) (ai.FeedbackResponse, error)
}

func (f *stubFeedback) Feedback(ctx context.Context, req ai.FeedbackRequest) (ai.FeedbackResponse, error) {
	f.mu.Lock()
	f.calls = append(f.calls, req)
	fn := f.fn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return ai.FeedbackResponse{Stored: true, ExampleID: "ex_fb0123456789ab"}, nil
}

func (f *stubFeedback) snapshot() []ai.FeedbackRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]ai.FeedbackRequest, len(f.calls))
	copy(out, f.calls)
	return out
}

func TestFeedbackSentOnApproveChannelPrivateAndReject(t *testing.T) {
	cases := []struct {
		name        string
		actionID    string
		question    string
		wantQ       string
		wantVerdict string
		wantExec    bool
	}{
		{
			name:        "channel approve sends redacted question and execution counts",
			actionID:    ActionApproveChannel,
			question:    "ali@ornek.com müşterisinin siparişleri?",
			wantQ:       "[REDACTED_EMAIL] müşterisinin siparişleri?",
			wantVerdict: "approved",
			wantExec:    true,
		},
		{
			name:        "private approve sends approved feedback",
			actionID:    ActionApprovePrivate,
			question:    "En çok satan 5 ürün?",
			wantQ:       "En çok satan 5 ürün?",
			wantVerdict: "approved",
			wantExec:    true,
		},
		{
			name:        "reject sends rejected feedback without execution",
			actionID:    ActionReject,
			question:    "Tüm siparişler?",
			wantQ:       "Tüm siparişler?",
			wantVerdict: "rejected",
			wantExec:    false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeSlack(t)
			c := newTestConn(t, f)
			st, dbPath := openTestStore(t)

			const sqlText = "SELECT id, total_amount FROM orders LIMIT 5"
			exec := &stubExecutor{
				execFn: func(context.Context, dbexec.Artifact) (dbexec.Result, error) {
					return dbexec.Result{
						Columns:  []string{"id", "total_amount"},
						Rows:     [][]string{{"1", "100"}, {"2", "200"}, {"3", "300"}, {"4", "400"}, {"5", "500"}},
						RowCount: 5,
						Duration: 27 * time.Millisecond,
					}, nil
				},
			}
			fb := &stubFeedback{}
			h := NewHandler(st, fixedGenerator(sqlText), NewSender(f.client()), 30*time.Second)
			h.SetExecutor(exec, 20*time.Second)
			h.SetFeedback(fb)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			startConn(ctx, c, h.Bind(c))
			waitFor(t, 2*time.Second, func() bool { return c.Snapshot().Hello == 1 })

			f.sendSlashCommand(t, "env_fb_slash", 0, "C1", "U1", tc.question)
			_ = f.nextAck(t, 2*time.Second)
			_ = f.nextResponse(t, 2*time.Second) // approval card
			h.Wait()

			reqID := requestIDs(t, dbPath)[0]
			f.sendBlockAction(t, "env_fb_act", 0, "C1", "1700000000.000001", "U1", tc.actionID, reqID)
			_ = f.nextAck(t, 2*time.Second)
			switch tc.actionID {
			case ActionApproveChannel:
				_ = f.nextResponse(t, 2*time.Second) // executing
				_ = f.nextPost(t, 2*time.Second)     // channel result
				_ = f.nextResponse(t, 2*time.Second) // delete_original
			case ActionApprovePrivate:
				_ = f.nextResponse(t, 2*time.Second) // executing
				_ = f.nextResponse(t, 2*time.Second) // private result
			case ActionReject:
				_ = f.nextResponse(t, 2*time.Second) // rejected card
			}
			h.Wait()

			calls := fb.snapshot()
			if len(calls) != 1 {
				t.Fatalf("feedback calls = %d, want 1", len(calls))
			}
			got := calls[0]
			if got.Verdict != tc.wantVerdict || got.Question != tc.wantQ || got.SQL != sqlText || got.Locale != "auto" {
				t.Fatalf("feedback payload = %+v", got)
			}
			if tc.wantExec {
				if got.Execution == nil || !got.Execution.Success || got.Execution.RowCount != 5 || got.Execution.DurationMS != 27 {
					t.Fatalf("feedback execution = %+v, want success=true row_count=5 duration_ms=27", got.Execution)
				}
			} else if got.Execution != nil {
				t.Fatalf("rejected feedback must have nil execution, got %+v", got.Execution)
			}
		})
	}
}

func TestFeedbackFailureDoesNotBreakResultDeliveryOrDoneState(t *testing.T) {
	f := newFakeSlack(t)
	c := newTestConn(t, f)
	st, dbPath := openTestStore(t)

	exec := &stubExecutor{}
	fb := &stubFeedback{
		fn: func(context.Context, ai.FeedbackRequest) (ai.FeedbackResponse, error) {
			return ai.FeedbackResponse{}, &ai.APIError{Code: "LLM_UNAVAILABLE", Status: 503, Message: "down"}
		},
	}
	h := NewHandler(st, fixedGenerator("SELECT id FROM orders"), NewSender(f.client()), 30*time.Second)
	h.SetExecutor(exec, 20*time.Second)
	h.SetFeedback(fb)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startConn(ctx, c, h.Bind(c))
	waitFor(t, 2*time.Second, func() bool { return c.Snapshot().Hello == 1 })

	f.sendSlashCommand(t, "env_fberr_slash", 0, "C1", "U1", "Siparişler?")
	_ = f.nextAck(t, 2*time.Second)
	_ = f.nextResponse(t, 2*time.Second)
	h.Wait()

	reqID := requestIDs(t, dbPath)[0]
	f.sendBlockAction(t, "env_fberr_act", 0, "C1", "1700000000.000001", "U1", ActionApproveChannel, reqID)
	_ = f.nextAck(t, 2*time.Second)
	_ = f.nextResponse(t, 2*time.Second) // executing
	chanPost := f.nextPost(t, 2*time.Second)
	delResp := f.nextResponse(t, 2*time.Second)
	h.Wait()

	if !strings.Contains(string(chanPost.Blocks), "Gömlek") || !delResp.DeleteOriginal {
		t.Fatalf("channel result or ephemeral delete broken when feedback fails")
	}
	if len(fb.snapshot()) != 1 {
		t.Fatalf("feedback calls = %d, want 1", len(fb.snapshot()))
	}
	req, _ := st.Get(ctx, reqID)
	if req.Status != store.StatusDone {
		t.Fatalf("status = %s, want DONE despite feedback error", req.Status)
	}
}

func TestPreviewRetryHappyPathNonRetryableAndCap(t *testing.T) {
	t.Run("retryable preview error auto-fixes silently on second attempt", func(t *testing.T) {
		f := newFakeSlack(t)
		c := newTestConn(t, f)
		st, dbPath := openTestStore(t)

		var genMu sync.Mutex
		var genReqs []ai.Request
		gen := &stubGenerator{
			fn: func(_ context.Context, req ai.Request) (ai.Response, error) {
				genMu.Lock()
				genReqs = append(genReqs, req)
				call := len(genReqs)
				genMu.Unlock()
				if call == 1 {
					return ai.Response{
						RequestID: req.RequestID,
						SQL:       "SELECT bad_col FROM orders",
						Model:     ai.Model{Provider: "external_api", Name: "nemotron-3.5"},
						LatencyMS: 800,
					}, nil
				}
				return ai.Response{
					RequestID:     req.RequestID,
					SQL:           "SELECT id FROM orders",
					Explanation:   "Düzeltilmiş sorgu.",
					RetryThinking: true,
					Model:         ai.Model{Provider: "external_api", Name: "nemotron-3.5"},
					LatencyMS:     1900,
				}, nil
			},
		}

		exec := &stubExecutor{
			previewFn: func(_ context.Context, a dbexec.Artifact) (dbexec.Preview, error) {
				if strings.Contains(a.SQL, "bad_col") {
					return dbexec.Preview{}, &pgconn.PgError{Code: "42703", Message: `column "bad_col" does not exist`}
				}
				return dbexec.Preview{PlanRows: 10, EstCost: 8.5}, nil
			},
		}

		h := NewHandler(st, gen, NewSender(f.client()), 30*time.Second)
		h.SetExecutor(exec, 20*time.Second)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		startConn(ctx, c, h.Bind(c))
		waitFor(t, 2*time.Second, func() bool { return c.Snapshot().Hello == 1 })

		f.sendSlashCommand(t, "env_prev_ok", 0, "C1", "U1", "Sipariş numaraları?")
		_ = f.nextAck(t, 2*time.Second)
		card := f.nextResponse(t, 2*time.Second)
		h.Wait()

		genMu.Lock()
		defer genMu.Unlock()
		if len(genReqs) != 2 {
			t.Fatalf("generate calls = %d, want 2", len(genReqs))
		}
		if genReqs[0].PreviousAttempt != nil {
			t.Fatalf("first generate should not carry previous_attempt")
		}
		if genReqs[1].PreviousAttempt == nil || genReqs[1].PreviousAttempt.SQL != "SELECT bad_col FROM orders" || !strings.Contains(genReqs[1].PreviousAttempt.Error, "PostgreSQL 42703") {
			t.Fatalf("second generate previous_attempt = %+v", genReqs[1].PreviousAttempt)
		}
		if exec.previewCount() != 2 {
			t.Fatalf("preview calls = %d, want 2", exec.previewCount())
		}

		wire := string(card.Blocks)
		for _, want := range []string{"SELECT id FROM orders", "1 otomatik düzeltme", ActionApproveChannel} {
			if !strings.Contains(wire, want) {
				t.Errorf("auto-fixed approval card missing %q:\n%s", want, wire)
			}
		}
		reqID := requestIDs(t, dbPath)[0]
		req, _ := st.Get(ctx, reqID)
		if req.Status != store.StatusPendingApproval || req.Artifact == nil || req.Artifact.SQL != "SELECT id FROM orders" {
			t.Fatalf("stored request = %+v, want PENDING_APPROVAL with repaired SQL", req)
		}
	})

	t.Run("non-retryable 42501 preview error never retries", func(t *testing.T) {
		f := newFakeSlack(t)
		c := newTestConn(t, f)
		st, dbPath := openTestStore(t)

		var genCalls int
		gen := &stubGenerator{
			fn: func(_ context.Context, req ai.Request) (ai.Response, error) {
				genCalls++
				return ai.Response{RequestID: req.RequestID, SQL: "SELECT * FROM public.employees"}, nil
			},
		}
		exec := &stubExecutor{
			previewFn: func(context.Context, dbexec.Artifact) (dbexec.Preview, error) {
				return dbexec.Preview{}, &pgconn.PgError{Code: "42501", Message: "permission denied"}
			},
		}

		h := NewHandler(st, gen, NewSender(f.client()), 30*time.Second)
		h.SetExecutor(exec, 20*time.Second)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		startConn(ctx, c, h.Bind(c))
		waitFor(t, 2*time.Second, func() bool { return c.Snapshot().Hello == 1 })

		f.sendSlashCommand(t, "env_prev_42501", 0, "C1", "U1", "Maaşlar?")
		_ = f.nextAck(t, 2*time.Second)
		notice := f.nextResponse(t, 2*time.Second)
		h.Wait()

		if genCalls != 1 || exec.previewCount() != 1 {
			t.Fatalf("genCalls=%d previewCalls=%d, want 1/1 (no retry on 42501)", genCalls, exec.previewCount())
		}
		if !strings.Contains(notice.Text, "Yetki hatası") {
			t.Errorf("notice = %q, want Yetki hatası", notice.Text)
		}
		req, _ := st.Get(ctx, requestIDs(t, dbPath)[0])
		if req.Status != store.StatusFailed {
			t.Fatalf("status = %s, want FAILED", req.Status)
		}
	})

	t.Run("preview retry is capped at one retry when second preview also fails", func(t *testing.T) {
		f := newFakeSlack(t)
		c := newTestConn(t, f)
		st, dbPath := openTestStore(t)

		var genCalls int
		gen := &stubGenerator{
			fn: func(_ context.Context, req ai.Request) (ai.Response, error) {
				genCalls++
				return ai.Response{RequestID: req.RequestID, SQL: "SELECT still_bad FROM orders"}, nil
			},
		}
		exec := &stubExecutor{
			previewFn: func(context.Context, dbexec.Artifact) (dbexec.Preview, error) {
				return dbexec.Preview{}, &pgconn.PgError{Code: "42703", Message: `column "still_bad" does not exist`}
			},
		}

		h := NewHandler(st, gen, NewSender(f.client()), 30*time.Second)
		h.SetExecutor(exec, 20*time.Second)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		startConn(ctx, c, h.Bind(c))
		waitFor(t, 2*time.Second, func() bool { return c.Snapshot().Hello == 1 })

		f.sendSlashCommand(t, "env_prev_cap", 0, "C1", "U1", "Bozuk sorgu?")
		_ = f.nextAck(t, 2*time.Second)
		notice := f.nextResponse(t, 2*time.Second)
		h.Wait()

		if genCalls != 2 || exec.previewCount() != 2 {
			t.Fatalf("genCalls=%d previewCalls=%d, want 2/2 (capped at 1 retry)", genCalls, exec.previewCount())
		}
		if !strings.Contains(notice.Text, "42703") {
			t.Errorf("notice = %q, want 42703 detail", notice.Text)
		}
		req, _ := st.Get(ctx, requestIDs(t, dbPath)[0])
		if req.Status != store.StatusFailed {
			t.Fatalf("status = %s, want FAILED", req.Status)
		}
	})
}

func TestExecuteRetryHappyPathInPlaceDeneme2AndReApproval(t *testing.T) {
	f := newFakeSlack(t)
	c := newTestConn(t, f)
	st, dbPath := openTestStore(t)

	const (
		brokenSQL   = "SELECT SUM(total_amount) / 0 AS oran FROM orders"
		repairedSQL = "SELECT SUM(total_amount) / NULLIF(COUNT(*), 0) AS oran FROM orders"
	)

	var genMu sync.Mutex
	var genReqs []ai.Request
	gen := &stubGenerator{
		fn: func(_ context.Context, req ai.Request) (ai.Response, error) {
			genMu.Lock()
			genReqs = append(genReqs, req)
			call := len(genReqs)
			genMu.Unlock()
			if call == 1 {
				return ai.Response{
					RequestID: req.RequestID,
					SQL:       brokenSQL,
					Model:     ai.Model{Provider: "external_api", Name: "nemotron-3.5"},
					LatencyMS: 700,
				}, nil
			}
			return ai.Response{
				RequestID:     req.RequestID,
				SQL:           repairedSQL,
				Explanation:   "NULLIF ile sıfıra bölme engellendi.",
				RetryThinking: true,
				Model:         ai.Model{Provider: "external_api", Name: "nemotron-3.5"},
				LatencyMS:     2400,
			}, nil
		},
	}

	exec := &stubExecutor{
		execFn: func(_ context.Context, a dbexec.Artifact) (dbexec.Result, error) {
			if a.SQL == brokenSQL {
				return dbexec.Result{}, &pgconn.PgError{Code: "22012", Message: "division by zero"}
			}
			return dbexec.Result{
				Columns:  []string{"oran"},
				Rows:     [][]string{{"125.50"}, {"98.00"}, {"210.25"}},
				RowCount: 3,
				Duration: 19 * time.Millisecond,
			}, nil
		},
	}
	fb := &stubFeedback{}
	h := NewHandler(st, gen, NewSender(f.client()), 30*time.Second)
	h.SetExecutor(exec, 20*time.Second)
	h.SetFeedback(fb)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startConn(ctx, c, h.Bind(c))
	waitFor(t, 2*time.Second, func() bool { return c.Snapshot().Hello == 1 })

	// 1. /query -> Attempt 1 approval card
	f.sendSlashCommand(t, "env_exretry_slash", 0, "C1", "U1", "Sipariş ortalaması?")
	_ = f.nextAck(t, 2*time.Second)
	_ = f.nextResponse(t, 2*time.Second)
	h.Wait()

	reqID := requestIDs(t, dbPath)[0]

	// 2. First approval -> Execute fails with 22012 -> RecordFailure -> in-place "Sorgu Düzeltiliyor" -> Generate -> Preview -> Retry -> in-place Deneme 2/2 card
	f.sendBlockAction(t, "env_exretry_act1", 0, "C1", "1700000000.000001", "U1", ActionApproveChannel, reqID)
	_ = f.nextAck(t, 2*time.Second)
	execCard := f.nextResponse(t, 2*time.Second)
	retryingCard := f.nextResponse(t, 2*time.Second)
	deneme2Card := f.nextResponse(t, 2*time.Second)
	h.Wait()

	if !execCard.ReplaceOriginal || !strings.Contains(string(execCard.Blocks), "Sorgu Çalıştırılıyor") {
		t.Fatalf("expected executing card first: %+v", execCard)
	}
	if !retryingCard.ReplaceOriginal || !strings.Contains(string(retryingCard.Blocks), "Sorgu Düzeltiliyor") {
		t.Fatalf("expected in-place retrying card: %+v", retryingCard)
	}
	if !deneme2Card.ReplaceOriginal {
		t.Fatalf("Deneme 2/2 card must replace ephemeral card in place (replace_original=true)")
	}
	wire2 := string(deneme2Card.Blocks)
	for _, want := range []string{
		"Sorgu Onayı (Deneme 2/2)",
		"Önceki deneme hatası:",
		"division by zero",
		"NULLIF",
		"yuna_approval_actions_attempt_2",
		ActionApproveChannel,
	} {
		if !strings.Contains(wire2, want) {
			t.Errorf("Deneme 2/2 card missing %q:\n%s", want, wire2)
		}
	}

	// HITL invariant: repaired SQL MUST NOT auto-execute before second approval!
	if exec.execCount() != 1 || f.postCount() != 0 || len(fb.snapshot()) != 0 {
		t.Fatalf("repaired SQL auto-executed or posted before re-approval: exec=%d posts=%d fb=%d",
			exec.execCount(), f.postCount(), len(fb.snapshot()))
	}
	reqMid, _ := st.Get(ctx, reqID)
	if reqMid.Status != store.StatusPendingApproval || reqMid.Attempt != 1 || reqMid.Artifact.SQL != repairedSQL {
		t.Fatalf("mid-retry request = %+v, want PENDING_APPROVAL attempt=1 repaired SQL", reqMid)
	}

	// 3. Second approval -> Execute succeeds -> channel post -> delete ephemeral -> DONE + 2 execution audits + Feedback(approved)
	f.sendBlockAction(t, "env_exretry_act2", 0, "C1", "1700000000.000001", "U1", ActionApproveChannel, reqID)
	_ = f.nextAck(t, 2*time.Second)
	_ = f.nextResponse(t, 2*time.Second) // executing
	chanPost := f.nextPost(t, 2*time.Second)
	delResp := f.nextResponse(t, 2*time.Second)
	h.Wait()

	if !strings.Contains(string(chanPost.Blocks), "125.50") || !delResp.DeleteOriginal {
		t.Fatalf("second attempt result or delete_original failed")
	}
	if exec.execCount() != 2 {
		t.Fatalf("exec calls = %d, want 2", exec.execCount())
	}

	reqDone, _ := st.Get(ctx, reqID)
	if reqDone.Status != store.StatusDone || reqDone.Attempt != 2 {
		t.Fatalf("final request = %+v, want DONE attempt=2", reqDone)
	}
	audits, _ := st.AuditFor(ctx, reqID)
	if len(audits) != 2 {
		t.Fatalf("audits len = %d, want 2 (attempt 1 failure + attempt 2 success): %+v", len(audits), audits)
	}
	if audits[0].Attempt != 1 || !strings.Contains(audits[0].Err, "division by zero") {
		t.Errorf("audit[0] = %+v, want attempt 1 division by zero", audits[0])
	}
	if audits[1].Attempt != 2 || audits[1].Err != "" || audits[1].RowCount != 3 {
		t.Errorf("audit[1] = %+v, want attempt 2 success row_count=3", audits[1])
	}

	fbCalls := fb.snapshot()
	if len(fbCalls) != 1 || fbCalls[0].Verdict != "approved" || fbCalls[0].SQL != repairedSQL || fbCalls[0].Execution.RowCount != 3 {
		t.Fatalf("feedback calls = %+v, want 1 approved call with repaired SQL", fbCalls)
	}
}

func TestExecuteRetryCapNonRetryableAndRetryFailureCleanup(t *testing.T) {
	t.Run("attempt 2 failure stops without a third generation", func(t *testing.T) {
		f := newFakeSlack(t)
		c := newTestConn(t, f)
		st, dbPath := openTestStore(t)

		var genCalls int
		gen := &stubGenerator{
			fn: func(_ context.Context, req ai.Request) (ai.Response, error) {
				genCalls++
				return ai.Response{RequestID: req.RequestID, SQL: "SELECT 1/0"}, nil
			},
		}
		exec := &stubExecutor{
			execFn: func(context.Context, dbexec.Artifact) (dbexec.Result, error) {
				return dbexec.Result{}, &pgconn.PgError{Code: "22012", Message: "division by zero"}
			},
		}
		fb := &stubFeedback{}
		h := NewHandler(st, gen, NewSender(f.client()), 30*time.Second)
		h.SetExecutor(exec, 20*time.Second)
		h.SetFeedback(fb)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		startConn(ctx, c, h.Bind(c))
		waitFor(t, 2*time.Second, func() bool { return c.Snapshot().Hello == 1 })

		f.sendSlashCommand(t, "env_cap_slash", 0, "C1", "U1", "Sıfıra böl")
		_ = f.nextAck(t, 2*time.Second)
		_ = f.nextResponse(t, 2*time.Second)
		h.Wait()

		reqID := requestIDs(t, dbPath)[0]
		// Attempt 1 fails -> retries to Deneme 2/2
		f.sendBlockAction(t, "env_cap_act1", 0, "C1", "1700000000.000001", "U1", ActionApproveChannel, reqID)
		_ = f.nextAck(t, 2*time.Second)
		_ = f.nextResponse(t, 2*time.Second) // executing
		_ = f.nextResponse(t, 2*time.Second) // retrying
		_ = f.nextResponse(t, 2*time.Second) // Deneme 2/2
		h.Wait()

		// Attempt 2 fails -> MUST stop and mark FAILED
		f.sendBlockAction(t, "env_cap_act2", 0, "C1", "1700000000.000001", "U1", ActionApproveChannel, reqID)
		_ = f.nextAck(t, 2*time.Second)
		_ = f.nextResponse(t, 2*time.Second) // executing
		errCard := f.nextResponse(t, 2*time.Second)
		h.Wait()

		if genCalls != 2 || exec.execCount() != 2 || len(fb.snapshot()) != 0 {
			t.Fatalf("gen=%d exec=%d fb=%d, want 2/2/0", genCalls, exec.execCount(), len(fb.snapshot()))
		}
		if !strings.Contains(string(errCard.Blocks), "Sorgu Çalıştırılamadı") {
			t.Fatalf("expected error card on attempt 2 failure:\n%s", string(errCard.Blocks))
		}
		req, _ := st.Get(ctx, reqID)
		if req.Status != store.StatusFailed || req.Attempt != 2 {
			t.Fatalf("final request = %+v, want FAILED attempt=2", req)
		}
		audits, _ := st.AuditFor(ctx, reqID)
		if len(audits) != 2 {
			t.Fatalf("audits len = %d, want 2", len(audits))
		}
	})

	for _, tc := range []struct {
		name string
		err  error
	}{
		{"42501 permission denied never retries", &pgconn.PgError{Code: "42501", Message: "permission denied"}},
		{"25006 read only never retries", &pgconn.PgError{Code: "25006", Message: "read-only transaction"}},
		{"57014 statement timeout never retries", &pgconn.PgError{Code: "57014", Message: "canceling statement due to statement timeout"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeSlack(t)
			c := newTestConn(t, f)
			st, dbPath := openTestStore(t)

			var genCalls int
			gen := &stubGenerator{
				fn: func(_ context.Context, req ai.Request) (ai.Response, error) {
					genCalls++
					return ai.Response{RequestID: req.RequestID, SQL: "SELECT 1"}, nil
				},
			}
			exec := &stubExecutor{
				execFn: func(context.Context, dbexec.Artifact) (dbexec.Result, error) {
					return dbexec.Result{}, tc.err
				},
			}
			h := NewHandler(st, gen, NewSender(f.client()), 30*time.Second)
			h.SetExecutor(exec, 20*time.Second)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			startConn(ctx, c, h.Bind(c))
			waitFor(t, 2*time.Second, func() bool { return c.Snapshot().Hello == 1 })

			f.sendSlashCommand(t, "env_nr_slash", 0, "C1", "U1", "Test")
			_ = f.nextAck(t, 2*time.Second)
			_ = f.nextResponse(t, 2*time.Second)
			h.Wait()

			reqID := requestIDs(t, dbPath)[0]
			f.sendBlockAction(t, "env_nr_act", 0, "C1", "1700000000.000001", "U1", ActionApproveChannel, reqID)
			_ = f.nextAck(t, 2*time.Second)
			_ = f.nextResponse(t, 2*time.Second) // executing
			errCard := f.nextResponse(t, 2*time.Second)
			h.Wait()

			if genCalls != 1 || exec.execCount() != 1 {
				t.Fatalf("gen=%d exec=%d, want 1/1 (no retry)", genCalls, exec.execCount())
			}
			if !strings.Contains(string(errCard.Blocks), "Sorgu Çalıştırılamadı") {
				t.Fatalf("expected error card:\n%s", string(errCard.Blocks))
			}
			req, _ := st.Get(ctx, reqID)
			if req.Status != store.StatusFailed {
				t.Fatalf("status = %s, want FAILED", req.Status)
			}
		})
	}

	t.Run("retry generation failure marks FAILED cleanly without duplicate audit", func(t *testing.T) {
		f := newFakeSlack(t)
		c := newTestConn(t, f)
		st, dbPath := openTestStore(t)

		var genCalls int
		gen := &stubGenerator{
			fn: func(_ context.Context, req ai.Request) (ai.Response, error) {
				genCalls++
				if genCalls == 1 {
					return ai.Response{RequestID: req.RequestID, SQL: "SELECT 1/0"}, nil
				}
				return ai.Response{}, errors.New("ai-engine 503")
			},
		}
		exec := &stubExecutor{
			execFn: func(context.Context, dbexec.Artifact) (dbexec.Result, error) {
				return dbexec.Result{}, &pgconn.PgError{Code: "22012", Message: "division by zero"}
			},
		}
		fb := &stubFeedback{}
		h := NewHandler(st, gen, NewSender(f.client()), 30*time.Second)
		h.SetExecutor(exec, 20*time.Second)
		h.SetFeedback(fb)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		startConn(ctx, c, h.Bind(c))
		waitFor(t, 2*time.Second, func() bool { return c.Snapshot().Hello == 1 })

		f.sendSlashCommand(t, "env_rfail_slash", 0, "C1", "U1", "Sıfıra böl")
		_ = f.nextAck(t, 2*time.Second)
		_ = f.nextResponse(t, 2*time.Second)
		h.Wait()

		reqID := requestIDs(t, dbPath)[0]
		f.sendBlockAction(t, "env_rfail_act", 0, "C1", "1700000000.000001", "U1", ActionApproveChannel, reqID)
		_ = f.nextAck(t, 2*time.Second)
		_ = f.nextResponse(t, 2*time.Second) // executing
		_ = f.nextResponse(t, 2*time.Second) // retrying
		errCard := f.nextResponse(t, 2*time.Second)
		h.Wait()

		if !strings.Contains(string(errCard.Blocks), "Sorgu Çalıştırılamadı") {
			t.Fatalf("expected error card:\n%s", string(errCard.Blocks))
		}
		if len(fb.snapshot()) != 0 {
			t.Fatalf("feedback calls = %d, want 0 on failed retry", len(fb.snapshot()))
		}
		req, _ := st.Get(ctx, reqID)
		if req.Status != store.StatusFailed {
			t.Fatalf("status = %s, want FAILED", req.Status)
		}
		audits, _ := st.AuditFor(ctx, reqID)
		if len(audits) != 1 || audits[0].Attempt != 1 {
			t.Fatalf("audits = %+v, want 1 execution audit for attempt 1", audits)
		}
	})

	t.Run("retry preview failure marks FAILED cleanly without duplicate audit", func(t *testing.T) {
		f := newFakeSlack(t)
		c := newTestConn(t, f)
		st, dbPath := openTestStore(t)

		var genCalls int
		gen := &stubGenerator{
			fn: func(_ context.Context, req ai.Request) (ai.Response, error) {
				genCalls++
				if genCalls == 1 {
					return ai.Response{RequestID: req.RequestID, SQL: "SELECT 1/0"}, nil
				}
				return ai.Response{RequestID: req.RequestID, SQL: "SELECT nope_col FROM orders"}, nil
			},
		}
		exec := &stubExecutor{
			previewFn: func(_ context.Context, a dbexec.Artifact) (dbexec.Preview, error) {
				if strings.Contains(a.SQL, "nope_col") {
					return dbexec.Preview{}, &pgconn.PgError{Code: "42703", Message: `column "nope_col" does not exist`}
				}
				return dbexec.Preview{PlanRows: 1, EstCost: 1.0}, nil
			},
			execFn: func(context.Context, dbexec.Artifact) (dbexec.Result, error) {
				return dbexec.Result{}, &pgconn.PgError{Code: "22012", Message: "division by zero"}
			},
		}
		fb := &stubFeedback{}
		h := NewHandler(st, gen, NewSender(f.client()), 30*time.Second)
		h.SetExecutor(exec, 20*time.Second)
		h.SetFeedback(fb)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		startConn(ctx, c, h.Bind(c))
		waitFor(t, 2*time.Second, func() bool { return c.Snapshot().Hello == 1 })

		f.sendSlashCommand(t, "env_rpfail_slash", 0, "C1", "U1", "Sıfıra böl")
		_ = f.nextAck(t, 2*time.Second)
		_ = f.nextResponse(t, 2*time.Second)
		h.Wait()

		reqID := requestIDs(t, dbPath)[0]
		f.sendBlockAction(t, "env_rpfail_act", 0, "C1", "1700000000.000001", "U1", ActionApproveChannel, reqID)
		_ = f.nextAck(t, 2*time.Second)
		_ = f.nextResponse(t, 2*time.Second) // executing
		_ = f.nextResponse(t, 2*time.Second) // retrying
		errCard := f.nextResponse(t, 2*time.Second)
		h.Wait()

		if !strings.Contains(string(errCard.Blocks), "42703") || len(fb.snapshot()) != 0 {
			t.Fatalf("unexpected retry preview failure card or feedback: %s", string(errCard.Blocks))
		}
		req, _ := st.Get(ctx, reqID)
		if req.Status != store.StatusFailed {
			t.Fatalf("status = %s, want FAILED", req.Status)
		}
		audits, _ := st.AuditFor(ctx, reqID)
		if len(audits) != 1 || audits[0].Attempt != 1 {
			t.Fatalf("audits = %+v, want 1 execution audit for attempt 1", audits)
		}
	})
}
