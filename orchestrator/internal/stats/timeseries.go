package stats

import (
	"cmp"
	"math"
	"regexp"
	"slices"
	"strings"
)

var (
	reISODate    = regexp.MustCompile(`^(\d{4}-\d{2}-\d{2})(?:[T\s].*)?$`)
	reYearMonth  = regexp.MustCompile(`^(\d{4}-\d{2})$`)
	reYearQuart  = regexp.MustCompile(`^(\d{4})-?[Qq]([1-4])$`)
	reFourDigitY = regexp.MustCompile(`^(19\d{2}|20\d{2})$`)
)

// canonicalPeriod normalizes supported date/period strings into a lexicographically
// sortable canonical key.
func canonicalPeriod(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if isNullCell(s) {
		return "", false
	}
	if m := reISODate.FindStringSubmatch(s); m != nil {
		return m[1], true
	}
	if m := reYearMonth.FindStringSubmatch(s); m != nil {
		return m[1], true
	}
	if m := reYearQuart.FindStringSubmatch(s); m != nil {
		return m[1] + "-Q" + m[2], true
	}
	if m := reFourDigitY.FindStringSubmatch(s); m != nil {
		return m[1], true
	}
	return "", false
}

func detectTimeColumn(columns []string, rows [][]string) int {
	for ci := range columns {
		var (
			nonNull int
			matched int
			uniq    = make(map[string]struct{})
		)
		for _, row := range rows {
			if ci >= len(row) || isNullCell(row[ci]) {
				continue
			}
			nonNull++
			if key, ok := canonicalPeriod(row[ci]); ok {
				matched++
				uniq[key] = struct{}{}
			}
		}
		if nonNull >= 2 && len(uniq) >= 2 && float64(matched)/float64(nonNull) >= numericParseThreshold {
			return ci
		}
	}
	return -1
}

func isStrictlyMonotonic(periods []string) bool {
	if len(periods) < 2 {
		return false
	}
	asc, desc := true, true
	for i := 1; i < len(periods); i++ {
		if periods[i] <= periods[i-1] {
			asc = false
		}
		if periods[i] >= periods[i-1] {
			desc = false
		}
	}
	return asc || desc
}

func computeTimeSeries(
	columns []string,
	rows [][]string,
	timeColIdx int,
	numCols []NumericCol,
	colByName map[string]int,
) []TimeSeries {
	// Runtime guards (in addition to AST time_series_eligible):
	// 1. At least 3 rows.
	// 2. Every row has a valid, distinct canonical time key (distinct_dates == row_count).
	// 3. Time keys are strictly monotonic (ascending or descending).
	if len(rows) < 3 {
		return []TimeSeries{}
	}
	periods := make([]string, 0, len(rows))
	seen := make(map[string]struct{}, len(rows))
	for _, row := range rows {
		if timeColIdx >= len(row) {
			return []TimeSeries{}
		}
		period, ok := canonicalPeriod(row[timeColIdx])
		if !ok {
			return []TimeSeries{}
		}
		if _, dup := seen[period]; dup {
			return []TimeSeries{}
		}
		seen[period] = struct{}{}
		periods = append(periods, period)
	}
	if len(seen) != len(rows) || !isStrictlyMonotonic(periods) {
		return []TimeSeries{}
	}

	out := make([]TimeSeries, 0, len(numCols))
	for _, nc := range numCols {
		mi, ok := colByName[nc.Name]
		if !ok {
			continue
		}
		type pt struct {
			period string
			val    float64
		}
		pts := make([]pt, 0, len(rows))
		for i, row := range rows {
			if mi >= len(row) {
				continue
			}
			val, ok := parseNumericCell(row[mi])
			if !ok {
				continue
			}
			pts = append(pts, pt{period: periods[i], val: val})
		}
		if len(pts) < 3 {
			continue
		}
		slices.SortFunc(pts, func(a, b pt) int {
			return cmp.Compare(a.period, b.period)
		})

		first := pts[0]
		last := pts[len(pts)-1]
		prev := pts[len(pts)-2]

		overallDelta := round2(last.val - first.val)
		latestDelta := round2(last.val - prev.val)

		var overallPct, latestPct *float64
		if first.val != 0 {
			p := round2(((last.val - first.val) / math.Abs(first.val)) * 100)
			overallPct = &p
		}
		if prev.val != 0 {
			p := round2(((last.val - prev.val) / math.Abs(prev.val)) * 100)
			latestPct = &p
		}

		vals := make([]float64, len(pts))
		for i, p := range pts {
			vals[i] = p.val
		}
		slope, dir := linearTrend(vals)

		out = append(out, TimeSeries{
			TimeColumn:       columns[timeColIdx],
			MetricColumn:     nc.Name,
			PeriodCount:      len(pts),
			FirstPeriod:      first.period,
			FirstValue:       round2(first.val),
			PrevPeriod:       prev.period,
			PrevValue:        round2(prev.val),
			LastPeriod:       last.period,
			LastValue:        round2(last.val),
			OverallDelta:     overallDelta,
			OverallPctChange: overallPct,
			LatestDelta:      latestDelta,
			LatestPctChange:  latestPct,
			SlopePerPeriod:   round4(slope),
			Direction:        dir,
		})
	}
	return out
}

func linearTrend(vals []float64) (slope float64, direction string) {
	n := float64(len(vals))
	if n < 2 {
		return 0, "flat"
	}
	var sumX, sumY, sumXY, sumXX float64
	for i, y := range vals {
		x := float64(i)
		sumX += x
		sumY += y
		sumXY += x * y
		sumXX += x * x
	}
	denom := n*sumXX - sumX*sumX
	if denom == 0 {
		return 0, "flat"
	}
	slope = (n*sumXY - sumX*sumY) / denom
	meanY := sumY / n
	scale := math.Max(math.Abs(meanY), 1e-9)
	if math.Abs(slope)/scale < 0.01 {
		return slope, "flat"
	}
	if slope > 0 {
		return slope, "up"
	}
	return slope, "down"
}
