package slack

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/slack-go/slack"
	"github.com/slack-go/slack/slackevents"
	"github.com/slack-go/slack/socketmode"

	"github.com/ozguragain/yuna/orchestrator/internal/ai"
	"github.com/ozguragain/yuna/orchestrator/internal/dbexec"
	"github.com/ozguragain/yuna/orchestrator/internal/resultcache"
	"github.com/ozguragain/yuna/orchestrator/internal/store"
)

type stubAnalyzer struct {
	mu   sync.Mutex
	reqs []ai.AnalyzeRequest
	fn   func(context.Context, ai.AnalyzeRequest) (ai.AnalyzeResponse, error)
}

func (s *stubAnalyzer) Analyze(ctx context.Context, req ai.AnalyzeRequest) (ai.AnalyzeResponse, error) {
	s.mu.Lock()
	s.reqs = append(s.reqs, req)
	fn := s.fn
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return ai.AnalyzeResponse{
		RequestID:  req.RequestID,
		Mode:       req.Mode,
		Summary:    "Toplam 1.000 adet satışta Laptop Pro %43 payla lider.",
		FidelityOK: true,
		Model:      ai.Model{Provider: "self_hosted", Name: "test-model"},
		LatencyMS:  25,
	}, nil
}

func (s *stubAnalyzer) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.reqs)
}

func (s *stubAnalyzer) snapshot() []ai.AnalyzeRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]ai.AnalyzeRequest(nil), s.reqs...)
}

type memPoster struct {
	mu            sync.Mutex
	threadTexts   []string
	channelBlocks [][]slack.Block
	privateBlocks [][]slack.Block
	nextTS        int
}

func (p *memPoster) Post(_ context.Context, _, text string) error {
	p.mu.Lock()
	p.threadTexts = append(p.threadTexts, text)
	p.mu.Unlock()
	return nil
}

func (p *memPoster) PostInThread(_ context.Context, _, _, text string) error {
	p.mu.Lock()
	p.threadTexts = append(p.threadTexts, text)
	p.mu.Unlock()
	return nil
}

func (p *memPoster) PostBlocks(_ context.Context, _, _ string, blocks ...slack.Block) (string, error) {
	return p.PostBlocksInThread(context.Background(), "", "", "", blocks...)
}

func (p *memPoster) PostBlocksInThread(_ context.Context, _, _, _ string, blocks ...slack.Block) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.nextTS++
	p.channelBlocks = append(p.channelBlocks, blocks)
	return "1700000001.000" + string(rune('0'+p.nextTS)), nil
}

func (p *memPoster) UpdateBlocks(_ context.Context, _, _, _ string, blocks ...slack.Block) error {
	p.mu.Lock()
	p.privateBlocks = append(p.privateBlocks, blocks)
	p.mu.Unlock()
	return nil
}

func (p *memPoster) PostEphemeral(_ context.Context, _, _, text string) error {
	p.mu.Lock()
	p.threadTexts = append(p.threadTexts, text)
	p.mu.Unlock()
	return nil
}

func (p *memPoster) PostEphemeralBlocks(_ context.Context, _, _, _ string, blocks ...slack.Block) error {
	p.mu.Lock()
	p.privateBlocks = append(p.privateBlocks, blocks)
	p.mu.Unlock()
	return nil
}

func (p *memPoster) PostEphemeralBlocksInThread(_ context.Context, _, _, _, _ string, blocks ...slack.Block) error {
	p.mu.Lock()
	p.privateBlocks = append(p.privateBlocks, blocks)
	p.mu.Unlock()
	return nil
}

func (p *memPoster) PostEphemeralResponse(_ context.Context, _, text string) error {
	p.mu.Lock()
	p.threadTexts = append(p.threadTexts, text)
	p.mu.Unlock()
	return nil
}

func (p *memPoster) PostResponseBlocks(_ context.Context, _, _ string, _ bool, blocks ...slack.Block) error {
	p.mu.Lock()
	p.privateBlocks = append(p.privateBlocks, blocks)
	p.mu.Unlock()
	return nil
}

func (p *memPoster) DeleteResponse(_ context.Context, _ string) error { return nil }

func blocksJSON(t *testing.T, blocks []slack.Block) string {
	t.Helper()
	b, err := json.Marshal(blocks)
	if err != nil {
		t.Fatalf("marshal blocks: %v", err)
	}
	return string(b)
}

func seedPendingRequest(t *testing.T, st *store.Store, now time.Time) store.Request {
	t.Helper()
	req, err := st.Create(context.Background(), store.NewRequest{
		SlackUser:     "U_ALICE",
		Question:      "2025 Haziran en çok satan 3 ürün?",
		ChannelID:     "C_SALES",
		SourceSurface: store.SourceSurfaceSlashQuery,
		ActorRole:     store.DefaultActorRole,
	}, now)
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}
	err = st.SetPending(context.Background(), req.ID, store.Artifact{
		Kind:        "query",
		Tool:        "postgres.query",
		SQL:         "SELECT name, SUM(qty) AS total_qty FROM orders GROUP BY name LIMIT 3",
		Tables:      []string{"orders"},
		Explanation: "En çok satan 3 ürün.",
	}, now.Add(15*time.Minute), now)
	if err != nil {
		t.Fatalf("store.SetPending: %v", err)
	}
	return req
}

func sampleExecResult() dbexec.Result {
	return dbexec.Result{
		Columns: []string{"name", "total_qty"},
		Rows: [][]string{
			{"Laptop Pro", "430"},
			{"Phone X", "320"},
			{"Tablet S", "250"},
		},
		RowCount: 3,
		Duration: 24 * time.Millisecond,
	}
}

func fireApproveAction(h *Handler, envID, actionID, reqID, userID string) {
	cb := slack.InteractionCallback{
		Type:        slack.InteractionTypeBlockActions,
		User:        slack.User{ID: userID},
		ResponseURL: "https://hooks.slack.invalid/resp",
	}
	cb.Channel.ID = "C_SALES"
	cb.Message.Timestamp = "1700000000.000100"
	cb.ActionCallback.BlockActions = []*slack.BlockAction{
		{ActionID: actionID, Value: reqID},
	}
	h.HandleEvent(context.Background(), nil, socketmode.Event{
		Type:    socketmode.EventTypeInteractive,
		Request: &socketmode.Request{EnvelopeID: envID},
		Data:    cb,
	})
	h.Wait()
}

func fireMentionEvent(h *Handler, eventID, userID, threadTS, text string) {
	ev := &slackevents.AppMentionEvent{
		User:            userID,
		Channel:         "C_SALES",
		TimeStamp:       "1700000100.000100",
		ThreadTimeStamp: threadTS,
		Text:            "<@U_YUNA> " + text,
	}
	h.HandleEvent(context.Background(), nil, socketmode.Event{
		Type:    socketmode.EventTypeEventsAPI,
		Request: &socketmode.Request{EnvelopeID: "env_" + eventID},
		Data: slackevents.EventsAPIEvent{
			Type:       slackevents.CallbackEvent,
			InnerEvent: slackevents.EventsAPIInnerEvent{Type: "app_mention", Data: ev},
			Data:       &slackevents.EventsAPICallbackEvent{EventID: eventID},
		},
	})
	h.Wait()
}

func TestAnalyzeCleanCardAndZeroEgressInlineInsight(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	st, _ := openTestStore(t)
	req := seedPendingRequest(t, st, now)

	poster := &memPoster{}
	analyzer := &stubAnalyzer{}
	exec := &stubExecutor{execFn: func(context.Context, dbexec.Artifact) (dbexec.Result, error) { return sampleExecResult(), nil }}
	rc := resultcache.New(30*time.Minute, 50, 32)

	h := NewHandler(st, &stubGenerator{}, poster, 30*time.Second)
	h.now = func() time.Time { return now }
	h.SetExecutor(exec, 20*time.Second)
	h.SetAnalyzer(analyzer)
	h.SetResultCache(rc)
	// external_api without opt-in -> zero-egress local deterministic summary.
	h.SetAnalysisPolicy("external_api", false, 8*time.Second, 50)

	fireApproveAction(h, "env_pub1", ActionApproveChannel, req.ID, "U_ALICE")

	if analyzer.count() != 0 {
		t.Fatalf("expected 0 Analyze calls under zero-egress policy, got %d", analyzer.count())
	}
	if len(poster.channelBlocks) != 1 {
		t.Fatalf("expected 1 channel card, got %d", len(poster.channelBlocks))
	}
	raw := blocksJSON(t, poster.channelBlocks[0])
	if strings.Contains(raw, "SELECT name") {
		t.Fatalf("clean report card must NOT include raw SQL block: %s", raw)
	}
	if !strings.Contains(raw, "Laptop Pro") || !strings.Contains(raw, "%43") {
		t.Fatalf("expected deterministic inline summary with leader & share in card: %s", raw)
	}
	if !strings.Contains(raw, localInsightPrivacyNote) {
		t.Fatalf("expected zero-egress privacy note in footer: %s", raw)
	}
	if rc.Len() != 1 || rc.TurnBucketsLen() != 1 {
		t.Fatalf("expected cache & thread_turns populated, got len=%d turns=%d", rc.Len(), rc.TurnBucketsLen())
	}
}

func TestAnalyzeFastPathNegativeGuardAndMultiUserThreadTurns(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	st, _ := openTestStore(t)
	req := seedPendingRequest(t, st, now)

	poster := &memPoster{}
	analyzer := &stubAnalyzer{
		fn: func(_ context.Context, r ai.AnalyzeRequest) (ai.AnalyzeResponse, error) {
			return ai.AnalyzeResponse{
				RequestID:  r.RequestID,
				Mode:       r.Mode,
				Summary:    "<!channel> Toplam 1.000 adet satışta Laptop Pro %43 payla lider.",
				Highlights: []string{"<!here> Phone X %32 pay aldı."},
				FidelityOK: true,
				Model:      ai.Model{Provider: "self_hosted", Name: "local-14b"},
				LatencyMS:  40,
			}, nil
		},
	}
	mentioner := &stubMentioner{
		fn: func(_ context.Context, r ai.MentionRequest) (ai.MentionResponse, error) {
			return ai.MentionResponse{
				RequestID:   r.RequestID,
				Intent:      "sql_query",
				SQL:         "SELECT status, COUNT(*) FROM orders GROUP BY status",
				SQLTables:   []string{"orders"},
				Explanation: "Sipariş durum kırılımı.",
				Model:       ai.Model{Provider: "self_hosted", Name: "local-14b"},
				LatencyMS:   35,
			}, nil
		},
	}
	exec := &stubExecutor{execFn: func(context.Context, dbexec.Artifact) (dbexec.Result, error) { return sampleExecResult(), nil }}
	rc := resultcache.New(30*time.Minute, 50, 32)

	h := NewHandler(st, &stubGenerator{}, poster, 30*time.Second)
	h.now = func() time.Time { return now }
	h.SetExecutor(exec, 20*time.Second)
	h.SetAnalyzer(analyzer)
	h.SetMentioner(mentioner)
	h.SetResultCache(rc)
	h.SetAnalysisPolicy("self_hosted", false, 8*time.Second, 50)

	// 1. Alice publishes report (triggers 1 inline analyze call).
	fireApproveAction(h, "env_pub2", ActionApproveChannel, req.ID, "U_ALICE")
	if analyzer.count() != 1 || analyzer.snapshot()[0].Mode != "inline" {
		t.Fatalf("expected 1 inline Analyze call, got %+v", analyzer.snapshot())
	}
	// Broadcast mention must be sanitized in card.
	if strings.Contains(blocksJSON(t, poster.channelBlocks[0]), "<!channel>") {
		t.Fatal("<!channel> leaked into channel card")
	}

	// 2. Bob asks a standard summary question in the report thread -> Fast-Path (0 Mention calls, 1 deep Analyze call).
	threadTS := "1700000001.0001"
	fireMentionEvent(h, "ev_fp1", "U_BOB", threadTS, "Bunu kısaca özetle")
	if len(mentioner.snapshot()) != 0 {
		t.Fatalf("fast-path must bypass /v1/mention, got %d calls", len(mentioner.snapshot()))
	}
	if analyzer.count() != 2 || analyzer.snapshot()[1].Mode != "deep" {
		t.Fatalf("expected 2nd Analyze call in deep mode, got %d", analyzer.count())
	}
	deepCard := blocksJSON(t, poster.channelBlocks[1])
	if strings.Contains(deepCard, "<!channel>") || strings.Contains(deepCard, "<!here>") {
		t.Fatalf("broadcast mentions leaked into deep analysis card: %s", deepCard)
	}

	// 3. Carol asks a diagnostic "why" question -> negative guard skips fast-path, calls /v1/mention with thread_turns!
	fireMentionEvent(h, "ev_diag1", "U_CAROL", threadTS, "Bu ay satışlar neden düşük?")
	mCalls := mentioner.snapshot()
	if len(mCalls) != 1 {
		t.Fatalf("diagnostic question must call /v1/mention, got %d calls", len(mCalls))
	}
	if len(mCalls[0].ThreadTurns) < 2 {
		t.Fatalf("expected multi-user thread_turns passed to /v1/mention, got %+v", mCalls[0].ThreadTurns)
	}
}

func TestAnalyzeEphemeralIsolationAndCacheMissNeverRequeriesDB(t *testing.T) {
	curNow := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	st, _ := openTestStore(t)
	req := seedPendingRequest(t, st, curNow)

	poster := &memPoster{}
	exec := &stubExecutor{execFn: func(context.Context, dbexec.Artifact) (dbexec.Result, error) { return sampleExecResult(), nil }}
	rc := resultcache.New(30*time.Minute, 50, 32)
	mentioner := &stubMentioner{
		fn: func(_ context.Context, r ai.MentionRequest) (ai.MentionResponse, error) {
			return ai.MentionResponse{
				RequestID: r.RequestID,
				Intent:    "analyze_result",
				Model:     ai.Model{Provider: "self_hosted", Name: "local-14b"},
				LatencyMS: 20,
			}, nil
		},
	}

	h := NewHandler(st, &stubGenerator{}, poster, 30*time.Second)
	h.now = func() time.Time { return curNow }
	h.SetExecutor(exec, 20*time.Second)
	h.SetMentioner(mentioner)
	h.SetResultCache(rc)
	h.SetAnalysisPolicy("external_api", false, 8*time.Second, 50)

	// 1. Private approval -> inline insight shown privately, ZERO entries in resultCache or thread_turns.
	fireApproveAction(h, "env_priv1", ActionApprovePrivate, req.ID, "U_ALICE")
	if rc.Len() != 0 || rc.TurnBucketsLen() != 0 {
		t.Fatalf("private result must NEVER touch resultCache or thread_turns: len=%d turns=%d", rc.Len(), rc.TurnBucketsLen())
	}

	// 2. Publish a public report, then advance clock past 30m TTL -> cache miss must NEVER re-query Postgres.
	req2 := seedPendingRequest(t, st, curNow)
	fireApproveAction(h, "env_pub3", ActionApproveChannel, req2.ID, "U_ALICE")
	execCountBefore := exec.execCount()

	curNow = curNow.Add(31 * time.Minute)
	fireMentionEvent(h, "ev_miss1", "U_BOB", "1700000001.0001", "İlk 3 ürünün payı ne?")

	if exec.execCount() != execCountBefore {
		t.Fatalf("cache miss must NEVER silently re-query Postgres: before=%d after=%d", execCountBefore, exec.execCount())
	}
	foundMiss := false
	for _, txt := range poster.threadTexts {
		if strings.Contains(txt, "bellek süresi") {
			foundMiss = true
		}
	}
	if !foundMiss {
		t.Fatalf("expected cache-miss message in threadTexts, got %+v", poster.threadTexts)
	}
}

func TestInlineAnalyzeTimeoutStillDeliversFreshContextCard(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	st, _ := openTestStore(t)
	req := seedPendingRequest(t, st, now)

	ctxChecked := false
	poster := &ctxCheckingPoster{
		memPoster: &memPoster{},
		onPost: func(ctx context.Context) error {
			ctxChecked = true
			return ctx.Err()
		},
	}
	analyzer := &stubAnalyzer{
		fn: func(ctx context.Context, _ ai.AnalyzeRequest) (ai.AnalyzeResponse, error) {
			<-ctx.Done()
			return ai.AnalyzeResponse{}, ctx.Err()
		},
	}
	exec := &stubExecutor{execFn: func(context.Context, dbexec.Artifact) (dbexec.Result, error) { return sampleExecResult(), nil }}

	h := NewHandler(st, &stubGenerator{}, poster, 30*time.Second)
	h.now = func() time.Time { return now }
	h.SetExecutor(exec, 20*time.Second)
	h.SetAnalyzer(analyzer)
	h.SetAnalysisPolicy("self_hosted", false, 50*time.Millisecond, 50)

	fireApproveAction(h, "env_to1", ActionApproveChannel, req.ID, "U_ALICE")

	if !ctxChecked {
		t.Fatal("expected channel post after inline analyze timeout")
	}
	if len(poster.channelBlocks) != 1 {
		t.Fatalf("expected 1 fallback channel card delivered, got %d", len(poster.channelBlocks))
	}
	raw := blocksJSON(t, poster.channelBlocks[0])
	if !strings.Contains(raw, localInsightFallbackNote) {
		t.Fatalf("expected local fallback note in card: %s", raw)
	}
}

type ctxCheckingPoster struct {
	*memPoster
	onPost func(context.Context) error
}

func (p *ctxCheckingPoster) PostBlocksInThread(ctx context.Context, ch, ts, fb string, blocks ...slack.Block) (string, error) {
	if err := p.onPost(ctx); err != nil {
		return "", err
	}
	return p.memPoster.PostBlocksInThread(ctx, ch, ts, fb, blocks...)
}
