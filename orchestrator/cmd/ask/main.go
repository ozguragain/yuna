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
	"github.com/ozguragain/yuna/orchestrator/internal/redact"
)

const (
	exitOK      = 0
	exitUsage   = 2
	exitReject  = 3
	exitEngine  = 4
	exitDBError = 5
)

type output struct {
	ID                string          `json:"id,omitempty"`
	Question          string          `json:"question"`
	Status            string          `json:"status"`
	SQL               string          `json:"sql,omitempty"`
	Explanation       string          `json:"explanation,omitempty"`
	ContextRefs       *ai.ContextRefs `json:"context_refs,omitempty"`
	RetrievalFallback bool            `json:"retrieval_fallback,omitempty"`
	PromptChars       int             `json:"prompt_chars,omitempty"`
	PromptVersion     string          `json:"prompt_version,omitempty"`
	ReferenceDate     string          `json:"reference_date,omitempty"`
	MinDistance       *float64        `json:"min_distance,omitempty"`
	PromptTokens      *int            `json:"prompt_tokens,omitempty"`
	CachedTokens      *int            `json:"cached_tokens,omitempty"`
	CacheHitRatio     *float64        `json:"cache_hit_ratio,omitempty"`
	ASTRetried        bool            `json:"ast_retried,omitempty"`
	GuardUnknown      int             `json:"guard_unknown,omitempty"`
	PIIMaskedCount    int             `json:"pii_masked_count,omitempty"`
	PIITypes          []string        `json:"pii_types,omitempty"`
	Columns           []string        `json:"columns,omitempty"`
	Rows              [][]string      `json:"rows,omitempty"`
	RowCount          int             `json:"row_count"`
	Truncated         bool            `json:"truncated"`
	DBDurationMS      int64           `json:"db_duration_ms"`
	Model             string          `json:"model,omitempty"`
	LatencyMS         int             `json:"latency_ms"`
	ErrorCode         string          `json:"error_code,omitempty"`
	ErrorMessage      string          `json:"error_message,omitempty"`
	HTTPStatus        int             `json:"http_status,omitempty"`
	Plan              string          `json:"plan,omitempty"`
	EstCost           float64         `json:"est_cost,omitempty"`
	PlanRows          int64           `json:"plan_rows,omitempty"`
	RawPlan           json.RawMessage `json:"raw_plan,omitempty"`
	Warnings          []string        `json:"warnings,omitempty"`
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
	poolConfig.MaxConns = 1
	notices := dbexec.AttachNotices(poolConfig)
	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ask: pool: %v\n", err)
		return exitUsage
	}
	defer pool.Close()

	q := *question
	out := output{ID: *id, Question: q}
	sql := *sqlText
	if sql == "" {
		if cfg.PII.Mode != "off" {
			red := redact.Text(q)
			if red.Count > 0 {
				out.PIIMaskedCount = red.Count
				out.PIITypes = red.TypeStrings()
				fmt.Fprintf(os.Stderr, "ask: pii detected mode=%s pii_masked_count=%d pii_types=%s\n",
					cfg.PII.Mode, red.Count, red.TypesCSV())
				if cfg.PII.Mode == "block" {
					out.Question = red.Text
					out.Status = "pii_blocked"
					out.ErrorCode = "PII_BLOCKED"
					out.ErrorMessage = "input blocked by PII policy"
					emit(out, *asJSON)
					return exitReject
				}
				q = red.Text
				out.Question = q
			}
		}

		client := ai.New(cfg.AI)
		reply, err := client.Generate(ctx, ai.Request{
			Question: q,
			UserContext: func() *ai.UserContext {
				if *locale == "" {
					return nil
				}
				return &ai.UserContext{Locale: *locale}
			}(),
		})
		if err != nil {
			var apiErr *ai.APIError
			if errors.As(err, &apiErr) {
				out.ErrorCode = apiErr.Code
				out.ErrorMessage = apiErr.Message
				out.HTTPStatus = apiErr.Status
				if apiErr.Code == "NO_RELEVANT_SCHEMA" {
					out.Status = "rejected"
					emit(out, *asJSON)
					fmt.Fprintf(os.Stderr, "ask: rejected: %s\n", apiErr.Message)
					return exitReject
				}
			} else {
				out.ErrorCode = "TRANSPORT"
				out.ErrorMessage = err.Error()
			}
			out.Status = "engine_error"
			emit(out, *asJSON)
			fmt.Fprintf(os.Stderr, "ask: generate: %v\n", err)
			return exitEngine
		}
		sql = reply.SQL
		refs := reply.ContextRefs
		out.SQL = reply.SQL
		out.Explanation = reply.Explanation
		out.ContextRefs = &refs
		out.RetrievalFallback = reply.RetrievalFallback
		out.PromptChars = reply.PromptChars
		out.PromptVersion = reply.PromptVersion
		out.ReferenceDate = reply.ReferenceDate
		out.MinDistance = reply.MinDistance
		out.PromptTokens = reply.PromptTokens
		out.CachedTokens = reply.CachedTokens
		out.CacheHitRatio = reply.CacheHitRatio
		out.ASTRetried = reply.ASTRetried
		out.GuardUnknown = reply.GuardUnknown
		out.Model = reply.Model.Name
		out.LatencyMS = reply.LatencyMS
	} else {
		out.SQL = sql
		out.Explanation = "supplied with -sql"
	}

	limits := dbexec.Limits{
		MaxRows:      cfg.Query.MaxRows,
		MaxCellBytes: cfg.Query.MaxCellBytes,
		RedactCells:  cfg.PII.Mode != "off",
	}
	if *maxRows > 0 {
		limits.MaxRows = *maxRows
	}
	executor := dbexec.NewWithNotices(pool, limits, notices)

	if *preview {
		plan, err := executor.Preview(ctx, dbexec.Artifact{Kind: "sql", SQL: sql})
		if err != nil {
			fmt.Fprintf(os.Stderr, "ask: %v\n", err)
			return exitDBError
		}
		if *asJSON {
			out.Status = "preview"
			out.Plan = plan.Plan
			out.EstCost = plan.EstCost
			out.PlanRows = plan.PlanRows
			out.RawPlan = json.RawMessage(plan.RawJSON)
			out.Warnings = plan.Warnings
			emit(out, true)
			return exitOK
		}
		fmt.Printf("est_cost=%g plan_rows=%d\n", plan.EstCost, plan.PlanRows)
		for _, w := range plan.Warnings {
			fmt.Printf("warning: %s\n", w)
		}
		fmt.Println(plan.Plan)
		return exitOK
	}

	queryCtx, cancelQuery := context.WithTimeout(ctx, cfg.Query.Timeout)
	defer cancelQuery()
	result, err := executor.Execute(queryCtx, dbexec.Artifact{Kind: "sql", SQL: sql})
	if err != nil {
		out.Status = "db_error"
		out.ErrorMessage = err.Error()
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
		encoder.SetEscapeHTML(false)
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
