package resultcache

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ozguragain/yuna/orchestrator/internal/stats"
)

func TestPutGetAndTTLExpiry(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	c := New(30*time.Minute, 2, 10)
	key := Key{ChannelID: "C1", ThreadTS: "1700.001"}

	rows := [][]string{
		{"Laptop", "500"},
		{"Mouse", "300"},
		{"Keyboard", "200"},
	}
	c.Put(key, Entry{
		RequestID: "req_abc123",
		MessageTS: "1700.001",
		Question:  "Top products",
		Columns:   []string{"name", "sales"},
		Rows:      rows,
		RowCount:  3,
		Stats:     stats.Compute([]string{"name", "sales"}, rows[:2], 3, true, false),
	}, now)

	// Mutate caller slice to verify defensive copy.
	rows[0][0] = "MUTATED"

	got, ok := c.Get(key, now.Add(15*time.Minute))
	if !ok {
		t.Fatal("expected cache hit before TTL")
	}
	if len(got.Rows) != 2 || !got.Truncated {
		t.Fatalf("expected rows capped at maxRows=2 with Truncated=true, got len=%d truncated=%v", len(got.Rows), got.Truncated)
	}
	if got.Rows[0][0] != "Laptop" {
		t.Fatalf("expected defensive copy, got %q", got.Rows[0][0])
	}

	// Expired at exact TTL boundary.
	if _, ok := c.Get(key, now.Add(30*time.Minute)); ok {
		t.Fatal("expected cache miss at TTL boundary")
	}
	if c.Len() != 0 {
		t.Fatalf("expected expired entry evicted on Get, len=%d", c.Len())
	}
}

func TestEvictionAndSweep(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	c := New(10*time.Minute, 50, 2)

	k1 := Key{ChannelID: "C1", ThreadTS: "1"}
	k2 := Key{ChannelID: "C1", ThreadTS: "2"}
	k3 := Key{ChannelID: "C1", ThreadTS: "3"}

	c.Put(k1, Entry{RequestID: "req_1"}, now)
	c.Put(k2, Entry{RequestID: "req_2"}, now.Add(1*time.Minute))
	c.Put(k3, Entry{RequestID: "req_3"}, now.Add(2*time.Minute))

	if c.Len() != 2 {
		t.Fatalf("Len = %d, want 2", c.Len())
	}
	if _, ok := c.Get(k1, now.Add(3*time.Minute)); ok {
		t.Fatal("expected oldest entry k1 evicted")
	}
	if _, ok := c.Get(k2, now.Add(3*time.Minute)); !ok {
		t.Fatal("expected k2 retained")
	}
	if _, ok := c.Get(k3, now.Add(3*time.Minute)); !ok {
		t.Fatal("expected k3 retained")
	}

	if removed := c.Sweep(now.Add(15 * time.Minute)); removed != 2 {
		t.Fatalf("Sweep removed = %d, want 2", removed)
	}
	if c.Len() != 0 {
		t.Fatalf("Len after Sweep = %d, want 0", c.Len())
	}
}

func TestThreadTurnsKeyedByChannelThreadAndContainsNoRowData(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	c := New(30*time.Minute, 50, 16)
	threadKey := Key{ChannelID: "C_ANALYTICS", ThreadTS: "1700000001.000100"}

	// Structural guarantee: ThreadTurn must never have Rows, Columns, or SQL fields.
	rt := reflect.TypeOf(ThreadTurn{})
	for i := 0; i < rt.NumField(); i++ {
		name := strings.ToLower(rt.Field(i).Name)
		if name == "rows" || name == "columns" || name == "sql" || name == "stats" {
			t.Fatalf("ThreadTurn must not hold row/SQL data field %q", rt.Field(i).Name)
		}
	}

	// Report #1 published in thread, followed by multi-user turns, then Report #2 overwrites entry.
	c.Put(threadKey, Entry{
		RequestID: "req_report1",
		MessageTS: "1700000001.000100",
		Columns:   []string{"secret_col"},
		Rows:      [][]string{{"ROW_VALUE_SHOULD_NEVER_ENTER_TURNS"}},
		RowCount:  1,
	}, now)
	c.AddTurn(threadKey, ThreadTurn{
		Speaker: "yuna",
		Intent:  "report_published",
		Text:    "Haziran Top-5 ürün raporu yayınlandı (5 satır).",
	}, now)

	// User A asks a question containing PII — must be redacted & capped.
	c.AddTurn(threadKey, ThreadTurn{
		Speaker: "user",
		Actor:   "U_AHMET",
		Intent:  "sql_query",
		Text:    "ahmet@example.com için neden Haziran satışı düşük? " + strings.Repeat("x", 300),
	}, now.Add(1*time.Minute))

	// Report #2 replaces cached Entry in the SAME (channel_id, thread_ts) thread,
	// yet thread_turns stays continuous (not tied to report_id!).
	c.Put(threadKey, Entry{
		RequestID: "req_report2",
		MessageTS: "1700000099.000200",
		Columns:   []string{"status", "cnt"},
		Rows:      [][]string{{"cancelled", "42"}},
		RowCount:  1,
	}, now.Add(2*time.Minute))
	c.AddTurn(threadKey, ThreadTurn{
		Speaker: "user",
		Actor:   "U_AYSE",
		Intent:  "analyze_result",
		Text:    "İptal oranı artmış mı?",
	}, now.Add(3*time.Minute))

	turns := c.Turns(threadKey, now.Add(4*time.Minute))
	if len(turns) != 3 {
		t.Fatalf("got %d turns, want 3 (continuous across report_1 and report_2)", len(turns))
	}

	rawJSON, err := json.Marshal(turns)
	if err != nil {
		t.Fatalf("marshal turns: %v", err)
	}
	payload := string(rawJSON)
	if strings.Contains(payload, "ROW_VALUE_SHOULD_NEVER_ENTER_TURNS") || strings.Contains(payload, "cancelled") {
		t.Fatalf("row data leaked into thread_turns JSON: %s", payload)
	}
	if strings.Contains(payload, "ahmet@example.com") {
		t.Fatalf("PII email leaked into thread_turns: %s", payload)
	}
	if utf8.RuneCountInString(turns[1].Text) > MaxTurnRunes {
		t.Fatalf("turn text exceeded MaxTurnRunes (%d): got %d", MaxTurnRunes, utf8.RuneCountInString(turns[1].Text))
	}

	// Ring buffer cap: adding 6 more turns retains only the last MaxThreadTurns (6).
	for i := 0; i < 6; i++ {
		c.AddTurn(threadKey, ThreadTurn{
			Speaker: "user",
			Actor:   "U_TEAM",
			Intent:  "meta_chat",
			Text:    fmt.Sprintf("follow-up %d", i),
		}, now.Add(time.Duration(5+i)*time.Minute))
	}
	turns = c.Turns(threadKey, now.Add(12*time.Minute))
	if len(turns) != MaxThreadTurns {
		t.Fatalf("got %d turns, want ring buffer cap %d", len(turns), MaxThreadTurns)
	}
	if turns[0].Text != "follow-up 0" || turns[len(turns)-1].Text != "follow-up 5" {
		t.Fatalf("unexpected ring buffer order: first=%q last=%q", turns[0].Text, turns[len(turns)-1].Text)
	}
}

func TestConcurrentAccessRace(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	c := New(15*time.Minute, 10, 32)

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			key := Key{ChannelID: "C1", ThreadTS: fmt.Sprintf("ts-%d", id%4)}
			for i := 0; i < 50; i++ {
				ts := now.Add(time.Duration(i) * time.Second)
				c.Put(key, Entry{
					RequestID: fmt.Sprintf("req_%d_%d", id, i),
					Columns:   []string{"a"},
					Rows:      [][]string{{"1"}},
					RowCount:  1,
				}, ts)
				c.Get(key, ts)
				c.AddTurn(key, ThreadTurn{Speaker: "user", Intent: "meta_chat", Text: "ping"}, ts)
				c.Turns(key, ts)
				c.Stats(ts)
				if i%10 == 0 {
					c.Sweep(ts)
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestStatsCountsActiveAndNeverLeaksRows(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	c := New(10*time.Minute, 50, 32)
	k1 := Key{ChannelID: "C1", ThreadTS: "1.0"}
	k2 := Key{ChannelID: "C1", ThreadTS: "2.0"}

	c.Put(k1, Entry{RequestID: "req_1", Rows: [][]string{{"SECRET_ROW"}}}, now)
	c.AddTurn(k1, ThreadTurn{Speaker: "user", Text: "hello"}, now)
	c.Put(k2, Entry{RequestID: "req_2", Rows: [][]string{{"SECRET_ROW_2"}}}, now.Add(6*time.Minute))

	snap := c.Stats(now.Add(7 * time.Minute))
	if snap.ActiveEntries != 2 || snap.ActiveThreads != 1 {
		t.Fatalf("Stats at +7m = %+v, want 2 entries / 1 thread", snap)
	}
	if snap.TTLSeconds != 600 || snap.MaxRows != 50 || snap.MaxEntries != 32 {
		t.Fatalf("Stats bounds = %+v", snap)
	}

	// After k1 expires at +10m, only k2 remains active.
	snapLater := c.Stats(now.Add(11 * time.Minute))
	if snapLater.ActiveEntries != 1 || snapLater.ActiveThreads != 0 {
		t.Fatalf("Stats at +11m = %+v, want 1 entry / 0 threads", snapLater)
	}

	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatalf("marshal stats: %v", err)
	}
	if strings.Contains(string(raw), "SECRET_ROW") {
		t.Fatalf("Stats JSON leaked row data: %s", raw)
	}

	var nilCache *Cache
	if got := nilCache.Stats(now); got != (StatsSnapshot{}) {
		t.Fatalf("nil Cache.Stats = %+v, want zero", got)
	}
}
