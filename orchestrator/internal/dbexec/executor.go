package dbexec

import (
	"context"
	"time"
)

type Artifact struct {
	Kind     string
	Tool     string
	SQL      string
	ArgsHash string
}

type Result struct {
	Columns   []string
	Rows      [][]string
	RowCount  int
	Truncated bool
	Duration  time.Duration
}

type Preview struct {
	Plan     string
	EstCost  float64
	PlanRows int64
	RawJSON  string
	Warnings []string
}

type Executor interface {
	Preview(ctx context.Context, a Artifact) (Preview, error)
	Execute(ctx context.Context, a Artifact) (Result, error)
}
