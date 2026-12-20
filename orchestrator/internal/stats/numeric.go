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

func computeNumericColumns(columns []string, rows [][]string, timeColIdx, entityIDCol int) ([]NumericCol, map[int]bool, map[string]int) {
	type candidate struct {
		idx         int
		name        string
		vals        []float64
		nonAdditive bool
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
		nonAdd := isNonAdditiveFanOutColumn(rows, entityIDCol, ci)
		if !nonAdd {
			hasAdditive = true
		}
		cands = append(cands, candidate{idx: ci, name: colName, vals: vals, nonAdditive: nonAdd})
	}

	out := make([]NumericCol, 0, len(cands))
	byName := make(map[string]int, len(cands))
	for _, c := range cands {
		// Drop parent-entity fan-out columns when real row-grain additive metrics exist.
		if c.nonAdditive && hasAdditive {
			continue
		}
		byName[c.name] = c.idx
		out = append(out, summarizeColumn(c.name, len(rows), c.vals))
	}
	slices.SortStableFunc(out, func(a, b NumericCol) int {
		return metricPriorityRank(a.Name) - metricPriorityRank(b.Name)
	})
	return out, isNumeric, byName
}

// metricPriorityRank orders numeric columns for primary metric selection:
//  0: additive monetary / total value columns (satir_tutari, tutar, ciro, amount, revenue, ...)
//  1: additive volume / count columns (adet, miktar, count, qty, quantity, ...)
//  2: other numeric columns
//  3: non-summable unit/rate/average columns (birim_fiyat, unit_price, avg, ortalama, rate, oran, pct, yuzde)
func metricPriorityRank(name string) int {
	lower := strings.ToLower(strings.TrimSpace(name))
	if lower == "" {
		return 2
	}
	nonSummableTokens := []string{
		"birim_fiyat", "unit_price", "price", "fiyat",
		"avg", "ortalama", "rate", "oran", "pct", "yuzde", "yüzde", "percent", "ratio", "margin",
	}
	for _, tok := range nonSummableTokens {
		if strings.Contains(lower, tok) {
			return 3
		}
	}
	monetaryTokens := []string{
		"satir_tutari", "tutar", "ciro", "gelir", "satis", "satış",
		"amount", "revenue", "sales", "total", "value", "cost", "maliyet", "profit", "kar", "kâr",
	}
	for _, tok := range monetaryTokens {
		if strings.Contains(lower, tok) {
			return 0
		}
	}
	volumeTokens := []string{
		"adet", "miktar", "sayi", "sayı", "count", "qty", "quantity", "units",
	}
	for _, tok := range volumeTokens {
		if strings.Contains(lower, tok) {
			return 1
		}
	}
	return 2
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
