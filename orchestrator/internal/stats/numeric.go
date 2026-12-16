package stats

import (
	"math"
	"slices"
	"strconv"
	"strings"
)

const numericParseThreshold = 0.80

func isIdentifierColumn(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	if lower == "" {
		return false
	}
	switch lower {
	case "id", "code", "zip", "zipcode", "zip_code", "postal_code", "year", "yil", "yıl":
		return true
	}
	return strings.HasSuffix(lower, "_id") ||
		strings.HasPrefix(lower, "id_") ||
		strings.HasSuffix(lower, "_code")
}

func parseNumericCell(raw string) (float64, bool) {
	s := strings.TrimSpace(raw)
	if isNullCell(s) {
		return 0, false
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	return v, true
}

func computeNumericColumns(columns []string, rows [][]string, timeColIdx int) ([]NumericCol, map[int]bool, map[string]int) {
	out := make([]NumericCol, 0)
	isNumeric := make(map[int]bool)
	byName := make(map[string]int)

	for ci, colName := range columns {
		if ci == timeColIdx || isIdentifierColumn(colName) {
			continue
		}
		var (
			nonNull int
			vals    []float64
		)
		for _, row := range rows {
			if ci >= len(row) || isNullCell(row[ci]) {
				continue
			}
			nonNull++
			if v, ok := parseNumericCell(row[ci]); ok {
				vals = append(vals, v)
			}
		}
		if nonNull == 0 || float64(len(vals))/float64(nonNull) < numericParseThreshold {
			continue
		}
		isNumeric[ci] = true
		byName[colName] = ci
		out = append(out, summarizeColumn(colName, len(rows), vals))
	}
	return out, isNumeric, byName
}

func summarizeColumn(name string, totalRows int, vals []float64) NumericCol {
	sorted := slices.Clone(vals)
	slices.Sort(sorted)

	var sum float64
	for _, v := range sorted {
		sum += v
	}
	n := len(sorted)
	mean := sum / float64(n)

	var median float64
	if n%2 == 1 {
		median = sorted[n/2]
	} else {
		median = (sorted[n/2-1] + sorted[n/2]) / 2
	}

	return NumericCol{
		Name:    name,
		Count:   totalRows,
		NonNull: n,
		Sum:     round2(sum),
		Mean:    round2(mean),
		Median:  round2(median),
		Min:     round2(sorted[0]),
		Max:     round2(sorted[n-1]),
	}
}
