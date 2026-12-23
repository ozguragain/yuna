package dbexec

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ozguragain/yuna/orchestrator/internal/redact"
)

const (
	DefaultPoolMinConns          int32 = 1
	DefaultPoolMaxConnLifetime         = 30 * time.Minute
	DefaultPoolMaxConnIdleTime         = 10 * time.Minute
	DefaultPoolHealthCheckPeriod       = 1 * time.Minute
)

// ConfigurePool applies Yuna's production pgxpool defaults: at least one warm
// connection, bounded lifetime/idle times for cloud firewalls, and
// QueryExecModeExec so ad-hoc LLM SQL neither bloats Postgres prepared
// statement caches nor breaks PgBouncer transaction pooling.
func ConfigurePool(poolCfg *pgxpool.Config, maxConns int) {
	if poolCfg == nil {
		return
	}
	if maxConns > 0 {
		poolCfg.MaxConns = int32(maxConns)
		minConns := DefaultPoolMinConns
		if poolCfg.MaxConns < minConns {
			minConns = poolCfg.MaxConns
		}
		poolCfg.MinConns = minConns
	}
	poolCfg.MaxConnLifetime = DefaultPoolMaxConnLifetime
	poolCfg.MaxConnIdleTime = DefaultPoolMaxConnIdleTime
	poolCfg.HealthCheckPeriod = DefaultPoolHealthCheckPeriod
	if poolCfg.ConnConfig != nil {
		poolCfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeExec
	}
}

func statementTimeoutSQL(d time.Duration) string {
	ms := d.Milliseconds()
	if ms < 1 {
		ms = 1
	}
	return fmt.Sprintf("SET LOCAL statement_timeout = %d", ms)
}

func applyTxStatementTimeout(ctx context.Context, tx pgx.Tx, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, statementTimeoutSQL(d)); err != nil {
		return fmt.Errorf("set statement_timeout: %w", err)
	}
	return nil
}

type Limits struct {
	MaxRows          int
	MaxCellBytes     int
	RedactCells      bool
	StatementTimeout time.Duration
}

type Postgres struct {
	pool    *pgxpool.Pool
	limits  Limits
	notices *NoticeHub
}

func New(pool *pgxpool.Pool, limits Limits) *Postgres {
	return NewWithNotices(pool, limits, nil)
}

func NewWithNotices(pool *pgxpool.Pool, limits Limits, notices *NoticeHub) *Postgres {
	return &Postgres{pool: pool, limits: limits, notices: notices}
}

type explainDocument struct {
	Plan explainNode `json:"Plan"`
}

type explainNode struct {
	NodeType     string        `json:"Node Type"`
	RelationName string        `json:"Relation Name"`
	Alias        string        `json:"Alias"`
	IndexName    string        `json:"Index Name"`
	TotalCost    float64       `json:"Total Cost"`
	PlanRows     int64         `json:"Plan Rows"`
	Plans        []explainNode `json:"Plans"`
}

func parsePreview(raw []byte) (Preview, error) {
	var docs []explainDocument
	if err := json.Unmarshal(raw, &docs); err != nil {
		return Preview{}, fmt.Errorf("explain: %w", err)
	}
	if len(docs) != 1 {
		return Preview{}, fmt.Errorf("explain: want one document, got %d", len(docs))
	}
	root := docs[0].Plan
	var lines []string
	summarizeNode(&root, 0, &lines)
	return Preview{
		Plan:     strings.Join(lines, "\n"),
		EstCost:  root.TotalCost,
		PlanRows: root.PlanRows,
		RawJSON:  string(raw),
	}, nil
}

func summarizeNode(node *explainNode, depth int, lines *[]string) {
	label := node.NodeType
	if node.RelationName != "" {
		label += " on " + node.RelationName
	}
	if node.IndexName != "" {
		label += " using " + node.IndexName
	}
	if node.Alias != "" && node.Alias != node.RelationName {
		label += " " + node.Alias
	}
	*lines = append(*lines, fmt.Sprintf("%s%s (cost=%g rows=%d)", strings.Repeat("  ", depth), label, node.TotalCost, node.PlanRows))
	for i := range node.Plans {
		summarizeNode(&node.Plans[i], depth+1, lines)
	}
}

func (p *Postgres) Preview(ctx context.Context, a Artifact) (Preview, error) {
	conn, err := p.pool.Acquire(ctx)
	if err != nil {
		return Preview{}, fmt.Errorf("acquire: %w", err)
	}
	defer conn.Release()

	detach := p.notices.attach(conn.Conn().PgConn())
	defer detach()

	tx, err := conn.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return Preview{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := applyTxStatementTimeout(ctx, tx, p.limits.StatementTimeout); err != nil {
		return Preview{}, err
	}

	var raw []byte
	if err := tx.QueryRow(ctx, "EXPLAIN (FORMAT JSON) "+a.SQL).Scan(&raw); err != nil {
		return Preview{}, fmt.Errorf("explain: %w", err)
	}
	preview, err := parsePreview(raw)
	if err != nil {
		return Preview{}, err
	}
	preview.Warnings = detach()
	return preview, nil
}

func (p *Postgres) Execute(ctx context.Context, a Artifact) (Result, error) {
	started := time.Now()
	tx, err := p.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return Result{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := applyTxStatementTimeout(ctx, tx, p.limits.StatementTimeout); err != nil {
		return Result{}, err
	}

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
			out.Truncated = true
			break
		}
		values, err := rows.Values()
		if err != nil {
			return Result{}, fmt.Errorf("row: %w", err)
		}
		row := make([]string, len(values))
		for i, value := range values {
			var oid uint32
			if i < len(fields) {
				oid = fields[i].DataTypeOID
			}
			row[i] = formatCellWithOID(value, oid, p.limits.MaxCellBytes, p.limits.RedactCells)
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
	if n.Int != nil {
		return n.Int.String()
	}
	return "NUMERIC"
}

func formatCell(value any, maxBytes int, redactPII bool) string {
	return formatCellWithOID(value, 0, maxBytes, redactPII)
}

func formatCellWithOID(value any, dataTypeOID uint32, maxBytes int, redactPII bool) string {
	var (
		text      string
		mayHasPII bool
	)
	switch v := value.(type) {
	case nil:
		return "NULL"
	case time.Time:
		if dataTypeOID == pgtype.DateOID || (v.Hour() == 0 && v.Minute() == 0 && v.Second() == 0 && v.Nanosecond() == 0) {
			text = v.Format(time.DateOnly)
		} else {
			text = v.Format(time.RFC3339)
		}
	case []byte:
		text = string(v)
		mayHasPII = true
	case string:
		text = v
		mayHasPII = true
	case int64:
		text = strconv.FormatInt(v, 10)
	case float64:
		text = strconv.FormatFloat(v, 'f', -1, 64)
	case bool:
		text = strconv.FormatBool(v)
	case pgtype.Numeric:
		text = formatNumeric(v)
	default:
		text = fmt.Sprint(v)
		mayHasPII = true
	}
	if redactPII && mayHasPII {
		text = redact.Text(text).Text
	}
	if len(text) <= maxBytes {
		return text
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut] + "…"
}
