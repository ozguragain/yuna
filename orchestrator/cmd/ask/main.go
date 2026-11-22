// Command ask is the measurement tool: one question in, one SQL statement and its
// rows out.
//
// It is not the product path — no Slack, no approval, no store (D-12). The point is
// a repeatable run per retrieval arm, with the answer printed in a shape the
// evaluation script can consume.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/ozguragain/yuna/orchestrator/internal/ai"
	"github.com/ozguragain/yuna/orchestrator/internal/config"
	"github.com/ozguragain/yuna/orchestrator/internal/dbexec"
)

const (
	exitOK      = 0
	exitUsage   = 2 // bad flags, bad config
	exitReject  = 3 // the engine refused: the question is outside the schema
	exitEngine  = 4 // generation failed: 502, 503, 504, transport
	exitDBError = 5
)

type output struct {
	ID           string     `json:"id,omitempty"`
	Question     string     `json:"question"`
	Status       string     `json:"status"`
	SQL          string     `json:"sql,omitempty"`
	Explanation  string     `json:"explanation,omitempty"`
	Columns      []string   `json:"columns,omitempty"`
	Rows         [][]string `json:"rows,omitempty"`
	RowCount     int        `json:"row_count"`
	Truncated    bool       `json:"truncated"`
	DBDurationMS int64      `json:"db_duration_ms"`
	Model        string     `json:"model,omitempty"`
	LatencyMS    int        `json:"latency_ms"`
}

func main() { os.Exit(run()) }

func run() int {
	question := flag.String("q", "", "question to send to the engine")
	sqlText := flag.String("sql", "", "run this SQL instead of asking the engine (operator check)")
	id := flag.String("id", "", "golden question id, carried into the output")
	locale := flag.String("locale", "", "explanation language (default: engine default)")
	asJSON := flag.Bool("json", false, "print one JSON object")
	preview := flag.Bool("preview", false, "print EXPLAIN instead of running the query")
	maxRows := flag.Int("max-rows", 0, "row cap (default: QUERY_MAX_ROWS)")
	flag.Parse()

	if *sqlText == "" && *question == "" {
		fmt.Fprintln(os.Stderr, "ask: -q or -sql is required")
		flag.Usage()
		return exitUsage
	}

	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(os.Stderr, "ask: config: %v\n", err)
		return exitUsage
	}

	ctx, cancel := context.WithTimeout(context.Background(), cfg.AI.Timeout+cfg.Query.Timeout+5*time.Second)
	defer cancel()

	poolConfig, err := pgxpool.ParseConfig(cfg.Postgres.DSN())
	if err != nil {
		fmt.Fprintf(os.Stderr, "ask: dsn: %v\n", err)
		return exitUsage
	}
	// One connection: this CLI shares the role's CONNECTION LIMIT with the server.
	poolConfig.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ask: pool: %v\n", err)
		return exitUsage
	}
	defer pool.Close()

	out := output{ID: *id, Question: *question}
	sql := *sqlText
	if sql == "" {
		client := ai.New(cfg.AI)
		reply, err := client.Generate(ctx, ai.Request{
			// The engine validates req_ + 12 hex; a golden id must not be smuggled in.
			Question: *question,
			UserContext: func() *ai.UserContext {
				if *locale == "" {
					return nil
				}
				return &ai.UserContext{Locale: *locale}
			}(),
		})
		if err != nil {
			var apiErr *ai.APIError
			if errors.As(err, &apiErr) && apiErr.Code == "NO_RELEVANT_SCHEMA" {
				out.Status = "rejected"
				emit(out, *asJSON)
				fmt.Fprintf(os.Stderr, "ask: rejected: %s\n", apiErr.Message)
				return exitReject
			}
			fmt.Fprintf(os.Stderr, "ask: generate: %v\n", err)
			return exitEngine
		}
		sql = reply.SQL
		out.SQL = reply.SQL
		out.Explanation = reply.Explanation
		out.Model = reply.Model.Name
		out.LatencyMS = reply.LatencyMS
	} else {
		out.SQL = sql
		out.Explanation = "supplied with -sql"
	}

	limits := dbexec.Limits{MaxRows: cfg.Query.MaxRows, MaxCellBytes: cfg.Query.MaxCellBytes}
	if *maxRows > 0 {
		limits.MaxRows = *maxRows
	}
	executor := dbexec.New(pool, limits)

	if *preview {
		plan, err := executor.Preview(ctx, dbexec.Artifact{Kind: "sql", SQL: sql})
		if err != nil {
			fmt.Fprintf(os.Stderr, "ask: %v\n", err)
			return exitDBError
		}
		fmt.Println(plan.Plan)
		return exitOK
	}

	queryCtx, cancelQuery := context.WithTimeout(ctx, cfg.Query.Timeout)
	defer cancelQuery()
	result, err := executor.Execute(queryCtx, dbexec.Artifact{Kind: "sql", SQL: sql})
	if err != nil {
		out.Status = "db_error"
		emit(out, *asJSON)
		fmt.Fprintf(os.Stderr, "ask: %v\n", err)
		return exitDBError
	}

	out.Status = "answered"
	out.Columns = result.Columns
	out.Rows = result.Rows
	out.RowCount = result.RowCount
	out.Truncated = result.Truncated
	out.DBDurationMS = result.Duration.Milliseconds()
	emit(out, *asJSON)
	return exitOK
}

func emit(out output, asJSON bool) {
	if asJSON {
		encoder := json.NewEncoder(os.Stdout)
		encoder.SetEscapeHTML(false) // keep < and > readable in SQL
		_ = encoder.Encode(out)
		return
	}
	if out.Status != "answered" {
		fmt.Println(out.Status)
		return
	}
	fmt.Println(out.SQL)
	if out.Explanation != "" {
		fmt.Printf("\n-- %s\n", out.Explanation)
	}
	if len(out.Columns) > 0 {
		table := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(table, strings.Join(out.Columns, "\t"))
		for _, row := range out.Rows {
			fmt.Fprintln(table, strings.Join(row, "\t"))
		}
		_ = table.Flush()
	}
	fmt.Printf("\n%d rows", out.RowCount)
	if out.Truncated {
		fmt.Print(" (truncated: the cap was hit)")
	}
	fmt.Printf(" · %d ms", out.DBDurationMS)
	if out.Model != "" {
		fmt.Printf(" · %s · %d ms", out.Model, out.LatencyMS)
	}
	fmt.Println()
}
