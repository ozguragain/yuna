package store

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"time"
)

type Status string

const (
	StatusGenerating      Status = "GENERATING"
	StatusPendingApproval Status = "PENDING_APPROVAL"
	StatusExecuting       Status = "EXECUTING"
	StatusDone            Status = "DONE"
	StatusRejected        Status = "REJECTED"
	StatusExpired         Status = "EXPIRED"
	StatusFailed          Status = "FAILED"
)

type Artifact struct {
	Kind string `json:"kind"`
	Tool string `json:"tool"`
	SQL  string `json:"sql,omitempty"`
}

func (a Artifact) Hash() string {
	h := sha256.New()
	for _, f := range []string{a.Kind, a.Tool, a.SQL} {
		fmt.Fprintf(h, "%d:", len(f))
		io.WriteString(h, f)
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

type Request struct {
	ID        string
	SlackUser string
	Question  string
	Status    Status
	Artifact  *Artifact
	ArgsHash  string
	Attempt   int
	CreatedAt time.Time  // non-null
	ExpiresAt *time.Time // nullable
	DecidedAt *time.Time // nullable
}

type Execution struct {
	Duration  time.Duration
	RowCount  int
	Truncated bool
	Err       string
}
