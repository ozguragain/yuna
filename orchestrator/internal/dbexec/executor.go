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
	Warnings []string
}

type Executor interface {
	Preview(ctx context.Context, a Artifact) (Preview, error) // Explain no return
	Execute(ctx context.Context, a Artifact) (Result, error)  // Timeout and row cap
}
