// Package stats computes deterministic summary statistics, pre-computed Top-N
// percentage shares, time-series deltas/trends, and 1-2 sentence Turkish inline
// summaries from query result tables without external dependencies.
package stats

import (
	"math"
	"strings"
)

// Summary holds all deterministic statistics computed for a query result.
type Summary struct {
	RowCount       int          `json:"row_count"`
	VisibleRows    int          `json:"visible_rows"`
	Truncated      bool         `json:"truncated"`
	NumericColumns []NumericCol `json:"numeric_columns"`
	TopShares      []ShareGroup `json:"top_shares"`
	TimeSeries     []TimeSeries `json:"time_series"`
}

// NumericCol holds descriptive statistics for a single numeric metric column.
type NumericCol struct {
	Name        string  `json:"name"`
	Count       int     `json:"count"`
	NonNull     int     `json:"non_null"`
	Sum         float64 `json:"sum"`
	Mean        float64 `json:"mean"`
	Median      float64 `json:"median"`
	Min         float64 `json:"min"`
	Max         float64 `json:"max"`
	NonAdditive bool    `json:"-"`
	MaxLabel    string  `json:"-"`
}

// ShareGroup holds pre-computed Top-N percentage shares for a label+metric pair.
type ShareGroup struct {
	LabelColumn   string      `json:"label_column"`
	MetricColumn  string      `json:"metric_column"`
	Basis         string      `json:"basis"` // "all_rows" or "visible_rows"
	Total         float64     `json:"total"`
	Top3SharePct  float64     `json:"top3_share_pct"`
	OtherSharePct float64     `json:"other_share_pct"`
	Items         []ShareItem `json:"items"`
}

// ShareItem is a single ranked item inside a ShareGroup.
type ShareItem struct {
	Rank     int     `json:"rank"`
	Label    string  `json:"label"`
	Value    float64 `json:"value"`
	SharePct float64 `json:"share_pct"`
}

// TimeSeries holds chronological period deltas and linear trend for a metric.
type TimeSeries struct {
	TimeColumn       string   `json:"time_column"`
	MetricColumn     string   `json:"metric_column"`
	PeriodCount      int      `json:"period_count"`
	FirstPeriod      string   `json:"first_period"`
	FirstValue       float64  `json:"first_value"`
	PrevPeriod       string   `json:"prev_period,omitempty"`
	PrevValue        float64  `json:"prev_value,omitempty"`
	LastPeriod       string   `json:"last_period"`
	LastValue        float64  `json:"last_value"`
	OverallDelta     float64  `json:"overall_delta"`
	OverallPctChange *float64 `json:"overall_pct_change,omitempty"`
	LatestDelta      float64  `json:"latest_delta"`
	LatestPctChange  *float64 `json:"latest_pct_change,omitempty"`
	SlopePerPeriod   float64  `json:"slope_per_period"`
	Direction        string   `json:"direction"` // "up", "down", "flat"
}

// MetricHints carries language-agnostic AST metadata extracted by sql_guard.py.
type MetricHints struct {
	PrimaryMetric      string
	NonAdditiveColumns []string
}

// Compute calculates deterministic statistics over visible rows.
// totalRowCount is the database-reported row count (which may exceed len(rows)
// when truncated or capped). timeSeriesEligible must be true (from AST
// validation) before any time-series trend is computed.
func Compute(columns []string, rows [][]string, totalRowCount int, truncated bool, timeSeriesEligible bool) Summary {
	return ComputeWithHints(columns, rows, totalRowCount, truncated, timeSeriesEligible, MetricHints{})
}

// ComputeWithHints calculates deterministic statistics using optional AST metric hints.
func ComputeWithHints(columns []string, rows [][]string, totalRowCount int, truncated bool, timeSeriesEligible bool, hints MetricHints) Summary {
	if totalRowCount < len(rows) {
		totalRowCount = len(rows)
	}
	s := Summary{
		RowCount:       totalRowCount,
		VisibleRows:    len(rows),
		Truncated:      truncated || totalRowCount > len(rows),
		NumericColumns: []NumericCol{},
		TopShares:      []ShareGroup{},
		TimeSeries:     []TimeSeries{},
	}
	if len(columns) == 0 || len(rows) == 0 {
		return s
	}

	timeColIdx := detectTimeColumn(columns, rows)
	entityIDCol := detectRepeatingEntityIDColumn(columns, rows)
	numCols, numIdx, numByName := computeNumericColumns(columns, rows, timeColIdx, entityIDCol, hints)
	s.NumericColumns = numCols

	if len(numCols) == 0 {
		return s
	}

	if timeSeriesEligible && timeColIdx >= 0 {
		s.TimeSeries = computeTimeSeries(columns, rows, timeColIdx, numCols, numByName)
	}

	labelColIdx := detectLabelColumn(columns, rows, timeColIdx, numIdx, entityIDCol)
	if labelColIdx >= 0 {
		for i := range s.NumericColumns {
			if s.NumericColumns[i].NonAdditive {
				if ci, ok := numByName[s.NumericColumns[i].Name]; ok {
					s.NumericColumns[i].MaxLabel = findMaxRowLabel(rows, labelColIdx, ci)
				}
			}
		}
		additiveCols := make([]NumericCol, 0, len(s.NumericColumns))
		for _, nc := range s.NumericColumns {
			if !nc.NonAdditive {
				additiveCols = append(additiveCols, nc)
			}
		}
		if len(additiveCols) > 0 {
			basis := "all_rows"
			if s.Truncated {
				basis = "visible_rows"
			}
			s.TopShares = computeTopShares(columns, rows, labelColIdx, additiveCols, numByName, basis)
		}
	}

	return s
}

func findMaxRowLabel(rows [][]string, labelColIdx, numColIdx int) string {
	bestVal := math.Inf(-1)
	bestLabel := ""
	for _, row := range rows {
		if labelColIdx >= len(row) || numColIdx >= len(row) {
			continue
		}
		v, ok := parseNumericCell(row[numColIdx])
		if !ok {
			continue
		}
		if v > bestVal {
			bestVal = v
			lbl := strings.TrimSpace(row[labelColIdx])
			if !isNullCell(lbl) {
				bestLabel = lbl
			}
		}
	}
	return bestLabel
}

func isNullCell(raw string) bool {
	v := strings.TrimSpace(raw)
	if v == "" || v == "-" {
		return true
	}
	upper := strings.ToUpper(v)
	return upper == "NULL" || upper == "N/A" || upper == "NA" || upper == "NAN"
}

func round2(v float64) float64 { return roundFactor(v, 100) }
func round4(v float64) float64 { return roundFactor(v, 10000) }

func roundFactor(v, factor float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	r := math.Round(v*factor) / factor
	if r == 0 {
		return 0
	}
	return r
}
