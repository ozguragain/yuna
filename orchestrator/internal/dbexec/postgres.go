package dbexec

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Limits are the caller's policy: the CLI reads one screen, the server reads a
// Slack message. The executor does not pick either.
type Limits struct {
	MaxRows      int
	MaxCellBytes int
}

type Postgres struct {
	pool   *pgxpool.Pool
	limits Limits
}

// New wraps a pool the caller owns and sizes; sharing the role's CONNECTION LIMIT
// is a decision for the process that also talks to Postgres elsewhere.
func New(pool *pgxpool.Pool, limits Limits) *Postgres {
	return &Postgres{pool: pool, limits: limits}
}

func (p *Postgres) Preview(ctx context.Context, a Artifact) (Preview, error) {
	// EXPLAIN without ANALYZE: the plan must not run the query, or the row cap and
	// the read-only role would both be tested by accident.
	rows, err := p.pool.Query(ctx, "EXPLAIN (FORMAT TEXT) "+a.SQL)
	if err != nil {
		return Preview{}, fmt.Errorf("explain: %w", err)
	}
	defer rows.Close()

	var lines []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			return Preview{}, fmt.Errorf("explain: %w", err)
		}
		lines = append(lines, line)
	}
	if err := rows.Err(); err != nil {
		return Preview{}, fmt.Errorf("explain: %w", err)
	}
	return Preview{Plan: strings.Join(lines, "\n")}, nil
}

func (p *Postgres) Execute(ctx context.Context, a Artifact) (Result, error) {
	started := time.Now()
	// Read-only transaction, not a manual BEGIN: a pooled connection may hand the
	// SELECT to a different session, which then runs outside the transaction.
	tx, err := p.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return Result{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	rows, err := tx.Query(ctx, a.SQL)
	if err != nil {
		return Result{}, fmt.Errorf("query: %w", err)
	}
	defer rows.Close()

	fields := rows.FieldDescriptions()
	out := Result{Columns: make([]string, len(fields))}
	for i, field := range fields {
		out.Columns[i] = field.Name
	}

	for rows.Next() {
		if len(out.Rows) == p.limits.MaxRows {
			// One row past the cap proves there is more; LIMIT is never added to the
			// SQL, so the approved text and the executed text stay the same.
			out.Truncated = true
			break
		}
		values, err := rows.Values()
		if err != nil {
			return Result{}, fmt.Errorf("row: %w", err)
		}
		row := make([]string, len(values))
		for i, value := range values {
			row[i] = formatCell(value, p.limits.MaxCellBytes)
		}
		out.Rows = append(out.Rows, row)
	}
	if err := rows.Err(); err != nil {
		return Result{}, fmt.Errorf("rows: %w", err)
	}

	out.RowCount = len(out.Rows)
	out.Duration = time.Since(started)
	return out, nil
}

func formatNumeric(n pgtype.Numeric) string {
	if !n.Valid {
		return "NULL"
	}
	if n.NaN {
		return "NaN"
	}
	if f, err := n.Float64Value(); err == nil && f.Valid && !math.IsInf(f.Float64, 0) {
		return strconv.FormatFloat(f.Float64, 'f', -1, 64)
	}
	// Beyond float64 precision the exact decimal is the point; keep the source.
	if n.Int != nil {
		return n.Int.String()
	}
	return "NUMERIC"
}

// formatCell renders a pgx value as text. NULL stays NULL: an empty string is a
// value the user can see, and confusing the two corrupts every aggregate review.
func formatCell(value any, maxBytes int) string {
	var text string
	switch v := value.(type) {
	case nil:
		return "NULL"
	case time.Time:
		text = v.Format(time.RFC3339)
	case []byte:
		text = string(v)
	case string:
		text = v
	case int64:
		text = strconv.FormatInt(v, 10)
	case float64:
		text = strconv.FormatFloat(v, 'f', -1, 64)
	case bool:
		text = strconv.FormatBool(v)
	case pgtype.Numeric:
		// SUM() over numeric arrives as pgtype.Numeric; fmt.Sprint would print the
		// struct, and an aggregate column full of braces reads as a bug.
		text = formatNumeric(v)
	default:
		text = fmt.Sprint(v)
	}
	if len(text) <= maxBytes {
		return text
	}
	// Cut on a rune boundary; a half rune renders as a replacement box.
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut] + "…"
}
