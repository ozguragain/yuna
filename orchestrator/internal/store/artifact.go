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

const (
	SourceSurfaceSlashQuery = "slash_query"
	SourceSurfaceMention    = "mention"
	DefaultActorRole        = "member"
)

// RewriteContext stores the pre-retrieval query rewrite metadata produced for a
// threaded mention so execution retries can preserve retrieval grounding without
// repeating the rewriter LLM call. It is excluded from Artifact.Hash().
type RewriteContext struct {
	IsFollowup      bool     `json:"is_followup"`
	IsDiagnostic    bool     `json:"is_diagnostic,omitempty"`
	Fallback        bool     `json:"fallback,omitempty"`
	StandaloneQuery string   `json:"standalone_query"`
	Keywords        []string `json:"keywords,omitempty"`
}

type Artifact struct {
	Kind               string          `json:"kind"`
	Tool               string          `json:"tool"`
	SQL                string          `json:"sql,omitempty"`
	Tables             []string        `json:"tables,omitempty"`
	TimeSeriesEligible bool            `json:"time_series_eligible,omitempty"`
	PrimaryMetric      string          `json:"primary_metric,omitempty"`
	NonAdditiveColumns []string        `json:"non_additive_columns,omitempty"`
	Explanation        string          `json:"explanation,omitempty"`
	RewriteContext     *RewriteContext `json:"rewrite_context,omitempty"`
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
	ID             string
	SlackUser      string
	Question       string
	Status         Status
	Artifact       *Artifact
	ArgsHash       string
	Attempt        int
	ChannelID      string
	ThreadTS       string
	SourceSurface  string
	ActorRole      string
	PIIMaskedCount int
	CreatedAt      time.Time  // non-null
	ExpiresAt      *time.Time // nullable
	DecidedAt      *time.Time // nullable
}

type Execution struct {
	Duration  time.Duration
	RowCount  int
	Truncated bool
	Err       string
}
