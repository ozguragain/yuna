package dbexec

import (
	"context"
	"math/big"
	"os"
	"strings"
	"testing"
	"time"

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
		{"numeric", pgtype.Numeric{Int: big.NewInt(12345), Exp: -2, Valid: true}, "123.45"},
		{"numeric nan", pgtype.Numeric{NaN: true, Valid: true}, "NaN"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := formatCell(c.value, 64); got != c.want {
				t.Fatalf("formatCell(%#v) = %q, want %q", c.value, got, c.want)
			}
		})
	}
}

func TestFormatCellTruncatesOnRuneBoundary(t *testing.T) {
	// "şşş" is two bytes per rune; cutting at byte 3 would split the second rune.
	got := formatCell("şşş", 3)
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
	if got := formatCell("abcd", 4); got != "abcd" {
		t.Fatalf("cell at the limit was changed: %q", got)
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
	pool := testPool(t)
	executor := New(pool, Limits{MaxRows: 5, MaxCellBytes: 256})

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
