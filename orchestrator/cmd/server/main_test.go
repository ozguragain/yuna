package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/ozguragain/yuna/orchestrator/internal/admin"
	"github.com/ozguragain/yuna/orchestrator/internal/config"
	"github.com/ozguragain/yuna/orchestrator/internal/resultcache"
	yunaslack "github.com/ozguragain/yuna/orchestrator/internal/slack"
	"github.com/ozguragain/yuna/orchestrator/internal/store"
)

func TestSlackHealth(t *testing.T) {
	start := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)

	cases := []struct {
		name      string
		enabled   bool
		now       time.Time
		snaps     []yunaslack.Snapshot
		wantState string
		wantConns int
	}{
		{
			name:      "disabled",
			enabled:   false,
			now:       start.Add(time.Minute),
			wantState: "disabled",
			wantConns: 0,
		},
		{
			name:      "connecting_within_grace",
			enabled:   true,
			now:       start.Add(10 * time.Second),
			snaps:     []yunaslack.Snapshot{{Name: "conn-1"}, {Name: "conn-2"}},
			wantState: "connecting",
			wantConns: 0,
		},
		{
			name:      "degraded_after_grace",
			enabled:   true,
			now:       start.Add(31 * time.Second),
			snaps:     []yunaslack.Snapshot{{Name: "conn-1"}, {Name: "conn-2"}},
			wantState: "degraded",
			wantConns: 0,
		},
		{
			name:    "up_one_connection",
			enabled: true,
			now:     start.Add(5 * time.Second),
			snaps: []yunaslack.Snapshot{
				{Name: "conn-1", Online: true, Hello: 1},
				{Name: "conn-2"},
			},
			wantState: "up",
			wantConns: 1,
		},
		{
			name:    "up_two_connections",
			enabled: true,
			now:     start.Add(5 * time.Second),
			snaps: []yunaslack.Snapshot{
				{Name: "conn-1", Online: true, Hello: 1},
				{Name: "conn-2", Online: true, Hello: 1},
			},
			wantState: "up",
			wantConns: 2,
		},
		{
			name:    "degraded_after_drop",
			enabled: true,
			now:     start.Add(time.Minute),
			snaps: []yunaslack.Snapshot{
				{Name: "conn-1", Online: false, Hello: 1},
				{Name: "conn-2", Online: false, Hello: 1},
			},
			wantState: "degraded",
			wantConns: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			state, conns := slackHealth(tc.enabled, start, tc.now, tc.snaps)
			if state != tc.wantState || conns != tc.wantConns {
				t.Errorf("slackHealth = (%q, %d), want (%q, %d)", state, conns, tc.wantState, tc.wantConns)
			}
		})
	}
}

func TestServerDisabledSlackAndGracefulShutdown(t *testing.T) {
	before := runtime.NumGoroutine()

	aiURL, _ := url.Parse("http://127.0.0.1:8000")
	cfg := config.Config{
		Health: config.Health{Addr: "127.0.0.1:0"},
		Store:  config.Store{Path: filepath.Join(t.TempDir(), "state.db")},
		AI: config.AI{
			BaseURL: aiURL,
			Token:   config.Secret("0123456789abcdef"),
			Timeout: 5 * time.Second,
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ready := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, cfg, ready)
	}()

	var addr string
	select {
	case addr = <-ready:
	case err := <-done:
		t.Fatalf("run exited early: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("server did not become ready within 2s")
	}

	client := &http.Client{
		Transport: &http.Transport{DisableKeepAlives: true},
		Timeout:   2 * time.Second,
	}
	resp, err := client.Get("http://" + addr + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var body healthResponse
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode /healthz: %v", err)
	}
	if body.Status != "ok" || body.Slack != "disabled" || body.SlackConnections != 0 || body.Postgres != "disabled" {
		t.Fatalf("/healthz = %+v, want {ok disabled 0 disabled}", body)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run returned %v on cancel, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("run did not shut down within 2s")
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if runtime.NumGoroutine() <= before+2 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Errorf("goroutines = %d, want <= %d", runtime.NumGoroutine(), before+2)
}

func TestRunMaintenanceSweepsAndPrunes(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	base := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	req, err := st.Create(ctx, store.NewRequest{SlackUser: "U1", Question: "q"}, base)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := st.SetPending(ctx, req.ID, store.Artifact{
		Kind: "query",
		Tool: "postgres.query",
		SQL:  "SELECT 1",
	}, base.Add(15*time.Minute), base); err != nil {
		t.Fatalf("SetPending: %v", err)
	}
	if _, err := st.MarkSeen(ctx, "env_old", "slash", base.Add(-25*time.Hour)); err != nil {
		t.Fatalf("MarkSeen: %v", err)
	}

	var mu sync.Mutex
	calls := 0
	nowFn := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		calls++
		if calls == 1 {
			return base
		}
		return base.Add(2 * time.Hour)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		runMaintenance(ctx, st, nil, 10*time.Millisecond, time.Hour, nowFn)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		got, err := st.Get(ctx, req.ID)
		if err == nil && got.Status == store.StatusExpired {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	got, err := st.Get(ctx, req.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != store.StatusExpired {
		t.Fatalf("status = %s, want %s", got.Status, store.StatusExpired)
	}

	// Verify old envelope was pruned so it can be recorded as fresh again.
	fresh, err := st.MarkSeen(ctx, "env_old", "slash", base.Add(20*time.Minute))
	if err != nil || !fresh {
		t.Fatalf("MarkSeen after prune = (%v, %v), want (true, nil)", fresh, err)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("runMaintenance did not exit on cancel")
	}
}

func TestServerRecoversOrphanGeneratingOnBoot(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "state.db")

	// Seed an in-flight GENERATING row as if the previous process crashed mid-LLM call.
	seedStore, err := store.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("seed store.Open: %v", err)
	}
	orphan, err := seedStore.Create(
		context.Background(),
		store.NewRequest{SlackUser: "U1", Question: "in-flight question"},
		time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC),
	)
	if err != nil {
		t.Fatalf("seed Create: %v", err)
	}
	if err := seedStore.Close(); err != nil {
		t.Fatalf("seed Close: %v", err)
	}

	aiURL, _ := url.Parse("http://127.0.0.1:8000")
	cfg := config.Config{
		Health: config.Health{Addr: "127.0.0.1:0"},
		Store:  config.Store{Path: dbPath},
		AI: config.AI{
			BaseURL: aiURL,
			Token:   config.Secret("0123456789abcdef"),
			Timeout: 5 * time.Second,
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, cfg, ready)
	}()

	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("run exited early: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("server did not start within 2s")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("run returned %v, want nil", err)
	}

	verifyStore, err := store.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("verify store.Open: %v", err)
	}
	defer verifyStore.Close()

	got, err := verifyStore.Get(context.Background(), orphan.ID)
	if err != nil {
		t.Fatalf("verify Get: %v", err)
	}
	if got.Status != store.StatusFailed {
		t.Errorf("orphan status after boot = %s, want %s", got.Status, store.StatusFailed)
	}
	if got.DecidedAt == nil {
		t.Error("orphan decided_at is nil after recovery")
	}
}

func TestServerRecoversOrphanExecutingOnBoot(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "state.db")

	base := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	seedStore, err := store.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("seed store.Open: %v", err)
	}
	req, err := seedStore.Create(context.Background(), store.NewRequest{SlackUser: "U1", Question: "in-flight exec"}, base)
	if err != nil {
		t.Fatalf("seed Create: %v", err)
	}
	if err := seedStore.SetPending(context.Background(), req.ID, store.Artifact{
		Kind: "query",
		Tool: "postgres.query",
		SQL:  "SELECT 1",
	}, base.Add(15*time.Minute), base); err != nil {
		t.Fatalf("seed SetPending: %v", err)
	}
	if _, err := seedStore.Claim(context.Background(), req.ID, base.Add(time.Minute)); err != nil {
		t.Fatalf("seed Claim: %v", err)
	}
	if err := seedStore.Close(); err != nil {
		t.Fatalf("seed Close: %v", err)
	}

	aiURL, _ := url.Parse("http://127.0.0.1:8000")
	cfg := config.Config{
		Health: config.Health{Addr: "127.0.0.1:0"},
		Store:  config.Store{Path: dbPath},
		AI: config.AI{
			BaseURL: aiURL,
			Token:   config.Secret("0123456789abcdef"),
			Timeout: 5 * time.Second,
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, cfg, ready)
	}()

	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("run exited early: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("server did not start within 2s")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("run returned %v, want nil", err)
	}

	verifyStore, err := store.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("verify store.Open: %v", err)
	}
	defer verifyStore.Close()

	got, err := verifyStore.Get(context.Background(), req.ID)
	if err != nil {
		t.Fatalf("verify Get: %v", err)
	}
	if got.Status != store.StatusFailed {
		t.Errorf("orphan executing status = %s, want FAILED", got.Status)
	}
	audits, err := verifyStore.AuditFor(context.Background(), req.ID)
	if err != nil {
		t.Fatalf("verify AuditFor: %v", err)
	}
	if len(audits) != 1 || audits[0].Kind != store.AuditKindExecution || audits[0].Err == "" {
		t.Errorf("audits = %+v, want 1 recovery execution audit with error", audits)
	}
}

func TestBuildAdminHandlerWiringSocketless(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	rc := resultcache.New(30*time.Minute, 50, 256)
	token := "server-wiring-admin-token-01234567"
	cfg := config.Config{
		PII: config.PII{Mode: "redact"},
		Analysis: config.Analysis{
			LLMMode:                     "external_api",
			AllowExternalResultAnalysis: false,
		},
		Admin: config.Admin{
			Addr:  "127.0.0.1:8082",
			Token: config.Secret(token),
		},
	}

	h := buildAdminHandler(cfg, st, nil, rc, time.Now(), func(context.Context) admin.OrchestratorHealth {
		return admin.OrchestratorHealth{SlackState: "disabled", PostgresState: "disabled"}
	})

	// Unauthenticated /admin/v1/health fails closed with 401.
	unauth := httptest.NewRecorder()
	h.ServeHTTP(unauth, httptest.NewRequest(http.MethodGet, "/admin/v1/health", nil))
	if unauth.Code != http.StatusUnauthorized {
		t.Fatalf("unauth /admin/v1/health = %d, want 401", unauth.Code)
	}

	// Authenticated /admin/v1/health returns wired policy and store summary.
	req := httptest.NewRequest(http.MethodGet, "/admin/v1/health", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("auth /admin/v1/health = %d %s", rec.Code, rec.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode: %v", err)
	}
	policy, _ := payload["policy"].(map[string]any)
	if policy["pii_mask_mode"] != "redact" || policy["llm_egress_allowed"] != false {
		t.Fatalf("policy = %+v", policy)
	}
}

func TestServerAdminListenerStartsAndShutsDownCleanly(t *testing.T) {
	before := runtime.NumGoroutine()
	aiURL, _ := url.Parse("http://127.0.0.1:8000")
	token := "listener-admin-token-0123456789ab"
	cfg := config.Config{
		Health: config.Health{Addr: "127.0.0.1:0"},
		Store:  config.Store{Path: filepath.Join(t.TempDir(), "state.db")},
		AI: config.AI{
			BaseURL: aiURL,
			Token:   config.Secret("0123456789abcdef"),
			Timeout: 5 * time.Second,
		},
		Admin: config.Admin{
			Addr:  "127.0.0.1:0",
			Token: config.Secret(token),
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	healthReady := make(chan string, 1)
	adminReady := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		done <- runWithReady(ctx, cfg, healthReady, adminReady)
	}()

	var adminAddr string
	select {
	case <-healthReady:
	case err := <-done:
		t.Fatalf("runWithReady exited early: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("health server did not start within 2s")
	}
	select {
	case adminAddr = <-adminReady:
	case err := <-done:
		t.Fatalf("runWithReady exited early: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("admin server did not start within 2s")
	}

	client := &http.Client{
		Transport: &http.Transport{DisableKeepAlives: true},
		Timeout:   2 * time.Second,
	}
	resp, err := client.Get("http://" + adminAddr + "/admin")
	if err != nil {
		t.Fatalf("GET /admin: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /admin = %d, want 200", resp.StatusCode)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runWithReady returned %v on cancel, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("runWithReady did not shut down within 2s")
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if runtime.NumGoroutine() <= before+2 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Errorf("goroutines = %d, want <= %d", runtime.NumGoroutine(), before+2)
}
