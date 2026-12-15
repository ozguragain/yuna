// Package slack owns the Socket Mode transport and the /query request path.
package slack

import (
	"context"
	"io"
	"log"
	"math/rand/v2"
	"sync/atomic"
	"time"

	"github.com/slack-go/slack"
	"github.com/slack-go/slack/socketmode"
)

const (
	ackTimeout  = 2 * time.Second
	baseBackoff = time.Second
	maxBackoff  = time.Minute
)

// Conn supervises one Socket Mode connection.
//
// Three library behaviours shape this type, all read from v0.36.0:
//   - connect() retries on its own and honours 429 Retry-After; only fatal auth
//     errors and context cancellation reach Run. A 429 shows up as a
//     ConnectionError event, never as a Run error.
//   - A disconnect envelope is consumed inside runMessageReceiver and never
//     reaches Events; the library reconnects by itself. So Restarts stays 0
//     after a requested disconnect, and liveness must come from LastHello.
//   - Events is never closed by the library.
type Conn struct {
	api    *slack.Client
	client *socketmode.Client
	name   string
	base   time.Duration
	stats  *Stats
}

// Stats counts connection lifecycle events. It is only ever read through
// Snapshot; copying it would fork the counters.
type Stats struct {
	online        atomic.Bool
	connected     atomic.Int32
	hello         atomic.Int32
	authFailed    atomic.Int32
	connectFailed atomic.Int32
	ackFailed     atomic.Int32
	retryEnvelope atomic.Int32
	restarts      atomic.Int32
	lastHello     atomic.Int64
}

// Snapshot is a point-in-time copy of Stats.
type Snapshot struct {
	Name           string
	Online         bool
	Connected      int32
	Hello          int32
	AuthFailed     int32
	ConnectFailed  int32
	AckFailed      int32
	RetryEnvelopes int32
	Restarts       int32
	LastHello      time.Time
}

// New builds a Conn for the Socket Mode connection named name. The name only
// labels logs and snapshots.
func New(api *slack.Client, name string) *Conn {
	return &Conn{
		api:    api,
		client: socketmode.New(api, socketmode.OptionLog(log.New(io.Discard, "", 0))),
		name:   name,
		base:   baseBackoff,
		stats:  &Stats{},
	}
}

// Ack accepts a request envelope with an empty payload. Bodies of 20KB or more
// are silently dropped by Slack, so the payload stays nil.
func (c *Conn) Ack(ctx context.Context, req *socketmode.Request) error {
	if req == nil || req.EnvelopeID == "" {
		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, ackTimeout)
	defer cancel()

	if err := c.client.AckCtx(ctx, req.EnvelopeID, nil); err != nil {
		c.stats.ackFailed.Add(1)
		return err
	}
	return nil
}

// Run authenticates, then supervises the socket until ctx ends. It never
// reconnects by hand: RunContext already does that.
func (c *Conn) Run(ctx context.Context) error {
	for attempt := 0; ; attempt++ {
		res, err := c.api.AuthTestContext(ctx)
		if err == nil {
			log.Printf("slack auth ok conn=%s team=%s bot_id=%s", c.name, res.Team, res.BotID)
			break
		}
		if ctx.Err() != nil {
			return nil
		}

		c.stats.authFailed.Add(1)
		log.Printf("slack auth failed conn=%s attempt=%d err=%v", c.name, attempt+1, err)
		if !sleep(ctx, c.backoff(attempt)) {
			return nil
		}
	}

	for attempt := 0; ; attempt++ {
		hellosBefore := c.stats.hello.Load()
		err := c.client.RunContext(ctx)
		c.stats.online.Store(false)
		if ctx.Err() != nil {
			return nil
		}
		if c.stats.hello.Load() > hellosBefore {
			attempt = 0
		}

		c.stats.restarts.Add(1)
		wait := c.backoff(attempt)
		log.Printf("slack socket stopped conn=%s err=%v retry_in=%s", c.name, err, wait)
		if !sleep(ctx, wait) {
			return nil
		}
	}
}

// Consume dispatches events until ctx ends. handle may be nil.
func (c *Conn) Consume(ctx context.Context, handle func(context.Context, socketmode.Event)) {
	for {
		select {
		case <-ctx.Done():
			return
		case evt, ok := <-c.client.Events:
			if !ok {
				return
			}
			c.observe(evt)
			if handle != nil {
				handle(ctx, evt)
			}
		}
	}
}

// Snapshot copies the counters. LastHello is zero until the first hello.
func (c *Conn) Snapshot() Snapshot {
	s := Snapshot{
		Name:           c.name,
		Online:         c.stats.online.Load(),
		Connected:      c.stats.connected.Load(),
		Hello:          c.stats.hello.Load(),
		AuthFailed:     c.stats.authFailed.Load(),
		ConnectFailed:  c.stats.connectFailed.Load(),
		AckFailed:      c.stats.ackFailed.Load(),
		RetryEnvelopes: c.stats.retryEnvelope.Load(),
		Restarts:       c.stats.restarts.Load(),
	}
	if ns := c.stats.lastHello.Load(); ns != 0 {
		s.LastHello = time.Unix(0, ns)
	}
	return s
}

func (c *Conn) observe(evt socketmode.Event) {
	switch evt.Type {
	case socketmode.EventTypeConnecting:
		c.stats.online.Store(false)
	case socketmode.EventTypeConnected:
		c.stats.connected.Add(1)
	case socketmode.EventTypeHello:
		c.stats.online.Store(true)
		c.stats.hello.Add(1)
		c.stats.lastHello.Store(time.Now().UnixNano())
		if evt.Request != nil {
			log.Printf("slack hello conn=%s num_connections=%d", c.name, evt.Request.NumConnections)
		}
	case socketmode.EventTypeConnectionError:
		c.stats.online.Store(false)
		c.stats.connectFailed.Add(1)
		log.Printf("slack connect failed conn=%s detail=%v", c.name, evt.Data)
	case socketmode.EventTypeIncomingError:
		c.stats.online.Store(false)
		log.Printf("slack incoming error conn=%s detail=%v", c.name, evt.Data)
	case socketmode.EventTypeDisconnect:
		c.stats.online.Store(false)
		if evt.Request != nil {
			log.Printf("slack disconnect conn=%s reason=%q", c.name, evt.Request.Reason)
		}
	case socketmode.EventTypeInvalidAuth:
		c.stats.online.Store(false)
		c.stats.authFailed.Add(1)
		log.Printf("slack invalid auth conn=%s", c.name)
	case socketmode.EventTypeEventsAPI, socketmode.EventTypeSlashCommand, socketmode.EventTypeInteractive:
		if evt.Request != nil && evt.Request.RetryAttempt > 0 {
			c.stats.retryEnvelope.Add(1)
		}
	}
}

// backoff grows base by a power of two up to maxBackoff and returns half to
// full of it, so two Conns do not retry in lockstep.
func (c *Conn) backoff(attempt int) time.Duration {
	d := c.base
	for i := 0; i < attempt && d < maxBackoff; i++ {
		d *= 2
	}
	d = min(d, maxBackoff)

	half := d / 2
	return half + time.Duration(rand.Int64N(int64(half)+1))
}

// sleep reports false when ctx ended before d elapsed.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()

	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}
