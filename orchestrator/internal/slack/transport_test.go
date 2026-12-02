package slack

import (
	"context"
	"fmt"
	"runtime"
	"testing"
	"time"

	"github.com/slack-go/slack/socketmode"
)

// ackAll acks whatever it sees, the shape Day 3 will use before dedupe.
func ackAll(c *Conn) func(context.Context, socketmode.Event) {
	return func(ctx context.Context, evt socketmode.Event) {
		_ = c.Ack(ctx, evt.Request)
	}
}

func newTestConn(t *testing.T, f *fakeSlack) *Conn {
	t.Helper()

	c := New(f.client(), "test")
	c.base = 10 * time.Millisecond
	return c
}

// startConn runs Consume then Run, both under ctx.
func startConn(ctx context.Context, c *Conn, handle func(context.Context, socketmode.Event)) (<-chan error, <-chan struct{}) {
	consumed := make(chan struct{})
	go func() {
		defer close(consumed)
		c.Consume(ctx, handle)
	}()

	runErr := make(chan error, 1)
	go func() {
		runErr <- c.Run(ctx)
	}()

	return runErr, consumed
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()

	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	if cond() {
		return
	}
	t.Fatalf("condition not met within %s (goroutines: %d)", timeout, runtime.NumGoroutine())
}

func TestConnCountsHello(t *testing.T) {
	f := newFakeSlack(t)
	c := newTestConn(t, f)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startConn(ctx, c, nil)

	waitFor(t, 2*time.Second, func() bool {
		s := c.Snapshot()
		return s.Connected == 1 && s.Hello == 1 && !s.LastHello.IsZero()
	})

	s := c.Snapshot()
	if s.Name != "test" {
		t.Errorf("Name = %q, want %q", s.Name, "test")
	}
	if f.opens() != 1 {
		t.Errorf("apps.connections.open calls = %d, want 1", f.opens())
	}
}

func TestConnAcksEveryEnvelope(t *testing.T) {
	f := newFakeSlack(t)
	c := newTestConn(t, f)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startConn(ctx, c, ackAll(c))

	waitFor(t, 2*time.Second, func() bool { return c.Snapshot().Hello == 1 })

	for i := range 5 {
		id := fmt.Sprintf("env_%d", i)
		sent := time.Now()
		f.sendEnvelope(t, id, 0)

		a := f.nextAck(t, 2*time.Second)
		if a.ID != id {
			t.Fatalf("ack for %q arrived as %q", id, a.ID)
		}
		if len(a.Payload) != 0 {
			t.Errorf("ack for %q carried payload %s, want none", id, a.Payload)
		}
		if latency := a.At.Sub(sent); latency >= 200*time.Millisecond {
			t.Errorf("ack for %q took %s, budget is 200ms", id, latency)
		} else {
			t.Logf("ack %s after %s", id, latency)
		}
	}

	if s := c.Snapshot(); s.AckFailed != 0 {
		t.Errorf("AckFailed = %d, want 0", s.AckFailed)
	}
}

func TestConnAcksRetryAgain(t *testing.T) {
	f := newFakeSlack(t)
	c := newTestConn(t, f)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startConn(ctx, c, ackAll(c))

	waitFor(t, 2*time.Second, func() bool { return c.Snapshot().Hello == 1 })

	f.sendEnvelope(t, "env_dup", 0)
	first := f.nextAck(t, 2*time.Second)

	f.sendEnvelope(t, "env_dup", 1)
	second := f.nextAck(t, 2*time.Second)

	if first.ID != "env_dup" || second.ID != "env_dup" {
		t.Fatalf("acks = %q, %q; want both %q", first.ID, second.ID, "env_dup")
	}

	waitFor(t, 2*time.Second, func() bool { return c.Snapshot().RetryEnvelopes == 1 })
	if s := c.Snapshot(); s.RetryEnvelopes != 1 {
		t.Errorf("RetryEnvelopes = %d, want 1", s.RetryEnvelopes)
	}
}

func TestConnReconnectsOnDisconnect(t *testing.T) {
	f := newFakeSlack(t)
	c := newTestConn(t, f)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startConn(ctx, c, nil)

	waitFor(t, 2*time.Second, func() bool { return c.Snapshot().Hello == 1 })

	f.send(t, map[string]any{"type": "disconnect", "reason": "refresh_requested"})

	waitFor(t, 2*time.Second, func() bool { return c.Snapshot().Hello >= 2 })

	if got := f.opens(); got < 2 {
		t.Errorf("apps.connections.open calls = %d, want at least 2", got)
	}
	if s := c.Snapshot(); s.Restarts != 0 {
		t.Errorf("Restarts = %d, want 0: the library reconnects on its own", s.Restarts)
	}
}

func TestConnSurvives429(t *testing.T) {
	f := newFakeSlack(t)
	f.failOpen429 = 1
	c := newTestConn(t, f)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	start := time.Now()
	startConn(ctx, c, nil)

	waitFor(t, 5*time.Second, func() bool { return c.Snapshot().Hello == 1 })
	elapsed := time.Since(start)

	if elapsed < 900*time.Millisecond {
		t.Errorf("second apps.connections.open came after %s, want at least 900ms (Retry-After: 1)", elapsed)
	}
	if got := f.opens(); got != 2 {
		t.Errorf("apps.connections.open calls = %d, want 2", got)
	}
	if s := c.Snapshot(); s.ConnectFailed != 1 {
		t.Errorf("ConnectFailed = %d, want 1: the library reports 429 as a connection error", s.ConnectFailed)
	}
	if s := c.Snapshot(); s.Restarts != 0 {
		t.Errorf("Restarts = %d, want 0: the library retried inside RunContext", s.Restarts)
	}
}

func TestConnRetriesInvalidAuth(t *testing.T) {
	f := newFakeSlack(t)
	f.failAuth = 1
	c := newTestConn(t, f)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runErr, _ := startConn(ctx, c, nil)

	waitFor(t, 2*time.Second, func() bool { return c.Snapshot().Hello == 1 })

	if s := c.Snapshot(); s.AuthFailed != 1 {
		t.Errorf("AuthFailed = %d, want 1", s.AuthFailed)
	}
	if got := f.authCalls(); got != 2 {
		t.Errorf("auth.test calls = %d, want 2", got)
	}
	select {
	case err := <-runErr:
		t.Fatalf("Run returned %v after a recoverable auth failure", err)
	default:
	}
}

func TestConnStopsOnCancel(t *testing.T) {
	f := newFakeSlack(t)
	c := newTestConn(t, f)

	before := runtime.NumGoroutine()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runErr, consumed := startConn(ctx, c, ackAll(c))

	waitFor(t, 2*time.Second, func() bool { return c.Snapshot().Hello == 1 })
	cancel()

	select {
	case err := <-runErr:
		if err != nil {
			t.Errorf("Run returned %v, want nil on cancel", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return within 2s of cancel")
	}

	select {
	case <-consumed:
	case <-time.After(2 * time.Second):
		t.Fatal("Consume did not return within 2s of cancel")
	}

	waitFor(t, 2*time.Second, func() bool { return runtime.NumGoroutine() <= before+2 })
}

func TestAckEmptyEnvelope(t *testing.T) {
	f := newFakeSlack(t)
	c := New(f.client(), "test")

	ctx := context.Background()
	if err := c.Ack(ctx, nil); err != nil {
		t.Errorf("Ack(nil) = %v, want nil", err)
	}
	if err := c.Ack(ctx, &socketmode.Request{}); err != nil {
		t.Errorf("Ack(empty envelope) = %v, want nil", err)
	}
	if s := c.Snapshot(); s.AckFailed != 0 {
		t.Errorf("AckFailed = %d, want 0", s.AckFailed)
	}
}
