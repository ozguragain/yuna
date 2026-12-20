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

// detectRepeatingEntityIDColumn returns the index of the first identifier
// column (id / *_id / *_code) that has >= 2 distinct values and repeats across
// rows (1-to-N fan-out grain), or -1 if every entity ID is unique (1:1 table).
func detectRepeatingEntityIDColumn(columns []string, rows [][]string) int {
	if len(rows) < 2 {
		return -1
	}
	for ci, name := range columns {
		if !isIdentifierColumn(name) {
			continue
		}
		counts := make(map[string]int)
		nonNull := 0
		hasRepeat := false
		for _, row := range rows {
			if ci >= len(row) || isNullCell(row[ci]) {
				continue
			}
			key := strings.TrimSpace(row[ci])
			nonNull++
			counts[key]++
			if counts[key] >= 2 {
				hasRepeat = true
			}
		}
		if nonNull >= 2 && len(counts) >= 2 && hasRepeat {
			return ci
		}
	}
	return -1
}

// isNonAdditiveFanOutColumn returns true when a numeric column is constant
// within every repeating entity-ID group (zero intra-group variance) while
// varying across different entity IDs — indicating a parent-entity total
// repeated across 1-to-N child rows (e.g. orders.total_amount on order_items).
func isNonAdditiveFanOutColumn(rows [][]string, entityIDCol, numCol int) bool {
	if entityIDCol < 0 {
		return false
	}
	type grp struct {
		val   float64
		count int
	}
	groups := make(map[string]grp)
	hasRepeatingGroup := false
	for _, row := range rows {
		if entityIDCol >= len(row) || numCol >= len(row) {
			continue
		}
		if isNullCell(row[entityIDCol]) {
			continue
		}
		v, ok := parseNumericCell(row[numCol])
		if !ok {
			continue
		}
		id := strings.TrimSpace(row[entityIDCol])
		g, exists := groups[id]
		if !exists {
			groups[id] = grp{val: v, count: 1}
			continue
		}
		if math.Abs(g.val-v) > 1e-9 {
			// Varies within the same entity ID -> true row-grain metric.
			return false
		}
		g.count++
		groups[id] = g
		hasRepeatingGroup = true
	}
	if !hasRepeatingGroup || len(groups) < 2 {
		return false
	}
	// Require inter-group variation so a uniform constant column isn't misclassified.
	var first float64
	firstSet := false
	for _, g := range groups {
		if !firstSet {
			first = g.val
			firstSet = true
		} else if math.Abs(g.val-first) > 1e-9 {
			return true
		}
	}
	return false
}

func computeNumericColumns(columns []string, rows [][]string, timeColIdx, entityIDCol int, hints MetricHints) ([]NumericCol, map[int]bool, map[string]int) {
	type candidate struct {
		idx            int
		name           string
		vals           []float64
		astNonAdditive bool
		fanOut         bool
	}
	astNonAddSet := make(map[string]bool, len(hints.NonAdditiveColumns))
	for _, col := range hints.NonAdditiveColumns {
		if k := strings.ToLower(strings.TrimSpace(col)); k != "" {
			astNonAddSet[k] = true
		}
	}

	cands := make([]candidate, 0)
	isNumeric := make(map[int]bool)
	hasAdditive := false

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
		astNonAdd := astNonAddSet[strings.ToLower(strings.TrimSpace(colName))]
		fanOut := isNonAdditiveFanOutColumn(rows, entityIDCol, ci)
		if !astNonAdd && !fanOut {
			hasAdditive = true
		}
		cands = append(cands, candidate{
			idx:            ci,
			name:           colName,
			vals:           vals,
			astNonAdditive: astNonAdd,
			fanOut:         fanOut,
		})
	}

	out := make([]NumericCol, 0, len(cands))
	byName := make(map[string]int, len(cands))
	for _, c := range cands {
		// Drop AST-flagged non-additive (AVG, Div, COUNT(DISTINCT)) and parent
		// fan-out columns when real additive metrics exist. When no additive
		// metric exists at all, keep the column marked NonAdditive so callers
		// render leader + min/max range without computing a bogus SUM or % share.
		if (c.astNonAdditive || c.fanOut) && hasAdditive {
			continue
		}
		byName[c.name] = c.idx
		nc := summarizeColumn(c.name, len(rows), c.vals)
		nc.NonAdditive = c.astNonAdditive || c.fanOut
		out = append(out, nc)
	}

	if len(out) > 1 {
		primaryIdx := -1
		if pm := strings.ToLower(strings.TrimSpace(hints.PrimaryMetric)); pm != "" {
			for i, nc := range out {
				if strings.ToLower(strings.TrimSpace(nc.Name)) == pm {
					primaryIdx = i
					break
				}
			}
		}
		if primaryIdx < 0 {
			primaryIdx = detectProductPrimaryMetric(rows, out, byName)
		}
		if primaryIdx > 0 {
			chosen := out[primaryIdx]
			copy(out[1:primaryIdx+1], out[0:primaryIdx])
			out[0] = chosen
		}
	}

	return out, isNumeric, byName
}

// detectProductPrimaryMetric finds a column C where C ≈ A * B (+/-1%) across
// at least 80% of non-zero rows, with at least one row having |A| != 1 and
// |B| != 1 to avoid the 1 * x = x symmetry trap. Language- and schema-agnostic.
func detectProductPrimaryMetric(rows [][]string, cols []NumericCol, byName map[string]int) int {
	if len(cols) < 3 || len(rows) == 0 {
		return -1
	}
	colIdxs := make([]int, len(cols))
	for i, nc := range cols {
		colIdxs[i] = byName[nc.Name]
	}

	for ci := range cols {
		idxC := colIdxs[ci]
		for ai := 0; ai < len(cols); ai++ {
			if ai == ci {
				continue
			}
			idxA := colIdxs[ai]
			for bi := ai + 1; bi < len(cols); bi++ {
				if bi == ci {
					continue
				}
				idxB := colIdxs[bi]
				nonZeroRows := 0
				matchedRows := 0
				hasNonUnitFactors := false

				for _, row := range rows {
					if idxA >= len(row) || idxB >= len(row) || idxC >= len(row) {
						continue
					}
					a, okA := parseNumericCell(row[idxA])
					b, okB := parseNumericCell(row[idxB])
					c, okC := parseNumericCell(row[idxC])
					if !okA || !okB || !okC {
						continue
					}
					if a == 0 && b == 0 && c == 0 {
						continue
					}
					nonZeroRows++
					prod := a * b
					scale := math.Max(math.Abs(c), math.Abs(prod))
					if scale == 0 || math.Abs(c-prod) <= math.Max(0.01, 0.01*scale) {
						matchedRows++
						if math.Abs(math.Abs(a)-1) > 1e-9 && math.Abs(math.Abs(b)-1) > 1e-9 {
							hasNonUnitFactors = true
						}
					}
				}
				if nonZeroRows > 0 && hasNonUnitFactors && float64(matchedRows)/float64(nonZeroRows) >= numericParseThreshold {
					return ci
				}
			}
		}
	}
	return -1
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
