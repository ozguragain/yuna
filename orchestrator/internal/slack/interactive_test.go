package slack

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/ozguragain/yuna/orchestrator/internal/ai"
	"github.com/ozguragain/yuna/orchestrator/internal/dbexec"
	"github.com/ozguragain/yuna/orchestrator/internal/store"
)

type stubExecutor struct {
	mu           sync.Mutex
	previewCalls []dbexec.Artifact
	execCalls    []dbexec.Artifact
	previewFn    func(context.Context, dbexec.Artifact) (dbexec.Preview, error)
	execFn       func(context.Context, dbexec.Artifact) (dbexec.Result, error)
}

func (e *stubExecutor) Preview(ctx context.Context, a dbexec.Artifact) (dbexec.Preview, error) {
	e.mu.Lock()
	e.previewCalls = append(e.previewCalls, a)
	fn := e.previewFn
	e.mu.Unlock()
	if fn != nil {
		return fn(ctx, a)
	}
	return dbexec.Preview{Plan: "Seq Scan on orders (cost=12.4 rows=5)", EstCost: 12.4, PlanRows: 5}, nil
}

func (e *stubExecutor) Execute(ctx context.Context, a dbexec.Artifact) (dbexec.Result, error) {
	e.mu.Lock()
	e.execCalls = append(e.execCalls, a)
	fn := e.execFn
	e.mu.Unlock()
	if fn != nil {
		return fn(ctx, a)
	}
	return dbexec.Result{
		Columns:  []string{"urun", "adet"},
		Rows:     [][]string{{"Gömlek", "10"}},
		RowCount: 1,
		Duration: 15 * time.Millisecond,
	}, nil
}

func (e *stubExecutor) previewCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.previewCalls)
}

func (e *stubExecutor) execCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.execCalls)
}

func (e *stubExecutor) lastExecArtifact() dbexec.Artifact {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.execCalls[len(e.execCalls)-1]
}

func fixedGenerator(sqlText string) *stubGenerator {
	return &stubGenerator{
		fn: func(_ context.Context, req ai.Request) (ai.Response, error) {
			return ai.Response{
				RequestID:   req.RequestID,
				SQL:         sqlText,
				Explanation: "Test açıklaması.",
				Model:       ai.Model{Provider: "external_api", Name: "nemotron-3.5"},
				LatencyMS:   900,
			}, nil
		},
	}
}

func TestInteractiveApproveChannelHappyPath(t *testing.T) {
	f := newFakeSlack(t)
	c := newTestConn(t, f)
	st, dbPath := openTestStore(t)

	fixedNow := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	const sqlQuery = "SELECT p.name, SUM(oi.quantity) AS adet FROM order_items oi JOIN products p ON p.id = oi.product_id GROUP BY p.name LIMIT 5"

	exec := &stubExecutor{
		previewFn: func(_ context.Context, _ dbexec.Artifact) (dbexec.Preview, error) {
			return dbexec.Preview{
				PlanRows: 5,
				EstCost:  14.2,
				Warnings: []string{"NOTICE: sequential scan"},
			}, nil
		},
		execFn: func(_ context.Context, _ dbexec.Artifact) (dbexec.Result, error) {
			return dbexec.Result{
				Columns: []string{"name", "adet"},
				Rows: [][]string{
					{"Gömlek", "50"},
					{"Pantolon", "40"},
					{"Ceket", "30"},
					{"Kemer", "20"},
					{"Şapka", "10"},
				},
				RowCount: 5,
				Duration: 34 * time.Millisecond,
			}, nil
		},
	}

	h := NewHandler(st, fixedGenerator(sqlQuery), NewSender(f.client()), 30*time.Second)
	h.SetExecutor(exec, 20*time.Second)
	h.now = func() time.Time { return fixedNow }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startConn(ctx, c, h.Bind(c))
	waitFor(t, 2*time.Second, func() bool { return c.Snapshot().Hello == 1 })

	// 1. /query -> EXPLAIN preview -> ephemeral approval card (zero channel posts!)
	f.sendSlashCommand(t, "env_slash_1", 0, "C1", "U1", "En çok satan 5 ürün?")
	_ = f.nextAck(t, 2*time.Second)
	card := f.nextResponse(t, 2*time.Second)
	h.Wait()

	if f.postCount() != 0 {
		t.Fatalf("chat.postMessage calls during /query = %d, want 0 (ephemeral approval)", f.postCount())
	}
	if card.ResponseType != "ephemeral" {
		t.Errorf("card response_type = %q, want ephemeral", card.ResponseType)
	}
	if exec.previewCount() != 1 {
		t.Fatalf("preview calls = %d, want 1", exec.previewCount())
	}
	reqID := requestIDs(t, dbPath)[0]

	cardWire := string(card.Blocks)
	for _, want := range []string{ActionApproveChannel, ActionApprovePrivate, ActionReject, reqID, "Tahmini ~5 satır (maliyet 14.2)", "NOTICE: sequential scan"} {
		if !strings.Contains(cardWire, want) {
			t.Errorf("approval card missing %q:\n%s", want, cardWire)
		}
	}

	// 2. Click "Onayla ve Kanala Paylaş" -> ack < 200ms -> executing replace -> chat.postMessage -> delete_original
	clickedAt := time.Now()
	f.sendBlockAction(t, "env_act_1", 0, "C1", "1700000000.000001", "U1", ActionApproveChannel, reqID)
	a := f.nextAck(t, 2*time.Second)
	if a.ID != "env_act_1" {
		t.Fatalf("ack id = %q, want env_act_1", a.ID)
	}
	if lat := a.At.Sub(clickedAt); lat > 200*time.Millisecond {
		t.Errorf("interactive ack latency = %s, want <= 200ms", lat)
	}

	execCard := f.nextResponse(t, 2*time.Second)
	chanPost := f.nextPost(t, 2*time.Second)
	delResp := f.nextResponse(t, 2*time.Second)
	h.Wait()

	if !execCard.ReplaceOriginal || !strings.Contains(string(execCard.Blocks), "çalıştırılıyor") {
		t.Errorf("executing response unexpected: %+v", execCard)
	}
	if !strings.Contains(string(chanPost.Blocks), `"type":"table"`) || !strings.Contains(string(chanPost.Blocks), "Gömlek") {
		t.Errorf("channel post missing TableBlock result:\n%s", string(chanPost.Blocks))
	}
	// Verify Week 9 D-48 clean 3-layer report card: insight section -> table -> context, with no raw SQL block.
	wire := string(chanPost.Blocks)
	if strings.Contains(wire, "SELECT p.name") {
		t.Errorf("clean report card must not render raw SQL in body:\n%s", wire)
	}
	idxSection := strings.Index(wire, `"type":"section"`)
	idxTable := strings.Index(wire, `"type":"table"`)
	idxContext := strings.Index(wire, `"type":"context"`)
	if idxSection < 0 || idxTable < 0 || idxContext < 0 || !(idxSection < idxTable && idxTable < idxContext) {
		t.Errorf("expected 3-layer order (section -> table -> context), got indices section=%d table=%d context=%d:\n%s",
			idxSection, idxTable, idxContext, wire)
	}
	if !delResp.DeleteOriginal || delResp.RawBody != `{"delete_original":true}` {
		t.Errorf("expected sole delete_original after post success, got: %s", delResp.RawBody)
	}
	if exec.execCount() != 1 || exec.lastExecArtifact().SQL != sqlQuery {
		t.Fatalf("exec count=%d sql=%q", exec.execCount(), exec.lastExecArtifact().SQL)
	}

	req, _ := st.Get(ctx, reqID)
	if req.Status != store.StatusDone {
		t.Errorf("status = %s, want DONE", req.Status)
	}
	audits, _ := st.AuditFor(ctx, reqID)
	if len(audits) != 1 || audits[0].Kind != store.AuditKindExecution || audits[0].Verdict != store.VerdictApproved || audits[0].RowCount != 5 {
		t.Errorf("audits = %+v, want 1 approved execution audit with row_count=5", audits)
	}
}

func TestInteractiveApproveChannelFailurePreservesEphemeralResult(t *testing.T) {
	cases := []struct {
		name     string
		postErr  string
		wantNote string
	}{
		{"not_in_channel keeps result and hints invite", "not_in_channel", "/invite @yuna"},
		{"channel_not_found (private channel) keeps result and hints invite", "channel_not_found", "/invite @yuna"},
		{"transient server error keeps result ephemerally", "internal_error", "geçici bir hata"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeSlack(t)
			f.failPostErr = tc.postErr
			c := newTestConn(t, f)
			st, dbPath := openTestStore(t)

			exec := &stubExecutor{}
			h := NewHandler(st, fixedGenerator("SELECT 1"), NewSender(f.client()), 30*time.Second)
			h.SetExecutor(exec, 20*time.Second)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			startConn(ctx, c, h.Bind(c))
			waitFor(t, 2*time.Second, func() bool { return c.Snapshot().Hello == 1 })

			f.sendSlashCommand(t, "env_failpub_slash", 0, "G_PRIVATE", "U1", "Özel kanal sorusu")
			_ = f.nextAck(t, 2*time.Second)
			_ = f.nextResponse(t, 2*time.Second) // approval card
			h.Wait()

			reqID := requestIDs(t, dbPath)[0]
			f.sendBlockAction(t, "env_failpub_act", 0, "G_PRIVATE", "1700000000.000001", "U1", ActionApproveChannel, reqID)
			_ = f.nextAck(t, 2*time.Second)
			_ = f.nextResponse(t, 2*time.Second) // executing card
			fallback := f.nextResponse(t, 2*time.Second)
			h.Wait()

			if fallback.DeleteOriginal {
				t.Fatal("ephemeral card MUST NOT be deleted when chat.postMessage fails")
			}
			if !fallback.ReplaceOriginal {
				t.Fatal("expected replace_original=true with private fallback result")
			}
			wire := string(fallback.Blocks)
			if !strings.Contains(wire, "Gömlek") || !strings.Contains(wire, tc.wantNote) {
				t.Errorf("fallback card missing result or note %q:\n%s", tc.wantNote, wire)
			}
			req, _ := st.Get(ctx, reqID)
			if req.Status != store.StatusDone {
				t.Errorf("status = %s, want DONE (query succeeded)", req.Status)
			}
		})
	}
}

func TestInteractiveApprovePrivateAndUninvitedPrivateChannel(t *testing.T) {
	f := newFakeSlack(t)
	// Simulate private channel where @yuna is not invited at all.
	f.failPostErr = "channel_not_found"
	f.failEphemeralErr = "channel_not_found"

	c := newTestConn(t, f)
	st, dbPath := openTestStore(t)

	exec := &stubExecutor{}
	h := NewHandler(st, fixedGenerator("SELECT 1"), NewSender(f.client()), 30*time.Second)
	h.SetExecutor(exec, 20*time.Second)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startConn(ctx, c, h.Bind(c))
	waitFor(t, 2*time.Second, func() bool { return c.Snapshot().Hello == 1 })

	f.sendSlashCommand(t, "env_priv_slash", 0, "G_SECRET", "U1", "Sadece bana göster")
	_ = f.nextAck(t, 2*time.Second)
	card := f.nextResponse(t, 2*time.Second)
	h.Wait()

	reqID := requestIDs(t, dbPath)[0]
	if !strings.Contains(string(card.Blocks), ActionApprovePrivate) {
		t.Fatalf("approval card missing private button:\n%s", string(card.Blocks))
	}

	f.sendBlockAction(t, "env_priv_act", 0, "G_SECRET", "1700000000.000001", "U1", ActionApprovePrivate, reqID)
	_ = f.nextAck(t, 2*time.Second)
	_ = f.nextResponse(t, 2*time.Second) // executing
	privResult := f.nextResponse(t, 2*time.Second)
	h.Wait()

	if f.postCount() != 0 {
		t.Fatalf("chat.postMessage calls = %d, want 0 for private approve", f.postCount())
	}
	wire := string(privResult.Blocks)
	if !privResult.ReplaceOriginal || !strings.Contains(wire, "Gömlek") || !strings.Contains(wire, "Geçici görünüm") {
		t.Errorf("private result unexpected: %+v\n%s", privResult, wire)
	}
	req, _ := st.Get(ctx, reqID)
	if req.Status != store.StatusDone {
		t.Errorf("status = %s, want DONE", req.Status)
	}
}

func TestInteractiveReject(t *testing.T) {
	f := newFakeSlack(t)
	c := newTestConn(t, f)
	st, dbPath := openTestStore(t)

	exec := &stubExecutor{}
	h := NewHandler(st, fixedGenerator("SELECT 1"), NewSender(f.client()), 30*time.Second)
	h.SetExecutor(exec, 20*time.Second)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startConn(ctx, c, h.Bind(c))
	waitFor(t, 2*time.Second, func() bool { return c.Snapshot().Hello == 1 })

	f.sendSlashCommand(t, "env_rej_slash", 0, "C1", "U1", "Müşteriler?")
	_ = f.nextAck(t, 2*time.Second)
	_ = f.nextResponse(t, 2*time.Second)
	h.Wait()

	reqID := requestIDs(t, dbPath)[0]
	f.sendBlockAction(t, "env_rej_act", 0, "C1", "1700000000.000001", "U1", ActionReject, reqID)
	_ = f.nextAck(t, 2*time.Second)
	rejResp := f.nextResponse(t, 2*time.Second)
	h.Wait()

	if exec.execCount() != 0 || f.postCount() != 0 {
		t.Fatalf("exec=%d posts=%d, want 0/0 on reject", exec.execCount(), f.postCount())
	}
	if !rejResp.ReplaceOriginal || !strings.Contains(string(rejResp.Blocks), "reddetti") || strings.Contains(string(rejResp.Blocks), ActionApproveChannel) {
		t.Errorf("reject card unexpected:\n%s", string(rejResp.Blocks))
	}

	req, _ := st.Get(ctx, reqID)
	if req.Status != store.StatusRejected {
		t.Errorf("status = %s, want REJECTED", req.Status)
	}
	audits, _ := st.AuditFor(ctx, reqID)
	if len(audits) != 1 || audits[0].Kind != store.AuditKindApproval || audits[0].Verdict != store.VerdictRejected {
		t.Errorf("audits = %+v, want 1 rejected approval audit", audits)
	}
}

func TestInteractiveExpired(t *testing.T) {
	f := newFakeSlack(t)
	c := newTestConn(t, f)
	st, dbPath := openTestStore(t)

	var mu sync.Mutex
	curNow := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	exec := &stubExecutor{}
	h := NewHandler(st, fixedGenerator("SELECT 1"), NewSender(f.client()), 30*time.Second)
	h.SetExecutor(exec, 20*time.Second)
	h.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return curNow
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startConn(ctx, c, h.Bind(c))
	waitFor(t, 2*time.Second, func() bool { return c.Snapshot().Hello == 1 })

	f.sendSlashCommand(t, "env_exp_slash", 0, "C1", "U1", "Süresi dolacak soru")
	_ = f.nextAck(t, 2*time.Second)
	_ = f.nextResponse(t, 2*time.Second)
	h.Wait()

	reqID := requestIDs(t, dbPath)[0]

	mu.Lock()
	curNow = curNow.Add(16 * time.Minute)
	mu.Unlock()

	f.sendBlockAction(t, "env_exp_act", 0, "C1", "1700000000.000001", "U1", ActionApproveChannel, reqID)
	_ = f.nextAck(t, 2*time.Second)
	expResp := f.nextResponse(t, 2*time.Second)
	h.Wait()

	if exec.execCount() != 0 || f.postCount() != 0 {
		t.Fatalf("exec=%d posts=%d, want 0/0 on expired", exec.execCount(), f.postCount())
	}
	if !expResp.ReplaceOriginal || !strings.Contains(string(expResp.Blocks), "süresi doldu") {
		t.Errorf("expired card unexpected:\n%s", string(expResp.Blocks))
	}

	req, _ := st.Get(ctx, reqID)
	if req.Status != store.StatusExpired {
		t.Errorf("status = %s, want EXPIRED", req.Status)
	}
}

func TestInteractiveUnauthorizedUser(t *testing.T) {
	f := newFakeSlack(t)
	c := newTestConn(t, f)
	st, dbPath := openTestStore(t)

	exec := &stubExecutor{}
	h := NewHandler(st, fixedGenerator("SELECT 1"), NewSender(f.client()), 30*time.Second)
	h.SetExecutor(exec, 20*time.Second)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startConn(ctx, c, h.Bind(c))
	waitFor(t, 2*time.Second, func() bool { return c.Snapshot().Hello == 1 })

	f.sendSlashCommand(t, "env_auth_slash", 0, "C1", "U1", "Sipariş sayısı?")
	_ = f.nextAck(t, 2*time.Second)
	_ = f.nextResponse(t, 2*time.Second)
	h.Wait()

	reqID := requestIDs(t, dbPath)[0]
	f.sendBlockAction(t, "env_auth_act", 0, "C1", "1700000000.000001", "U2", ActionApproveChannel, reqID)
	_ = f.nextAck(t, 2*time.Second)
	eph := f.nextEphemeral(t, 2*time.Second)
	h.Wait()

	if exec.execCount() != 0 || f.postCount() != 0 {
		t.Fatalf("exec=%d posts=%d, want 0/0 for unauthorized user", exec.execCount(), f.postCount())
	}
	if eph.User != "U2" || !strings.Contains(eph.Text, "<@U1>") {
		t.Errorf("ephemeral = %+v, want user U2 mentioning <@U1>", eph)
	}

	req, _ := st.Get(ctx, reqID)
	if req.Status != store.StatusPendingApproval {
		t.Errorf("status = %s, want PENDING_APPROVAL", req.Status)
	}
}

func TestInteractiveDoubleClickDedupeAndRace(t *testing.T) {
	t.Run("duplicate envelope_id executes once", func(t *testing.T) {
		f := newFakeSlack(t)
		c := newTestConn(t, f)
		st, dbPath := openTestStore(t)

		exec := &stubExecutor{}
		h := NewHandler(st, fixedGenerator("SELECT 1"), NewSender(f.client()), 30*time.Second)
		h.SetExecutor(exec, 20*time.Second)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		startConn(ctx, c, h.Bind(c))
		waitFor(t, 2*time.Second, func() bool { return c.Snapshot().Hello == 1 })

		f.sendSlashCommand(t, "env_dup_slash", 0, "C1", "U1", "Soru")
		_ = f.nextAck(t, 2*time.Second)
		_ = f.nextResponse(t, 2*time.Second)
		h.Wait()

		reqID := requestIDs(t, dbPath)[0]
		f.sendBlockAction(t, "env_same_act", 0, "C1", "1700000000.000001", "U1", ActionApprovePrivate, reqID)
		f.sendBlockAction(t, "env_same_act", 1, "C1", "1700000000.000001", "U1", ActionApprovePrivate, reqID)
		_ = f.nextAck(t, 2*time.Second)
		_ = f.nextAck(t, 2*time.Second)
		_ = f.nextResponse(t, 2*time.Second)
		_ = f.nextResponse(t, 2*time.Second)
		h.Wait()

		if exec.execCount() != 1 {
			t.Fatalf("exec calls = %d, want 1", exec.execCount())
		}
	})

	t.Run("concurrent distinct envelopes guarded by SQLite CAS", func(t *testing.T) {
		f := newFakeSlack(t)
		c := newTestConn(t, f)
		st, dbPath := openTestStore(t)

		started := make(chan struct{})
		release := make(chan struct{})
		exec := &stubExecutor{
			execFn: func(_ context.Context, _ dbexec.Artifact) (dbexec.Result, error) {
				close(started)
				<-release
				return dbexec.Result{Columns: []string{"ok"}, Rows: [][]string{{"1"}}, RowCount: 1, Duration: 10 * time.Millisecond}, nil
			},
		}

		h := NewHandler(st, fixedGenerator("SELECT 1"), NewSender(f.client()), 30*time.Second)
		h.SetExecutor(exec, 20*time.Second)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		startConn(ctx, c, h.Bind(c))
		waitFor(t, 2*time.Second, func() bool { return c.Snapshot().Hello == 1 })

		f.sendSlashCommand(t, "env_race_slash", 0, "C1", "U1", "Soru")
		_ = f.nextAck(t, 2*time.Second)
		_ = f.nextResponse(t, 2*time.Second)
		h.Wait()

		reqID := requestIDs(t, dbPath)[0]

		f.sendBlockAction(t, "env_race_1", 0, "C1", "1700000000.000001", "U1", ActionApprovePrivate, reqID)
		_ = f.nextAck(t, 2*time.Second)
		<-started

		f.sendBlockAction(t, "env_race_2", 0, "C1", "1700000000.000001", "U1", ActionApprovePrivate, reqID)
		_ = f.nextAck(t, 2*time.Second)
		eph := f.nextEphemeral(t, 2*time.Second)
		if !strings.Contains(eph.Text, "zaten çalışıyor") {
			t.Errorf("second click ephemeral = %q, want 'zaten çalışıyor'", eph.Text)
		}

		close(release)
		_ = f.nextResponse(t, 2*time.Second)
		_ = f.nextResponse(t, 2*time.Second)
		h.Wait()

		if exec.execCount() != 1 {
			t.Fatalf("exec calls = %d, want 1", exec.execCount())
		}
		audits, _ := st.AuditFor(ctx, reqID)
		if len(audits) != 1 || audits[0].Kind != store.AuditKindExecution {
			t.Errorf("audits = %+v, want single execution audit", audits)
		}
	})
}

func TestInteractiveDBErrorsAndPreviewFailure(t *testing.T) {
	t.Run("execute 42501 and 57014 record FailExecution and ephemeral Turkish card", func(t *testing.T) {
		cases := []struct {
			name    string
			execErr error
			want    string
		}{
			{"permission denied", fmt.Errorf("query: %w", &pgconn.PgError{Code: "42501", Message: "permission denied"}), "Yetki hatası"},
			{"statement timeout", fmt.Errorf("query: %w", &pgconn.PgError{Code: "57014", Message: "statement timeout"}), "zaman aşımına uğradı"},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				f := newFakeSlack(t)
				c := newTestConn(t, f)
				st, dbPath := openTestStore(t)

				exec := &stubExecutor{
					execFn: func(context.Context, dbexec.Artifact) (dbexec.Result, error) {
						return dbexec.Result{}, tc.execErr
					},
				}
				h := NewHandler(st, fixedGenerator("SELECT 1"), NewSender(f.client()), 30*time.Second)
				h.SetExecutor(exec, 20*time.Second)

				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				startConn(ctx, c, h.Bind(c))
				waitFor(t, 2*time.Second, func() bool { return c.Snapshot().Hello == 1 })

				f.sendSlashCommand(t, "env_dberr_slash", 0, "C1", "U1", "Soru")
				_ = f.nextAck(t, 2*time.Second)
				_ = f.nextResponse(t, 2*time.Second)
				h.Wait()

				reqID := requestIDs(t, dbPath)[0]
				f.sendBlockAction(t, "env_dberr_act", 0, "C1", "1700000000.000001", "U1", ActionApproveChannel, reqID)
				_ = f.nextAck(t, 2*time.Second)
				_ = f.nextResponse(t, 2*time.Second) // executing
				errResp := f.nextResponse(t, 2*time.Second)
				h.Wait()

				if f.postCount() != 0 {
					t.Errorf("chat.postMessage calls = %d, want 0 on DB error", f.postCount())
				}
				if !strings.Contains(string(errResp.Blocks), tc.want) {
					t.Errorf("error card missing %q:\n%s", tc.want, string(errResp.Blocks))
				}
				req, _ := st.Get(ctx, reqID)
				if req.Status != store.StatusFailed {
					t.Errorf("status = %s, want FAILED", req.Status)
				}
				audits, _ := st.AuditFor(ctx, reqID)
				if len(audits) != 1 || audits[0].Err == "" {
					t.Errorf("audits = %+v, want 1 execution audit with error", audits)
				}
			})
		}
	})

	t.Run("preview 42501 fails generation ephemerally with zero channel noise", func(t *testing.T) {
		f := newFakeSlack(t)
		c := newTestConn(t, f)
		st, dbPath := openTestStore(t)

		exec := &stubExecutor{
			previewFn: func(context.Context, dbexec.Artifact) (dbexec.Preview, error) {
				return dbexec.Preview{}, fmt.Errorf("explain: %w", &pgconn.PgError{Code: "42501", Message: "permission denied for table employees"})
			},
		}
		h := NewHandler(st, fixedGenerator("SELECT salary FROM public.employees"), NewSender(f.client()), 30*time.Second)
		h.SetExecutor(exec, 20*time.Second)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		startConn(ctx, c, h.Bind(c))
		waitFor(t, 2*time.Second, func() bool { return c.Snapshot().Hello == 1 })

		f.sendSlashCommand(t, "env_prev_fail", 0, "C1", "U1", "Maaşlar?")
		_ = f.nextAck(t, 2*time.Second)
		resp := f.nextResponse(t, 2*time.Second)
		h.Wait()

		if f.postCount() != 0 {
			t.Fatalf("chat.postMessage calls = %d, want 0 on preview error", f.postCount())
		}
		if len(resp.Blocks) != 0 || !strings.Contains(resp.Text, "Yetki hatası") {
			t.Errorf("expected ephemeral Turkish error without approval blocks, got text=%q blocks=%s", resp.Text, string(resp.Blocks))
		}
		req, _ := st.Get(ctx, requestIDs(t, dbPath)[0])
		if req.Status != store.StatusFailed {
			t.Errorf("status = %s, want FAILED", req.Status)
		}
	})
}

func TestInteractiveArtifactIntegrityMismatch(t *testing.T) {
	f := newFakeSlack(t)
	c := newTestConn(t, f)
	st, dbPath := openTestStore(t)

	exec := &stubExecutor{}
	h := NewHandler(st, fixedGenerator("SELECT 1"), NewSender(f.client()), 30*time.Second)
	h.SetExecutor(exec, 20*time.Second)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startConn(ctx, c, h.Bind(c))
	waitFor(t, 2*time.Second, func() bool { return c.Snapshot().Hello == 1 })

	f.sendSlashCommand(t, "env_tamper_slash", 0, "C1", "U1", "Soru")
	_ = f.nextAck(t, 2*time.Second)
	_ = f.nextResponse(t, 2*time.Second)
	h.Wait()

	reqID := requestIDs(t, dbPath)[0]

	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer rawDB.Close()
	if _, err := rawDB.Exec(`UPDATE requests SET artifact_json = '{"kind":"query","tool":"postgres.query","sql":"DROP TABLE orders"}' WHERE id = ?`, reqID); err != nil {
		t.Fatalf("tamper update: %v", err)
	}

	f.sendBlockAction(t, "env_tamper_act", 0, "C1", "1700000000.000001", "U1", ActionApproveChannel, reqID)
	_ = f.nextAck(t, 2*time.Second)
	resp := f.nextResponse(t, 2*time.Second)
	h.Wait()

	if exec.execCount() != 0 {
		t.Fatalf("Execute called %d times after artifact tamper, want 0", exec.execCount())
	}
	if !strings.Contains(string(resp.Blocks), "bütünlük doğrulaması") {
		t.Errorf("integrity error card unexpected:\n%s", string(resp.Blocks))
	}
	req, _ := st.Get(ctx, reqID)
	if req.Status != store.StatusFailed {
		t.Errorf("status = %s, want FAILED", req.Status)
	}
}

func TestInteractiveResultTruncationAndInvalidBlocksFallback(t *testing.T) {
	makeRows := func(n, cols int) ([]string, [][]string) {
		headers := make([]string, cols)
		for i := range headers {
			headers[i] = fmt.Sprintf("c%d", i+1)
		}
		rows := make([][]string, n)
		for r := range rows {
			row := make([]string, cols)
			for c := range row {
				row[c] = fmt.Sprintf("r%dc%d", r+1, c+1)
			}
			rows[r] = row
		}
		return headers, rows
	}

	t.Run("zero rows, 25 rows cap, 100 rows db truncated, 21 cols fallback", func(t *testing.T) {
		cols25, rows25 := makeRows(25, 2)
		cols100, rows100 := makeRows(100, 2)
		cols21, rows21 := makeRows(2, 21)

		cases := []struct {
			name        string
			res         dbexec.Result
			wantSub     string
			wantContext string
			wantTable   bool
		}{
			{
				name:        "zero rows",
				res:         dbexec.Result{Columns: []string{"id"}, RowCount: 0, Duration: 5 * time.Millisecond},
				wantSub:     "Bu kriterlere uyan kayıt bulunamadı.",
				wantContext: "0 satır",
				wantTable:   false,
			},
			{
				name:      "25 rows display cap",
				res:       dbexec.Result{Columns: cols25, Rows: rows25, RowCount: 25, Truncated: false, Duration: 9 * time.Millisecond},
				wantSub:   "Toplam 25 satırdan ilk 20 satır gösteriliyor.",
				wantTable: true,
			},
			{
				name:      "100 rows db truncated",
				res:       dbexec.Result{Columns: cols100, Rows: rows100, RowCount: 100, Truncated: true, Duration: 20 * time.Millisecond},
				wantSub:   "veritabanı 100 satır sınırında kısaltıldı",
				wantTable: true,
			},
			{
				name:      "21 cols monospace fallback",
				res:       dbexec.Result{Columns: cols21, Rows: rows21, RowCount: 2, Duration: 8 * time.Millisecond},
				wantSub:   "r1c1",
				wantTable: false,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				f := newFakeSlack(t)
				c := newTestConn(t, f)
				st, dbPath := openTestStore(t)

				exec := &stubExecutor{
					execFn: func(context.Context, dbexec.Artifact) (dbexec.Result, error) {
						return tc.res, nil
					},
				}
				h := NewHandler(st, fixedGenerator("SELECT 1"), NewSender(f.client()), 30*time.Second)
				h.SetExecutor(exec, 20*time.Second)
				h.SetMaxTableRows(20)

				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				startConn(ctx, c, h.Bind(c))
				waitFor(t, 2*time.Second, func() bool { return c.Snapshot().Hello == 1 })

				f.sendSlashCommand(t, "env_trunc_slash", 0, "C1", "U1", tc.name)
				_ = f.nextAck(t, 2*time.Second)
				_ = f.nextResponse(t, 2*time.Second)
				h.Wait()

				reqID := requestIDs(t, dbPath)[0]
				f.sendBlockAction(t, "env_trunc_act", 0, "C1", "1700000000.000001", "U1", ActionApproveChannel, reqID)
				_ = f.nextAck(t, 2*time.Second)
				_ = f.nextResponse(t, 2*time.Second) // executing
				chanPost := f.nextPost(t, 2*time.Second)
				_ = f.nextResponse(t, 2*time.Second) // delete_original
				h.Wait()

				wire := string(chanPost.Blocks)
				if !strings.Contains(wire, tc.wantSub) {
					t.Errorf("result card missing %q:\n%s", tc.wantSub, wire)
				}
				if tc.wantContext != "" {
					idxCtx := strings.Index(wire, `"type":"context"`)
					if idxCtx < 0 || !strings.Contains(wire[idxCtx:], tc.wantContext) {
						t.Errorf("result card context missing %q:\n%s", tc.wantContext, wire)
					}
				}
				if hasTable := strings.Contains(wire, `"type":"table"`); hasTable != tc.wantTable {
					t.Errorf("hasTable = %v, want %v:\n%s", hasTable, tc.wantTable, wire)
				}
			})
		}
	})

	t.Run("invalid_blocks on channel publish falls back to monospace then deletes ephemeral", func(t *testing.T) {
		f := newFakeSlack(t)
		f.failPostErr = "invalid_blocks"
		f.failPostErrOnCall = 1

		c := newTestConn(t, f)
		st, dbPath := openTestStore(t)

		exec := &stubExecutor{
			execFn: func(context.Context, dbexec.Artifact) (dbexec.Result, error) {
				return dbexec.Result{
					Columns:  []string{"urun", "adet"},
					Rows:     [][]string{{"Gömlek", "42"}},
					RowCount: 1,
					Duration: 11 * time.Millisecond,
				}, nil
			},
		}
		h := NewHandler(st, fixedGenerator("SELECT 1"), NewSender(f.client()), 30*time.Second)
		h.SetExecutor(exec, 20*time.Second)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		startConn(ctx, c, h.Bind(c))
		waitFor(t, 2*time.Second, func() bool { return c.Snapshot().Hello == 1 })

		f.sendSlashCommand(t, "env_fb_ch_slash", 0, "C1", "U1", "Kanal fallback testi")
		_ = f.nextAck(t, 2*time.Second)
		_ = f.nextResponse(t, 2*time.Second)
		h.Wait()

		reqID := requestIDs(t, dbPath)[0]
		f.sendBlockAction(t, "env_fb_ch_act", 0, "C1", "1700000000.000001", "U1", ActionApproveChannel, reqID)
		_ = f.nextAck(t, 2*time.Second)
		_ = f.nextResponse(t, 2*time.Second) // executing
		chanPost := f.nextPost(t, 2*time.Second)
		delResp := f.nextResponse(t, 2*time.Second)
		h.Wait()

		if f.postCount() != 2 {
			t.Fatalf("chat.postMessage calls = %d, want 2 (invalid_blocks + monospace fallback)", f.postCount())
		}
		wire := string(chanPost.Blocks)
		if strings.Contains(wire, `"type":"table"`) || !strings.Contains(wire, "Gömlek") {
			t.Errorf("channel fallback unexpected:\n%s", wire)
		}
		if !delResp.DeleteOriginal {
			t.Error("expected delete_original after fallback channel publish succeeded")
		}
	})

	t.Run("private ephemeral response always renders monospace code table", func(t *testing.T) {
		f := newFakeSlack(t)
		c := newTestConn(t, f)
		st, dbPath := openTestStore(t)

		exec := &stubExecutor{
			execFn: func(context.Context, dbexec.Artifact) (dbexec.Result, error) {
				return dbexec.Result{
					Columns:  []string{"urun", "adet"},
					Rows:     [][]string{{"Gömlek", "42"}},
					RowCount: 1,
					Duration: 11 * time.Millisecond,
				}, nil
			},
		}
		h := NewHandler(st, fixedGenerator("SELECT 1"), NewSender(f.client()), 30*time.Second)
		h.SetExecutor(exec, 20*time.Second)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		startConn(ctx, c, h.Bind(c))
		waitFor(t, 2*time.Second, func() bool { return c.Snapshot().Hello == 1 })

		f.sendSlashCommand(t, "env_fb_priv_slash", 0, "C1", "U1", "Özel tablo testi")
		_ = f.nextAck(t, 2*time.Second)
		_ = f.nextResponse(t, 2*time.Second) // call 1: approval
		h.Wait()

		reqID := requestIDs(t, dbPath)[0]
		f.sendBlockAction(t, "env_fb_priv_act", 0, "C1", "1700000000.000001", "U1", ActionApprovePrivate, reqID)
		_ = f.nextAck(t, 2*time.Second)
		_ = f.nextResponse(t, 2*time.Second)         // call 2: executing
		privResp := f.nextResponse(t, 2*time.Second) // call 3: monospace private result
		h.Wait()

		if f.responseCount() != 3 {
			t.Fatalf("response_url calls = %d, want 3", f.responseCount())
		}
		wire := string(privResp.Blocks)
		if strings.Contains(wire, `"type":"table"`) || !strings.Contains(wire, "Gömlek") {
			t.Errorf("private result card must use monospace code table without TableBlock:\n%s", wire)
		}
	})
}
