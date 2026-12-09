package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	slackapi "github.com/slack-go/slack"

	"github.com/ozguragain/yuna/orchestrator/internal/ai"
	"github.com/ozguragain/yuna/orchestrator/internal/config"
	yunaslack "github.com/ozguragain/yuna/orchestrator/internal/slack"
	"github.com/ozguragain/yuna/orchestrator/internal/store"
)

const (
	slackConnectingGrace = 30 * time.Second
	secondConnDelay      = 2 * time.Second
	sweepInterval        = time.Minute
	pruneInterval        = time.Hour
	envelopeRetention    = 24 * time.Hour
	shutdownTimeout      = 5 * time.Second
)

type healthResponse struct {
	Status           string `json:"status"`
	Slack            string `json:"slack"`
	SlackConnections int    `json:"slack_connections"`
}

func main() {
	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("config: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, cfg, nil); err != nil {
		log.Fatal(err)
	}
}

// run starts the store, maintenance loop, optional Slack transport and /healthz
// HTTP server, then shuts everything down cleanly when ctx ends. ready, when
// non-nil, receives the bound listener address once HTTP is accepting traffic.
func run(ctx context.Context, cfg config.Config, ready chan<- string) error {
	startedAt := time.Now()

	st, err := store.Open(ctx, cfg.Store.Path)
	if err != nil {
		return fmt.Errorf("store: %w", err)
	}
	defer func() {
		if cerr := st.Close(); cerr != nil {
			log.Printf("store close: %v", cerr)
		}
	}()

	if n, err := st.Recover(ctx, startedAt); err != nil {
		return fmt.Errorf("store recover: %w", err)
	} else if n > 0 {
		log.Printf("store recovered requests=%d", n)
	}
	if n, err := st.PruneEnvelopes(ctx, startedAt.Add(-envelopeRetention)); err != nil {
		return fmt.Errorf("store prune envelopes: %w", err)
	} else if n > 0 {
		log.Printf("store pruned envelopes=%d", n)
	}

	runCtx, runCancel := context.WithCancel(ctx)
	defer runCancel()

	ln, err := net.Listen("tcp", cfg.Health.Addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", cfg.Health.Addr, err)
	}

	aiClient := ai.New(cfg.AI)

	var (
		wg      sync.WaitGroup
		conns   []*yunaslack.Conn
		handler *yunaslack.Handler
	)

	if cfg.Slack.Enabled() {
		api := slackapi.New(
			cfg.Slack.BotToken.Reveal(),
			slackapi.OptionAppLevelToken(cfg.Slack.AppToken.Reveal()),
		)
		sender := yunaslack.NewSender(api)
		handler = yunaslack.NewHandler(st, aiClient, sender, cfg.AI.Timeout)
		handler.SetPIIMode(cfg.PII.Mode)

		conn1 := yunaslack.New(api, "conn-1")
		conn2 := yunaslack.New(api, "conn-2")
		conns = []*yunaslack.Conn{conn1, conn2}

		log.Printf("slack: two connections")
		startSlackConn(runCtx, &wg, conn1, handler, 0)
		startSlackConn(runCtx, &wg, conn2, handler, secondConnDelay)
	} else {
		log.Printf("slack: disabled (tokens not set)")
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		runMaintenance(runCtx, st, sweepInterval, pruneInterval, time.Now)
	}()

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		snaps := make([]yunaslack.Snapshot, len(conns))
		for i, c := range conns {
			snaps[i] = c.Snapshot()
		}
		state, active := slackHealth(cfg.Slack.Enabled(), startedAt, time.Now(), snaps)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(healthResponse{
			Status:           "ok",
			Slack:            state,
			SlackConnections: active,
		})
	})

	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	serveErr := make(chan error, 1)
	go func() {
		log.Printf("orchestrator healthz: http://%s/healthz", ln.Addr().String())
		if ready != nil {
			ready <- ln.Addr().String()
		}
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErr <- err
		}
		close(serveErr)
	}()

	var runErr error
	select {
	case err := <-serveErr:
		runErr = err
	case <-runCtx.Done():
	}
	runCancel()

	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()

	if err := srv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Printf("http shutdown: %v", err)
	}

	done := make(chan struct{})
	go func() {
		wg.Wait()
		if handler != nil {
			handler.Wait()
		}
		close(done)
	}()

	select {
	case <-done:
	case <-shutdownCtx.Done():
		log.Printf("shutdown timed out waiting for background workers")
	}

	return runErr
}

func startSlackConn(ctx context.Context, wg *sync.WaitGroup, c *yunaslack.Conn, h *yunaslack.Handler, delay time.Duration) {
	wg.Add(2)
	go func() {
		defer wg.Done()
		c.Consume(ctx, h.Bind(c))
	}()
	go func() {
		defer wg.Done()
		if delay > 0 {
			t := time.NewTimer(delay)
			select {
			case <-t.C:
			case <-ctx.Done():
				t.Stop()
				return
			}
		}
		if err := c.Run(ctx); err != nil {
			log.Printf("slack run ended: %v", err)
		}
	}()
}

// slackHealth derives the /healthz slack state and active connection count.
func slackHealth(enabled bool, startedAt, now time.Time, snaps []yunaslack.Snapshot) (string, int) {
	if !enabled {
		return "disabled", 0
	}
	online := 0
	anyHello := false
	for _, s := range snaps {
		if s.Hello > 0 {
			anyHello = true
		}
		if s.Online {
			online++
		}
	}
	if online > 0 && anyHello {
		return "up", online
	}
	if now.Sub(startedAt) < slackConnectingGrace {
		return "connecting", 0
	}
	return "degraded", 0
}

// runMaintenance shares one ticker for expired request sweeps (every sweepEvery)
// and 24h envelope pruning (every pruneEvery).
func runMaintenance(ctx context.Context, st *store.Store, sweepEvery, pruneEvery time.Duration, nowFn func() time.Time) {
	ticker := time.NewTicker(sweepEvery)
	defer ticker.Stop()

	lastPrune := nowFn()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			now := nowFn()
			if n, err := st.SweepExpired(ctx, now); err != nil && ctx.Err() == nil {
				log.Printf("store sweep expired: %v", err)
			} else if n > 0 {
				log.Printf("store expired requests=%d", n)
			}
			if now.Sub(lastPrune) >= pruneEvery {
				if n, err := st.PruneEnvelopes(ctx, now.Add(-envelopeRetention)); err != nil && ctx.Err() == nil {
					log.Printf("store prune envelopes: %v", err)
				} else if n > 0 {
					log.Printf("store pruned envelopes=%d", n)
				}
				lastPrune = now
			}
		}
	}
}
