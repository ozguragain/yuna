// Package resultcache provides a short-TTL, bounded, in-memory cache for
// PII-redacted query results (with pre-computed stats) and lightweight
// @Yuna-only thread_turns context keyed strictly by (channel_id, thread_ts).
//
// Row data never touches SQLite and vanishes when the process restarts or TTL expires.
package resultcache

import (
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/ozguragain/yuna/orchestrator/internal/redact"
	"github.com/ozguragain/yuna/orchestrator/internal/stats"
)

const (
	DefaultTTL        = 30 * time.Minute
	DefaultMaxRows    = 50
	DefaultMaxEntries = 256
	MaxThreadTurns    = 6
	MaxTurnRunes      = 240
)

// Key uniquely identifies a Slack thread scope. Both cached report results and
// thread_turns are keyed strictly by (ChannelID, ThreadTS), never by report_id.
type Key struct {
	ChannelID string
	ThreadTS  string
}

func (k Key) valid() bool {
	return strings.TrimSpace(k.ChannelID) != "" && strings.TrimSpace(k.ThreadTS) != ""
}

// Entry holds the latest published report result for a thread in memory.
// Rows must already be PII-redacted before Put.
type Entry struct {
	RequestID   string
	MessageTS   string
	Question    string
	SQL         string
	Explanation string
	Columns     []string
	Rows        [][]string
	RowCount    int
	Truncated   bool
	Stats       stats.Summary
	CachedAt    time.Time
	ExpiresAt   time.Time
}

// ThreadTurn is a metadata-only @Yuna interaction summary for thread continuity.
// By design it has no Rows, Columns, or SQL fields so row data can never leak
// into /v1/mention prompts.
type ThreadTurn struct {
	Speaker   string    `json:"speaker"`         // "user" or "yuna"
	Actor     string    `json:"actor,omitempty"` // Slack user ID (non-PII)
	Intent    string    `json:"intent"`          // "sql_query", "meta_chat", "analyze_result", "report_published"
	Text      string    `json:"text"`            // PII-redacted question or short summary (<= 240 runes)
	CreatedAt time.Time `json:"created_at"`
}

type turnBucket struct {
	turns     []ThreadTurn
	updatedAt time.Time
	expiresAt time.Time
}

// Cache stores bounded in-memory report entries and thread_turns buckets.
type Cache struct {
	mu         sync.RWMutex
	ttl        time.Duration
	maxRows    int
	maxEntries int
	entries    map[Key]Entry
	turns      map[Key]turnBucket
}

// New creates a Cache with sane defaults when zero/negative options are given.
func New(ttl time.Duration, maxRows, maxEntries int) *Cache {
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	if maxRows <= 0 {
		maxRows = DefaultMaxRows
	}
	if maxEntries <= 0 {
		maxEntries = DefaultMaxEntries
	}
	return &Cache{
		ttl:        ttl,
		maxRows:    maxRows,
		maxEntries: maxEntries,
		entries:    make(map[Key]Entry),
		turns:      make(map[Key]turnBucket),
	}
}

// Put stores a deep-copied, row-capped published report entry for key.
// Callers must never call Put for ephemeral ("private") results.
func (c *Cache) Put(key Key, e Entry, now time.Time) {
	if !key.valid() {
		return
	}
	now = now.UTC()

	cp := e
	cp.Columns = append([]string(nil), e.Columns...)
	cp.Rows = copyRows(e.Rows, c.maxRows)
	if len(e.Rows) > len(cp.Rows) {
		cp.Truncated = true
	}
	cp.CachedAt = now
	cp.ExpiresAt = now.Add(c.ttl)

	c.mu.Lock()
	defer c.mu.Unlock()

	if _, exists := c.entries[key]; !exists && len(c.entries) >= c.maxEntries {
		evictOldest(c.entries, c.maxEntries, now, func(v Entry) time.Time { return v.ExpiresAt }, func(v Entry) time.Time { return v.CachedAt })
	}
	c.entries[key] = cp
}

// Get returns the cached Entry for key if present and not expired.
func (c *Cache) Get(key Key, now time.Time) (Entry, bool) {
	if !key.valid() {
		return Entry{}, false
	}
	now = now.UTC()

	c.mu.RLock()
	e, ok := c.entries[key]
	c.mu.RUnlock()
	if !ok {
		return Entry{}, false
	}
	if !now.Before(e.ExpiresAt) {
		c.mu.Lock()
		if cur, exists := c.entries[key]; exists && !now.Before(cur.ExpiresAt) {
			delete(c.entries, key)
		}
		c.mu.Unlock()
		return Entry{}, false
	}
	return cloneEntry(e), true
}

// AddTurn appends a PII-redacted, length-capped ThreadTurn for (channel_id, thread_ts).
// Keeps at most MaxThreadTurns turns per thread.
func (c *Cache) AddTurn(key Key, turn ThreadTurn, now time.Time) {
	if !key.valid() {
		return
	}
	cleaned := sanitizeTurnText(turn.Text)
	if cleaned == "" {
		return
	}
	now = now.UTC()

	t := ThreadTurn{
		Speaker:   strings.TrimSpace(turn.Speaker),
		Actor:     strings.TrimSpace(turn.Actor),
		Intent:    strings.TrimSpace(turn.Intent),
		Text:      cleaned,
		CreatedAt: now,
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	b, exists := c.turns[key]
	if exists && !now.Before(b.expiresAt) {
		b = turnBucket{}
		exists = false
	}
	if !exists && len(c.turns) >= c.maxEntries {
		evictOldest(c.turns, c.maxEntries, now, func(v turnBucket) time.Time { return v.expiresAt }, func(v turnBucket) time.Time { return v.updatedAt })
	}

	b.turns = append(b.turns, t)
	if len(b.turns) > MaxThreadTurns {
		b.turns = append([]ThreadTurn(nil), b.turns[len(b.turns)-MaxThreadTurns:]...)
	}
	b.updatedAt = now
	b.expiresAt = now.Add(c.ttl)
	c.turns[key] = b
}

// Turns returns a copy of non-expired thread_turns for (channel_id, thread_ts).
func (c *Cache) Turns(key Key, now time.Time) []ThreadTurn {
	if !key.valid() {
		return nil
	}
	now = now.UTC()

	c.mu.RLock()
	b, ok := c.turns[key]
	c.mu.RUnlock()
	if !ok {
		return nil
	}
	if !now.Before(b.expiresAt) {
		c.mu.Lock()
		if cur, exists := c.turns[key]; exists && !now.Before(cur.expiresAt) {
			delete(c.turns, key)
		}
		c.mu.Unlock()
		return nil
	}
	out := make([]ThreadTurn, len(b.turns))
	copy(out, b.turns)
	return out
}

// Sweep removes all expired report entries and thread_turns buckets.
// Returns the total number of removed items.
func (c *Cache) Sweep(now time.Time) int {
	now = now.UTC()
	c.mu.Lock()
	defer c.mu.Unlock()

	removed := 0
	for k, e := range c.entries {
		if !now.Before(e.ExpiresAt) {
			delete(c.entries, k)
			removed++
		}
	}
	for k, b := range c.turns {
		if !now.Before(b.expiresAt) {
			delete(c.turns, k)
			removed++
		}
	}
	return removed
}

// Len returns the current number of cached report entries (excluding expired check).
func (c *Cache) Len() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.entries)
}

// TurnBucketsLen returns the current number of active thread_turns buckets.
func (c *Cache) TurnBucketsLen() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.turns)
}

// StatsSnapshot reports read-only cache counts and bounds for operational
// visibility. It never exposes cached rows, SQL, or thread turn text.
type StatsSnapshot struct {
	ActiveEntries int `json:"active_entries"`
	ActiveThreads int `json:"active_threads"`
	TTLSeconds    int `json:"ttl_seconds"`
	MaxRows       int `json:"max_rows"`
	MaxEntries    int `json:"max_entries"`
}

// Stats returns live counts of non-expired entries and thread buckets at now.
func (c *Cache) Stats(now time.Time) StatsSnapshot {
	if c == nil {
		return StatsSnapshot{}
	}
	c.mu.RLock()
	defer c.mu.RUnlock()

	activeEntries := 0
	for _, e := range c.entries {
		if now.Before(e.ExpiresAt) {
			activeEntries++
		}
	}
	activeThreads := 0
	for _, b := range c.turns {
		if now.Before(b.expiresAt) {
			activeThreads++
		}
	}
	return StatsSnapshot{
		ActiveEntries: activeEntries,
		ActiveThreads: activeThreads,
		TTLSeconds:    int(c.ttl / time.Second),
		MaxRows:       c.maxRows,
		MaxEntries:    c.maxEntries,
	}
}

func evictOldest[V any](m map[Key]V, maxEntries int, now time.Time, expires, stamp func(V) time.Time) {
	for k, v := range m {
		if !now.Before(expires(v)) {
			delete(m, k)
		}
	}
	if len(m) < maxEntries {
		return
	}
	var (
		oldestKey Key
		oldestAt  time.Time
		first     = true
	)
	for k, v := range m {
		if t := stamp(v); first || t.Before(oldestAt) {
			oldestKey = k
			oldestAt = t
			first = false
		}
	}
	if !first {
		delete(m, oldestKey)
	}
}

func copyRows(rows [][]string, maxRows int) [][]string {
	limit := len(rows)
	if maxRows > 0 && limit > maxRows {
		limit = maxRows
	}
	out := make([][]string, limit)
	for i := 0; i < limit; i++ {
		out[i] = append([]string(nil), rows[i]...)
	}
	return out
}

func cloneEntry(e Entry) Entry {
	cp := e
	cp.Columns = append([]string(nil), e.Columns...)
	cp.Rows = copyRows(e.Rows, 0)
	return cp
}

func sanitizeTurnText(raw string) string {
	collapsed := strings.Join(strings.Fields(strings.TrimSpace(raw)), " ")
	if collapsed == "" {
		return ""
	}
	// Defense-in-depth PII redaction inside resultcache.
	redacted := redact.Text(collapsed).Text
	if utf8.RuneCountInString(redacted) <= MaxTurnRunes {
		return redacted
	}
	runes := []rune(redacted)
	return string(runes[:MaxTurnRunes-1]) + "…"
}
