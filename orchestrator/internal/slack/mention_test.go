package slack

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/ozguragain/yuna/orchestrator/internal/ai"
	"github.com/ozguragain/yuna/orchestrator/internal/dbexec"
	"github.com/ozguragain/yuna/orchestrator/internal/store"
)

type stubMentioner struct {
	mu   sync.Mutex
	reqs []ai.MentionRequest
	fn   func(context.Context, ai.MentionRequest) (ai.MentionResponse, error)
}

func (s *stubMentioner) Mention(ctx context.Context, req ai.MentionRequest) (ai.MentionResponse, error) {
	s.mu.Lock()
	s.reqs = append(s.reqs, req)
	s.mu.Unlock()
	if s.fn != nil {
		return s.fn(ctx, req)
	}
	return ai.MentionResponse{
		RequestID: req.RequestID,
		Intent:    "meta_chat",
		Reply:     "Merhaba!",
		Model:     ai.Model{Provider: "fake", Name: "fake"},
		LatencyMS: 10,
	}, nil
}

func (s *stubMentioner) snapshot() []ai.MentionRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]ai.MentionRequest(nil), s.reqs...)
}

func TestMentionMainChannelStartsCleanDespitePriorChannelReport(t *testing.T) {
	f := newFakeSlack(t)
	c := newTestConn(t, f)
	st, dbPath := openTestStore(t)

	// Publish a prior report in channel C1 via /query -> ApproveChannel.
	gen := &stubGenerator{
		fn: func(_ context.Context, req ai.Request) (ai.Response, error) {
			return ai.Response{
				RequestID:   req.RequestID,
				SQL:         "SELECT p.name, SUM(oi.quantity) FROM orders o JOIN order_items oi ON oi.order_id = o.id JOIN products p ON p.id = oi.product_id GROUP BY p.name",
				SQLTables:   []string{"order_items", "orders", "products"},
				Explanation: "En çok satan ürünler.",
				Model:       ai.Model{Provider: "fake", Name: "fake"},
				LatencyMS:   40,
			}, nil
		},
	}
	men := &stubMentioner{
		fn: func(_ context.Context, req ai.MentionRequest) (ai.MentionResponse, error) {
			return ai.MentionResponse{
				RequestID:   req.RequestID,
				Intent:      "sql_query",
				SQL:         "SELECT COUNT(*) FROM customers",
				SQLTables:   []string{"customers"},
				Explanation: "Toplam müşteri sayısı.",
				Model:       ai.Model{Provider: "fake", Name: "fake"},
				LatencyMS:   30,
			}, nil
		},
	}
	exec := &stubExecutor{}

	h := NewHandler(st, gen, NewSender(f.client()), 30*time.Second)
	h.SetExecutor(exec, 20*time.Second)
	h.SetMentioner(men)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startConn(ctx, c, h.Bind(c))
	waitFor(t, 2*time.Second, func() bool { return c.Snapshot().Hello == 1 })

	// 1. Publish a report to main channel C1.
	f.sendSlashCommand(t, "env_q1", 0, "C1", "U1", "En çok satan ürünler?")
	_ = f.nextAck(t, 2*time.Second)
	_ = f.nextResponse(t, 2*time.Second)
	h.Wait()

	reqID := requestIDs(t, dbPath)[0]
	f.sendBlockAction(t, "env_act1", 0, "C1", "1700000000.000001", "U1", ActionApproveChannel, reqID)
	_ = f.nextAck(t, 2*time.Second)
	_ = f.nextResponse(t, 2*time.Second) // executing
	published := f.nextPost(t, 2*time.Second)
	_ = f.nextResponse(t, 2*time.Second) // delete_original
	h.Wait()

	// Verify published_reports was persisted with canonical tables.
	rep, ok, err := st.LatestPublishedReportForThread(ctx, "C1", published.TS)
	if err != nil || !ok {
		t.Fatalf("published report missing for ts=%s: ok=%v err=%v", published.TS, ok, err)
	}
	if len(rep.Tables) != 3 || rep.Tables[0] != "order_items" || rep.Tables[1] != "orders" || rep.Tables[2] != "products" {
		t.Fatalf("published tables = %v, want [order_items orders products]", rep.Tables)
	}

	// 2. Main-channel @Yuna mention (thread_ts == "") must NOT attach the prior channel report!
	f.sendAppMention(t, "env_m1", 0, "Ev_main_1", "C1", "U2", "", "1700000010.000001", "", "<@U01BOT123> Toplam kaç müşteri var?")
	_ = f.nextAck(t, 2*time.Second)
	eph := f.nextEphemeral(t, 2*time.Second)
	h.Wait()

	calls := men.snapshot()
	if len(calls) != 1 {
		t.Fatalf("Mention calls = %d, want 1", len(calls))
	}
	if calls[0].PriorReport != nil {
		t.Fatalf("main-channel @Yuna leaked PriorReport: %+v", calls[0].PriorReport)
	}
	if calls[0].Message != "Toplam kaç müşteri var?" {
		t.Fatalf("stripped message = %q, want %q", calls[0].Message, "Toplam kaç müşteri var?")
	}
	if eph.ThreadTS != "" || !strings.Contains(string(eph.Blocks), ActionApproveChannel) {
		t.Fatalf("expected main-channel ephemeral approval card, got thread_ts=%q blocks=%s", eph.ThreadTS, string(eph.Blocks))
	}
}

func TestMentionThreadFollowUpSQLAndMetaChat(t *testing.T) {
	f := newFakeSlack(t)
	c := newTestConn(t, f)
	st, dbPath := openTestStore(t)

	gen := &stubGenerator{
		fn: func(_ context.Context, req ai.Request) (ai.Response, error) {
			return ai.Response{
				RequestID:   req.RequestID,
				SQL:         "SELECT p.name, SUM(oi.quantity) AS adet FROM orders o JOIN order_items oi ON oi.order_id = o.id JOIN products p ON p.id = oi.product_id GROUP BY p.name LIMIT 5",
				SQLTables:   []string{"order_items", "orders", "products"},
				Explanation: "İlk 5 ürün.",
				Model:       ai.Model{Provider: "fake", Name: "fake"},
				LatencyMS:   35,
			}, nil
		},
	}
	men := &stubMentioner{
		fn: func(_ context.Context, req ai.MentionRequest) (ai.MentionResponse, error) {
			if strings.Contains(req.Message, "ilk 3") {
				return ai.MentionResponse{
					RequestID:   req.RequestID,
					Intent:      "sql_query",
					SQL:         "SELECT p.name, SUM(oi.quantity) AS adet FROM orders o JOIN products p ON p.id = o.id GROUP BY p.name LIMIT 3",
					SQLTables:   []string{"orders", "products"},
					Explanation: "İlk 3 ürünle sınırlandı.",
					Model:       ai.Model{Provider: "fake", Name: "fake"},
					LatencyMS:   25,
				}, nil
			}
			return ai.MentionResponse{
				RequestID: req.RequestID,
				Intent:    "meta_chat",
				Reply:     "Bu sorguda sipariş ve ürün verilerini birleştirip adet toplamına göre sıraladım.",
				Model:     ai.Model{Provider: "fake", Name: "fake"},
				LatencyMS: 15,
			}, nil
		},
	}
	exec := &stubExecutor{}

	h := NewHandler(st, gen, NewSender(f.client()), 30*time.Second)
	h.SetExecutor(exec, 20*time.Second)
	h.SetMentioner(men)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startConn(ctx, c, h.Bind(c))
	waitFor(t, 2*time.Second, func() bool { return c.Snapshot().Hello == 1 })

	// 1. /query -> ApproveChannel -> published report creates thread root.
	f.sendSlashCommand(t, "env_t_q1", 0, "C1", "U1", "En çok satan 5 ürün?")
	_ = f.nextAck(t, 2*time.Second)
	_ = f.nextResponse(t, 2*time.Second)
	h.Wait()

	req1ID := requestIDs(t, dbPath)[0]
	f.sendBlockAction(t, "env_t_act1", 0, "C1", "1700000000.000001", "U1", ActionApproveChannel, req1ID)
	_ = f.nextAck(t, 2*time.Second)
	_ = f.nextResponse(t, 2*time.Second) // executing
	rootPost := f.nextPost(t, 2*time.Second)
	_ = f.nextResponse(t, 2*time.Second) // delete_original
	h.Wait()

	// 2. Thread follow-up sql_query -> PriorReport attached, ephemeral approval card in thread, approved result in thread & updates published_reports.
	f.sendAppMention(t, "env_t_m1", 0, "Ev_thread_sql", "C1", "U2", "", "1700000020.000001", rootPost.TS, "<@U01BOT123> Bunu ilk 3 ürünle sınırla")
	_ = f.nextAck(t, 2*time.Second)
	eph := f.nextEphemeral(t, 2*time.Second)
	h.Wait()

	calls := men.snapshot()
	if len(calls) != 1 || calls[0].PriorReport == nil {
		t.Fatalf("thread follow-up missing PriorReport: %+v", calls)
	}
	if calls[0].PriorReport.Question != "En çok satan 5 ürün?" || calls[0].PriorReport.RowCount != 1 {
		t.Fatalf("unexpected PriorReport: %+v", calls[0].PriorReport)
	}
	if eph.ThreadTS != rootPost.TS || !strings.Contains(string(eph.Blocks), ActionApproveChannel) {
		t.Fatalf("expected thread-scoped ephemeral approval card (thread=%s), got thread=%q", rootPost.TS, eph.ThreadTS)
	}

	// Approve the follow-up query -> result must land in the same thread and become the latest published report!
	allIDs := requestIDs(t, dbPath)
	if len(allIDs) != 2 {
		t.Fatalf("requests count = %d, want 2", len(allIDs))
	}
	req2ID := allIDs[1]
	req2Row, err := st.Get(ctx, req2ID)
	if err != nil || req2Row.SourceSurface != store.SourceSurfaceMention || req2Row.ThreadTS != rootPost.TS {
		t.Fatalf("req2Row = (%+v, %v), want source_surface=mention thread_ts=%s", req2Row, err, rootPost.TS)
	}
	f.sendBlockAction(t, "env_t_act2", 0, "C1", "1700000020.999999", "U2", ActionApproveChannel, req2ID)
	_ = f.nextAck(t, 2*time.Second)
	_ = f.nextResponse(t, 2*time.Second) // executing
	followUpPost := f.nextPost(t, 2*time.Second)
	_ = f.nextResponse(t, 2*time.Second) // delete_original
	h.Wait()

	if followUpPost.ThreadTS != rootPost.TS {
		t.Fatalf("follow-up result posted to thread=%q, want %q", followUpPost.ThreadTS, rootPost.TS)
	}
	latest, ok, err := st.LatestPublishedReportForThread(ctx, "C1", rootPost.TS)
	if err != nil || !ok || latest.RequestID != req2ID {
		t.Fatalf("latest published report = (%+v, %v, %v), want req2ID=%s", latest, ok, err, req2ID)
	}

	// 3. Thread meta_chat -> DB NOT called, no new request row created, natural reply posted in thread.
	previewsBefore := exec.previewCount()
	execsBefore := exec.execCount()
	f.sendAppMention(t, "env_t_m2", 0, "Ev_thread_chat", "C1", "U1", "", "1700000030.000001", rootPost.TS, "<@U01BOT123> Bu sorgu nasıl hesaplandı?")
	_ = f.nextAck(t, 2*time.Second)
	chatPost := f.nextPost(t, 2*time.Second)
	h.Wait()

	if chatPost.ThreadTS != rootPost.TS || !strings.Contains(chatPost.Text, "adet toplamına göre sıraladım") {
		t.Fatalf("meta_chat post = %+v", chatPost)
	}
	if exec.previewCount() != previewsBefore || exec.execCount() != execsBefore {
		t.Fatalf("meta_chat touched DB: preview=%d->%d exec=%d->%d", previewsBefore, exec.previewCount(), execsBefore, exec.execCount())
	}
	if len(requestIDs(t, dbPath)) != 2 {
		t.Fatalf("meta_chat unexpectedly created a request row: count=%d", len(requestIDs(t, dbPath)))
	}
	if got := men.snapshot()[1].PriorReport; got == nil || got.Question != "Bunu ilk 3 ürünle sınırla" {
		t.Fatalf("meta_chat did not receive latest updated PriorReport: %+v", got)
	}
}

func TestMentionEphemeralPrivateIsolationNeverLeaksToOtherUsers(t *testing.T) {
	f := newFakeSlack(t)
	c := newTestConn(t, f)
	st, dbPath := openTestStore(t)

	men := &stubMentioner{}
	exec := &stubExecutor{}

	h := NewHandler(st, fixedGenerator("SELECT COUNT(*) FROM orders"), NewSender(f.client()), 30*time.Second)
	h.SetExecutor(exec, 20*time.Second)
	h.SetMentioner(men)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startConn(ctx, c, h.Bind(c))
	waitFor(t, 2*time.Second, func() bool { return c.Snapshot().Hello == 1 })

	// User A runs /query and chooses "Sadece Bana Göster" (ActionApprovePrivate).
	f.sendSlashCommand(t, "env_priv_q", 0, "C1", "U_ALICE", "Gizli ciromuz?")
	_ = f.nextAck(t, 2*time.Second)
	_ = f.nextResponse(t, 2*time.Second)
	h.Wait()

	reqID := requestIDs(t, dbPath)[0]
	f.sendBlockAction(t, "env_priv_act", 0, "C1", "1700000050.000001", "U_ALICE", ActionApprovePrivate, reqID)
	_ = f.nextAck(t, 2*time.Second)
	_ = f.nextResponse(t, 2*time.Second) // executing
	_ = f.nextResponse(t, 2*time.Second) // private result
	h.Wait()

	if f.postCount() != 0 {
		t.Fatalf("private approval posted %d channel messages, want 0", f.postCount())
	}

	// User B mentions @Yuna in the same channel/thread -> published_reports must be empty -> PriorReport == nil.
	f.sendAppMention(t, "env_priv_m", 0, "Ev_bob_probe", "C1", "U_BOB", "", "1700000051.000001", "1700000050.000001", "<@U01BOT123> Önceki raporu özetle")
	_ = f.nextAck(t, 2*time.Second)
	_ = f.nextPost(t, 2*time.Second)
	h.Wait()

	calls := men.snapshot()
	if len(calls) != 1 || calls[0].PriorReport != nil {
		t.Fatalf("private result leaked into PriorReport for another user: %+v", calls)
	}
}

func TestMentionEventIDIdempotencyAndBotSelfLoopGuard(t *testing.T) {
	f := newFakeSlack(t)
	c := newTestConn(t, f)
	st, _ := openTestStore(t)

	men := &stubMentioner{}
	h := NewHandler(st, fixedGenerator("SELECT 1"), NewSender(f.client()), 30*time.Second)
	h.SetMentioner(men)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startConn(ctx, c, h.Bind(c))
	waitFor(t, 2*time.Second, func() bool { return c.Snapshot().Hello == 1 })

	// Same Slack event_id delivered under TWO DIFFERENT envelope_ids -> Mention runs strictly once!
	f.sendAppMention(t, "env_ev_1", 0, "Ev_SAME_123", "C1", "U1", "", "1700000060.000001", "", "<@U01BOT123> Merhaba!")
	_ = f.nextAck(t, 2*time.Second)
	_ = f.nextPost(t, 2*time.Second)
	h.Wait()

	f.sendAppMention(t, "env_ev_2", 1, "Ev_SAME_123", "C1", "U1", "", "1700000060.000001", "", "<@U01BOT123> Merhaba!")
	_ = f.nextAck(t, 2*time.Second)
	h.Wait()

	// Bot self-mention (BotID != "") must be ignored completely.
	f.sendAppMention(t, "env_bot_1", 0, "Ev_BOT_999", "C1", "U_BOT", "B_SELF", "1700000061.000001", "", "<@U01BOT123> loop")
	_ = f.nextAck(t, 2*time.Second)
	h.Wait()

	if got := len(men.snapshot()); got != 1 {
		t.Fatalf("Mention calls = %d, want 1 (event_id dedupe + bot guard)", got)
	}
	if f.postCount() != 1 {
		t.Fatalf("chat.postMessage calls = %d, want 1", f.postCount())
	}
}

func TestOutOfScopeSlashUXAndDuplicateAckPayloadSuppression(t *testing.T) {
	f := newFakeSlack(t)
	c := newTestConn(t, f)
	st, _ := openTestStore(t)

	gen := &stubGenerator{
		fn: func(_ context.Context, _ ai.Request) (ai.Response, error) {
			return ai.Response{}, &ai.APIError{
				Code:    "OUT_OF_SCOPE",
				Status:  422,
				Message: "Yalnızca şirket verilerini sorgulayabilirim.",
			}
		},
	}
	h := NewHandler(st, gen, NewSender(f.client()), 30*time.Second)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startConn(ctx, c, h.Bind(c))
	waitFor(t, 2*time.Second, func() bool { return c.Snapshot().Hello == 1 })

	// 1. Fresh /query Merhaba! -> empty Ack (no stuck slash spinner) -> polite @Yuna guidance.
	f.sendSlashCommand(t, "env_oos_1", 0, "C1", "U1", "Merhaba Yuna!")
	ack1 := f.nextAck(t, 2*time.Second)
	resp := f.nextResponse(t, 2*time.Second)
	h.Wait()

	if len(ack1.Payload) != 0 {
		t.Errorf("fresh /query ack payload = %s, want empty (avoid stuck Slack slash placeholder)", ack1.Payload)
	}
	if !strings.Contains(resp.Text, "@Yuna") || strings.Contains(resp.Text, "şemayla cevaplanamıyor") {
		t.Errorf("OUT_OF_SCOPE notice = %q, want polite @Yuna guidance without schema error", resp.Text)
	}

	// 2. Duplicate envelope -> empty Ack and no second response.
	f.sendSlashCommand(t, "env_oos_1", 1, "C1", "U1", "Merhaba Yuna!")
	ackDup := f.nextAck(t, 2*time.Second)
	h.Wait()
	if len(ackDup.Payload) != 0 {
		t.Errorf("duplicate /query ack carried payload %s, want empty", ackDup.Payload)
	}
	if f.responseCount() != 1 {
		t.Errorf("response_url calls = %d, want 1", f.responseCount())
	}
}

func TestMentionThreadPrivateResultStaysInThreadOnly(t *testing.T) {
	f := newFakeSlack(t)
	c := newTestConn(t, f)
	st, dbPath := openTestStore(t)

	men := &stubMentioner{
		fn: func(_ context.Context, req ai.MentionRequest) (ai.MentionResponse, error) {
			return ai.MentionResponse{
				RequestID:   req.RequestID,
				Intent:      "sql_query",
				SQL:         "SELECT COUNT(*) AS adet FROM orders",
				SQLTables:   []string{"orders"},
				Explanation: "Toplam sipariş sayısını getirdim.",
				Model:       ai.Model{Provider: "fake", Name: "fake"},
				LatencyMS:   20,
			}, nil
		},
	}
	exec := &stubExecutor{}

	h := NewHandler(st, fixedGenerator("SELECT 1"), NewSender(f.client()), 30*time.Second)
	h.SetExecutor(exec, 20*time.Second)
	h.SetMentioner(men)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startConn(ctx, c, h.Bind(c))
	waitFor(t, 2*time.Second, func() bool { return c.Snapshot().Hello == 1 })

	const threadTS = "1700000123.000001"
	f.sendAppMention(t, "env_tp_1", 0, "Ev_tp_1", "C1", "U1", "", "1700000124.000001", threadTS, "<@U01BOT123> Bu ayın satışları?")
	_ = f.nextAck(t, 2*time.Second)
	approvalCard := f.nextEphemeral(t, 2*time.Second)
	h.Wait()

	if approvalCard.ThreadTS != threadTS {
		t.Fatalf("approval card thread_ts = %q, want %q", approvalCard.ThreadTS, threadTS)
	}

	reqID := requestIDs(t, dbPath)[0]
	f.sendBlockAction(t, "env_tp_act", 0, "C1", "1700000124.999999", "U1", ActionApprovePrivate, reqID)
	_ = f.nextAck(t, 2*time.Second)
	execResp := f.nextResponse(t, 2*time.Second)  // executing card via response_url
	privCard := f.nextEphemeral(t, 2*time.Second) // private result posted directly in thread
	delResp := f.nextResponse(t, 2*time.Second)   // delete_original cleans up executing card
	h.Wait()

	if !execResp.ReplaceOriginal {
		t.Errorf("executing card replace_original = false, want true")
	}
	if privCard.ThreadTS != threadTS || privCard.User != "U1" {
		t.Fatalf("private thread result = (user=%q thread_ts=%q), want (U1, %q)", privCard.User, privCard.ThreadTS, threadTS)
	}
	wire := string(privCard.Blocks)
	if strings.Contains(wire, `"type":"table"`) || !strings.Contains(wire, "Gömlek") {
		t.Errorf("private thread result must render monospace code table without TableBlock:\n%s", wire)
	}
	if !delResp.DeleteOriginal {
		t.Errorf("expected delete_original=true on response_url after thread ephemeral delivery, got %+v", delResp)
	}
	if f.postCount() != 0 {
		t.Errorf("chat.postMessage calls = %d, want 0 (private result)", f.postCount())
	}
	if _, ok, err := st.LatestPublishedReportForThread(ctx, "C1", threadTS); err != nil || ok {
		t.Fatalf("private thread result leaked into published_reports: ok=%v err=%v", ok, err)
	}
}

func TestMentionBestEffortReactionsAddRemoveAndSurvive429(t *testing.T) {
	t.Run("adds and removes eyes reaction around mention", func(t *testing.T) {
		f := newFakeSlack(t)
		c := newTestConn(t, f)
		st, _ := openTestStore(t)

		men := &stubMentioner{}
		h := NewHandler(st, fixedGenerator("SELECT 1"), NewSender(f.client()), 30*time.Second)
		h.SetMentioner(men)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		startConn(ctx, c, h.Bind(c))
		waitFor(t, 2*time.Second, func() bool { return c.Snapshot().Hello == 1 })

		f.sendAppMention(t, "env_rx_1", 0, "Ev_rx_1", "C1", "U1", "", "1700000070.000001", "", "<@U01BOT123> Selam")
		_ = f.nextAck(t, 2*time.Second)
		addEv := f.nextReaction(t, 2*time.Second)
		_ = f.nextPost(t, 2*time.Second)
		remEv := f.nextReaction(t, 2*time.Second)
		h.Wait()

		if addEv.Op != "add" || addEv.Name != "eyes" || addEv.TS != "1700000070.000001" {
			t.Errorf("add reaction = %+v, want add eyes", addEv)
		}
		if remEv.Op != "remove" || remEv.Name != "eyes" || remEv.TS != "1700000070.000001" {
			t.Errorf("remove reaction = %+v, want remove eyes", remEv)
		}
	})

	t.Run("reactions 429 never blocks or drops @Yuna reply", func(t *testing.T) {
		f := newFakeSlack(t)
		f.failReaction429 = true
		c := newTestConn(t, f)
		st, _ := openTestStore(t)

		men := &stubMentioner{}
		h := NewHandler(st, fixedGenerator("SELECT 1"), NewSender(f.client()), 30*time.Second)
		h.SetMentioner(men)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		startConn(ctx, c, h.Bind(c))
		waitFor(t, 2*time.Second, func() bool { return c.Snapshot().Hello == 1 })

		started := time.Now()
		f.sendAppMention(t, "env_rx_429", 0, "Ev_rx_429", "C1", "U1", "", "1700000071.000001", "", "<@U01BOT123> Selam")
		_ = f.nextAck(t, 2*time.Second)
		post := f.nextPost(t, 2*time.Second)
		h.Wait()

		if post.Text != "Merhaba!" {
			t.Fatalf("reply = %q, want Merhaba!", post.Text)
		}
		if elapsed := time.Since(started); elapsed > 1500*time.Millisecond {
			t.Errorf("429 reaction blocked mention flow for %s (must not retry)", elapsed)
		}
	})
}

func TestMentionThreadHistoryAndExecRetryPreservesRewriteContext(t *testing.T) {
	f := newFakeSlack(t)
	c := newTestConn(t, f)
	st, dbPath := openTestStore(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Seed 2 prior published reports in thread T1 so thread_history has compressed turns + tables.
	threadTS := "1700000500.000001"
	seedReport := func(msgTS, q, sql string, tables []string) {
		r, err := st.Create(ctx, store.NewRequest{
			SlackUser:     "U1",
			Question:      q,
			ChannelID:     "C1",
			ThreadTS:      threadTS,
			SourceSurface: store.SourceSurfaceMention,
		}, time.Now())
		if err != nil {
			t.Fatalf("seed Create: %v", err)
		}
		if _, err := st.SavePublishedReport(ctx, store.NewPublishedReport{
			RequestID:    r.ID,
			ChannelID:    "C1",
			RootThreadTS: threadTS,
			MessageTS:    msgTS,
			SlackUser:    "U1",
			Question:     q,
			SQL:          sql,
			Columns:      []string{"urun_adi", "satilan_adet"},
			Tables:       tables,
			RowCount:     5,
		}, time.Now()); err != nil {
			t.Fatalf("seed SavePublishedReport: %v", err)
		}
	}
	seedReport(threadTS, "2025 Ocak en çok satan 5 ürün?", "SELECT p.name, SUM(oi.quantity) FROM orders o JOIN order_items oi ON oi.order_id = o.id JOIN products p ON p.id = oi.product_id GROUP BY p.name", []string{"order_items", "orders", "products"})
	seedReport("1700000505.000001", "peki Şubat için?", "SELECT p.name, SUM(oi.quantity) FROM orders o JOIN order_items oi ON oi.order_id = o.id JOIN products p ON p.id = oi.product_id WHERE o.order_date >= DATE '2025-02-01' GROUP BY p.name", []string{"order_items", "orders", "products"})

	isFollow := true
	const wantStandalone = "2025 Şubat ayında en çok satan 5 ürünün müşteri şehrine göre satış adedi"
	men := &stubMentioner{
		fn: func(_ context.Context, req ai.MentionRequest) (ai.MentionResponse, error) {
			if req.PreviousAttempt != nil {
				return ai.MentionResponse{
					RequestID:       req.RequestID,
					Intent:          "sql_query",
					SQL:             "SELECT c.segment, p.name, SUM(oi.quantity) FROM orders o JOIN customers c ON c.id = o.customer_id JOIN order_items oi ON oi.order_id = o.id JOIN products p ON p.id = oi.product_id GROUP BY c.segment, p.name",
					SQLTables:       []string{"customers", "order_items", "orders", "products"},
					Explanation:     "Düzeltilmiş kırılım sorgusu.",
					Rewritten:       true,
					IsFollowup:      &isFollow,
					StandaloneQuery: wantStandalone,
					RewriteKeywords: []string{"müşteri", "şehir", "satış adedi"},
					Model:           ai.Model{Provider: "fake", Name: "fake"},
					LatencyMS:       20,
				}, nil
			}
			return ai.MentionResponse{
				RequestID:       req.RequestID,
				Intent:          "sql_query",
				SQL:             "SELECT c.city, p.name, SUM(oi.quantity) FROM orders o JOIN customers c ON c.id = o.customer_id JOIN order_items oi ON oi.order_id = o.id JOIN products p ON p.id = oi.product_id GROUP BY c.city, p.name",
				SQLTables:       []string{"customers", "order_items", "orders", "products"},
				Explanation:     "Şehir kırılımı.",
				Rewritten:       true,
				IsFollowup:      &isFollow,
				StandaloneQuery: wantStandalone,
				RewriteKeywords: []string{"müşteri", "şehir", "satış adedi"},
				Model:           ai.Model{Provider: "fake", Name: "fake"},
				LatencyMS:       25,
			}, nil
		},
	}

	// Execute fails once with retryable PG 42703 (undefined column) to trigger retryAfterExecFailure.
	var execAttempt int
	exec := &stubExecutor{
		execFn: func(_ context.Context, a dbexec.Artifact) (dbexec.Result, error) {
			execAttempt++
			if execAttempt == 1 {
				return dbexec.Result{}, &pgconn.PgError{Code: "42703", Message: `column c.city does not exist`}
			}
			return dbexec.Result{Columns: []string{"segment", "name", "adet"}, Rows: [][]string{{"Bireysel", "Kulaklık", "12"}}, RowCount: 1}, nil
		},
	}

	h := NewHandler(st, fixedGenerator("SELECT 1"), NewSender(f.client()), 30*time.Second)
	h.SetExecutor(exec, 20*time.Second)
	h.SetMentioner(men)

	startConn(ctx, c, h.Bind(c))
	waitFor(t, 2*time.Second, func() bool { return c.Snapshot().Hello == 1 })

	// 1. Follow-up mention in thread -> must carry ThreadHistory (2 turns) + PriorReport.Tables + redact PII before Mention!
	f.sendAppMention(t, "env_rw_1", 0, "Ev_rw_1", "C1", "U1", "", "1700000510.000001", threadTS, "<@U01BOT123> bunu şehre göre böl (ali@firma.com)")
	_ = f.nextAck(t, 2*time.Second)
	_ = f.nextEphemeral(t, 2*time.Second)
	h.Wait()

	calls := men.snapshot()
	if len(calls) != 1 {
		t.Fatalf("initial Mention calls = %d, want 1", len(calls))
	}
	if strings.Contains(calls[0].Message, "ali@firma.com") || !strings.Contains(calls[0].Message, "[REDACTED_EMAIL]") {
		t.Fatalf("PII must be redacted BEFORE Mention/rewriter: got %q", calls[0].Message)
	}
	if calls[0].PriorReport == nil || len(calls[0].PriorReport.Tables) != 3 {
		t.Fatalf("PriorReport.Tables missing: %+v", calls[0].PriorReport)
	}
	if len(calls[0].ThreadHistory) != 2 || calls[0].ThreadHistory[0].Question != "2025 Ocak en çok satan 5 ürün?" || calls[0].ThreadHistory[1].Question != "peki Şubat için?" {
		t.Fatalf("ThreadHistory = %+v, want 2 chronological turns", calls[0].ThreadHistory)
	}

	// 2. User approves -> Execute fails with 42703 -> retryAfterExecFailure must send preserved RewriteContext + ThreadHistory!
	allIDs := requestIDs(t, dbPath)
	reqID := allIDs[len(allIDs)-1]
	f.sendBlockAction(t, "env_rw_act", 0, "C1", "1700000510.999999", "U1", ActionApproveChannel, reqID)
	_ = f.nextAck(t, 2*time.Second)
	_ = f.nextResponse(t, 2*time.Second) // executing
	_ = f.nextResponse(t, 2*time.Second) // retrying
	_ = f.nextResponse(t, 2*time.Second) // updated approval card
	h.Wait()

	calls = men.snapshot()
	if len(calls) != 2 {
		t.Fatalf("Mention calls after exec retry = %d, want 2", len(calls))
	}
	retryCall := calls[1]
	if retryCall.PreviousAttempt == nil {
		t.Fatalf("retry call missing PreviousAttempt")
	}
	if retryCall.RewriteContext == nil || !retryCall.RewriteContext.IsFollowup || retryCall.RewriteContext.StandaloneQuery != wantStandalone {
		t.Fatalf("retryAfterExecFailure lost RewriteContext: %+v", retryCall.RewriteContext)
	}
	if len(retryCall.ThreadHistory) != 2 {
		t.Fatalf("retryAfterExecFailure lost ThreadHistory: %+v", retryCall.ThreadHistory)
	}
}
