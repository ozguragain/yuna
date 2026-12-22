package dbexec

import (
	"context"
	"math/big"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestFormatCell(t *testing.T) {
	moment := time.Date(2025, 6, 1, 12, 30, 0, 0, time.UTC)
	cases := []struct {
		name  string
		value any
		want  string
	}{
		{"null", nil, "NULL"},
		{"string", "Pamuklu Gömlek", "Pamuklu Gömlek"},
		{"empty string is a value", "", ""},
		{"bytes", []byte("abc"), "abc"},
		{"int", int64(-42), "-42"},
		{"float", 12.5, "12.5"},
		{"bool", true, "true"},
		{"time", moment, "2025-06-01T12:30:00Z"},
		{"midnight date", time.Date(2025, 1, 6, 0, 0, 0, 0, time.UTC), "2025-01-06"},
		{"numeric", pgtype.Numeric{Int: big.NewInt(12345), Exp: -2, Valid: true}, "123.45"},
		{"numeric nan", pgtype.Numeric{NaN: true, Valid: true}, "NaN"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := formatCell(c.value, 64, false); got != c.want {
				t.Fatalf("formatCell(%#v) = %q, want %q", c.value, got, c.want)
			}
		})
	}

	if got := formatCellWithOID(moment, pgtype.DateOID, 64, false); got != "2025-06-01" {
		t.Fatalf("formatCellWithOID(DateOID) = %q, want 2025-06-01", got)
	}
}

func TestFormatCellTruncatesOnRuneBoundary(t *testing.T) {
	// "şşş" is two bytes per rune; cutting at byte 3 would split the second rune.
	got := formatCell("şşş", 3, false)
	if !strings.HasSuffix(got, "…") {
		t.Fatalf("long cell was not marked: %q", got)
	}
	if strings.ContainsRune(got, '\ufffd') {
		t.Fatalf("cell was cut mid-rune: %q", got)
	}
	if len(got) > 6 {
		t.Fatalf("cell kept too much: %q", got)
	}
}

func TestFormatCellKeepsExactLength(t *testing.T) {
	if got := formatCell("abcd", 4, false); got != "abcd" {
		t.Fatalf("cell at the limit was changed: %q", got)
	}
}

func TestFormatCellRedactsPIIBeforeTruncate(t *testing.T) {
	cases := []struct {
		name      string
		value     any
		maxBytes  int
		redactPII bool
		want      string
		forbid    string
	}{
		{
			name:      "string TCKN and email redacted",
			value:     "Musteri 10000000146 / ali.veli@example.com",
			maxBytes:  128,
			redactPII: true,
			want:      "Musteri [REDACTED_TCKN] / [REDACTED_EMAIL]",
		},
		{
			name:      "bytes IBAN redacted",
			value:     []byte("IBAN TR330006100519786457841326"),
			maxBytes:  128,
			redactPII: true,
			want:      "IBAN [REDACTED_IBAN]",
		},
		{
			name:      "redaction happens before truncation so digits never leak",
			value:     "not: 10000000146 bitis",
			maxBytes:  12,
			redactPII: true,
			forbid:    "100000",
		},
		{
			name:      "invalid 11-digit order id untouched",
			value:     "Siparis 12345678900 onaylandi",
			maxBytes:  128,
			redactPII: true,
			want:      "Siparis 12345678900 onaylandi",
		},
		{
			name:      "numeric int64 skipped even if checksum matches",
			value:     int64(10000000146),
			maxBytes:  64,
			redactPII: true,
			want:      "10000000146",
		},
		{
			name:      "redact off leaves text intact",
			value:     "ali.veli@example.com",
			maxBytes:  64,
			redactPII: false,
			want:      "ali.veli@example.com",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := formatCell(tc.value, tc.maxBytes, tc.redactPII)
			if tc.want != "" && got != tc.want {
				t.Fatalf("formatCell() = %q, want %q", got, tc.want)
			}
			if tc.forbid != "" && strings.Contains(got, tc.forbid) {
				t.Fatalf("formatCell() leaked %q in %q", tc.forbid, got)
			}
		})
	}
}

func TestNoticeHubIsolationAndCap(t *testing.T) {
	hub := NewNoticeHub()
	connA := new(pgconn.PgConn)
	connB := new(pgconn.PgConn)

	// Nil safety.
	var nilHub *NoticeHub
	if got := nilHub.attach(connA)(); got != nil {
		t.Fatalf("nil hub detach = %v, want nil", got)
	}
	hub.handleNotice(connA, &pgconn.Notice{Severity: "NOTICE", Message: "before attach"})

	var wg sync.WaitGroup
	var gotA, gotB []string
	wg.Add(2)
	go func() {
		defer wg.Done()
		detach := hub.attach(connA)
		for i := 0; i < maxPreviewWarnings+5; i++ {
			hub.handleNotice(connA, &pgconn.Notice{Severity: "WARNING", Message: "from-A"})
		}
		gotA = detach()
		// Idempotent second call returns the same captured slice.
		if again := detach(); len(again) != len(gotA) {
			t.Errorf("second detach len = %d, want %d", len(again), len(gotA))
		}
	}()
	go func() {
		defer wg.Done()
		detach := hub.attach(connB)
		hub.handleNotice(connB, &pgconn.Notice{Severity: "NOTICE", Message: "from-B"})
		gotB = detach()
	}()
	wg.Wait()

	// Notices after detach must be ignored.
	hub.handleNotice(connA, &pgconn.Notice{Severity: "NOTICE", Message: "after detach"})

	if len(gotA) != maxPreviewWarnings {
		t.Fatalf("connA notices = %d, want cap %d", len(gotA), maxPreviewWarnings)
	}
	for _, w := range gotA {
		if w != "WARNING: from-A" {
			t.Fatalf("connA got unexpected warning %q", w)
		}
	}
	if len(gotB) != 1 || gotB[0] != "NOTICE: from-B" {
		t.Fatalf("connB notices = %v, want [NOTICE: from-B]", gotB)
	}
}

func TestAttachNoticesChainsPreviousHandler(t *testing.T) {
	poolCfg, err := pgxpool.ParseConfig("postgres://ai_readonly:pw@localhost:5432/company")
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	prevCalled := 0
	poolCfg.ConnConfig.OnNotice = func(*pgconn.PgConn, *pgconn.Notice) {
		prevCalled++
	}

	hub := AttachNotices(poolCfg)
	conn := new(pgconn.PgConn)
	detach := hub.attach(conn)
	poolCfg.ConnConfig.OnNotice(conn, &pgconn.Notice{Severity: "NOTICE", Message: "chained"})
	got := detach()

	if prevCalled != 1 {
		t.Fatalf("previous OnNotice called %d times, want 1", prevCalled)
	}
	if len(got) != 1 || got[0] != "NOTICE: chained" {
		t.Fatalf("captured warnings = %v, want [NOTICE: chained]", got)
	}
}

// The integration test needs a reachable database and is skipped otherwise; the
// unit suite must stay green on a laptop with nothing running.
func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("PG_TEST_DSN")
	if dsn == "" {
		t.Skip("PG_TEST_DSN is not set")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func TestExecuteRejectsWrites(t *testing.T) {
	pool := testPool(t)
	executor := New(pool, Limits{MaxRows: 10, MaxCellBytes: 256})

	_, err := executor.Execute(context.Background(), Artifact{
		Kind: "sql",
		SQL:  "INSERT INTO ai.orders (id, customer_id, order_date) VALUES (999999, 1, now())",
	})
	if err == nil {
		t.Fatal("INSERT succeeded; the executor is not read-only")
	}
	// Grants fire before the transaction mode: the role has SELECT only, so the
	// view refuses the write (42501) and the read-only transaction never gets to say
	// 25006. Both are refusals; the transaction mode is asserted separately.
	if !strings.Contains(err.Error(), "42501") && !strings.Contains(err.Error(), "25006") {
		t.Fatalf("want SQLSTATE 42501 or 25006, got %v", err)
	}
}

func TestExecuteRunsInAReadOnlyTransaction(t *testing.T) {
	pool := testPool(t)
	executor := New(pool, Limits{MaxRows: 1, MaxCellBytes: 64})

	result, err := executor.Execute(context.Background(), Artifact{
		Kind: "sql",
		SQL:  "SELECT current_setting('transaction_read_only') AS ro",
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if len(result.Rows) != 1 || result.Rows[0][0] != "on" {
		t.Fatalf("transaction_read_only = %v, want on", result.Rows)
	}
}

func TestExecuteCapsRows(t *testing.T) {
	pool := testPool(t)
	executor := New(pool, Limits{MaxRows: 5, MaxCellBytes: 256})

	result, err := executor.Execute(context.Background(), Artifact{
		Kind: "sql",
		SQL:  "SELECT generate_series(1, 500) AS n",
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if result.RowCount != 5 || !result.Truncated {
		t.Fatalf("row_count=%d truncated=%v, want 5 and true", result.RowCount, result.Truncated)
	}
}

func TestParsePreview(t *testing.T) {
	raw := []byte(`[{"Plan":{"Node Type":"Aggregate","Total Cost":10.5,"Plan Rows":1,"Plans":[{"Node Type":"Seq Scan","Relation Name":"orders","Total Cost":2.77,"Plan Rows":118}]}}]`)
	preview, err := parsePreview(raw)
	if err != nil {
		t.Fatalf("parsePreview: %v", err)
	}
	if preview.EstCost != 10.5 {
		t.Fatalf("EstCost = %g, want 10.5", preview.EstCost)
	}
	if preview.PlanRows != 1 {
		t.Fatalf("PlanRows = %d, want 1", preview.PlanRows)
	}
	if preview.RawJSON != string(raw) {
		t.Fatalf("RawJSON = %q, want original document", preview.RawJSON)
	}
	if !strings.Contains(preview.Plan, "Aggregate (cost=10.5 rows=1)") {
		t.Fatalf("root summary missing: %q", preview.Plan)
	}
	if !strings.Contains(preview.Plan, "Seq Scan on orders (cost=2.77 rows=118)") {
		t.Fatalf("child summary missing: %q", preview.Plan)
	}
}

func TestParsePreviewRejectsBadJSON(t *testing.T) {
	if _, err := parsePreview([]byte(`not json`)); err == nil {
		t.Fatal("bad JSON parsed without error")
	}
	if _, err := parsePreview([]byte(`[]`)); err == nil {
		t.Fatal("empty document parsed without error")
	}
}

func TestPreviewDoesNotRunTheQuery(t *testing.T) {
	dsn := os.Getenv("PG_TEST_DSN")
	if dsn == "" {
		t.Skip("PG_TEST_DSN is not set")
	}
	poolCfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	hub := AttachNotices(poolCfg)
	pool, err := pgxpool.NewWithConfig(context.Background(), poolCfg)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	t.Cleanup(pool.Close)

	executor := NewWithNotices(pool, Limits{MaxRows: 5, MaxCellBytes: 256, RedactCells: true}, hub)

	preview, err := executor.Preview(context.Background(), Artifact{
		Kind: "sql",
		SQL:  "SELECT count(*) FROM ai.orders",
	})
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	if !strings.Contains(preview.Plan, "cost=") {
		t.Fatalf("unexpected plan: %q", preview.Plan)
	}
	if preview.EstCost <= 0 {
		t.Fatalf("EstCost = %g, want positive", preview.EstCost)
	}
	if preview.PlanRows <= 0 {
		t.Fatalf("PlanRows = %d, want positive", preview.PlanRows)
	}
	if !strings.Contains(preview.RawJSON, `"Node Type"`) {
		t.Fatalf("RawJSON missing plan node: %q", preview.RawJSON)
	}
	// "actual time" only appears with ANALYZE, which would have run the query.
	if strings.Contains(preview.Plan, "actual time") {
		t.Fatalf("preview ran the query: %q", preview.Plan)
	}
}

func TestConfigurePoolDefaults(t *testing.T) {
	poolCfg, err := pgxpool.ParseConfig("postgres://ai_readonly:pw@localhost:5432/company")
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	ConfigurePool(poolCfg, 4)

	if poolCfg.MaxConns != 4 {
		t.Fatalf("MaxConns = %d, want 4", poolCfg.MaxConns)
	}
	if poolCfg.MinConns != 1 {
		t.Fatalf("MinConns = %d, want 1", poolCfg.MinConns)
	}
	if poolCfg.MaxConnLifetime != 30*time.Minute {
		t.Fatalf("MaxConnLifetime = %s, want 30m", poolCfg.MaxConnLifetime)
	}
	if poolCfg.MaxConnIdleTime != 10*time.Minute {
		t.Fatalf("MaxConnIdleTime = %s, want 10m", poolCfg.MaxConnIdleTime)
	}
	if poolCfg.HealthCheckPeriod != 1*time.Minute {
		t.Fatalf("HealthCheckPeriod = %s, want 1m", poolCfg.HealthCheckPeriod)
	}
	if poolCfg.ConnConfig.DefaultQueryExecMode != pgx.QueryExecModeExec {
		t.Fatalf("DefaultQueryExecMode = %v, want QueryExecModeExec", poolCfg.ConnConfig.DefaultQueryExecMode)
	}
}

func TestStatementTimeoutSQL(t *testing.T) {
	if got := statementTimeoutSQL(15 * time.Second); got != "SET LOCAL statement_timeout = 15000" {
		t.Fatalf("got %q, want SET LOCAL statement_timeout = 15000", got)
	}
	if got := statementTimeoutSQL(500 * time.Microsecond); got != "SET LOCAL statement_timeout = 1" {
		t.Fatalf("sub-ms got %q, want 1ms floor", got)
	}
}

func TestExecuteAppliesSetLocalStatementTimeout(t *testing.T) {
	dsn := os.Getenv("PG_TEST_DSN")
	if dsn == "" {
		t.Skip("PG_TEST_DSN is not set")
	}
	poolCfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	ConfigurePool(poolCfg, 2)
	pool, err := pgxpool.NewWithConfig(context.Background(), poolCfg)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	t.Cleanup(pool.Close)

	executor := New(pool, Limits{
		MaxRows:          5,
		MaxCellBytes:     256,
		StatementTimeout: 7 * time.Second,
	})
	res, err := executor.Execute(context.Background(), Artifact{
		Kind: "sql",
		SQL:  "SHOW statement_timeout",
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(res.Rows) != 1 || len(res.Rows[0]) != 1 || res.Rows[0][0] != "7s" {
		t.Fatalf("SHOW statement_timeout = %v, want [[7s]]", res.Rows)
	}
}
