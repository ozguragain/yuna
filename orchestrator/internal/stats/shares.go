package stats

import (
	"cmp"
	"slices"
	"strings"
)

const (
	defaultTopShareLimit = 5
	maxTopShareLimit     = 10
)

func detectLabelColumn(columns []string, rows [][]string, timeColIdx int, numericIdx map[int]bool) int {
	for ci, name := range columns {
		if ci == timeColIdx || numericIdx[ci] || isIdentifierColumn(name) {
			continue
		}
		// Require at least one non-null value in the candidate label column.
		for _, row := range rows {
			if ci < len(row) && !isNullCell(row[ci]) {
				return ci
			}
		}
	}
	return -1
}

func computeTopShares(
	columns []string,
	rows [][]string,
	labelColIdx int,
	numCols []NumericCol,
	colByName map[string]int,
	basis string,
) []ShareGroup {
	groups := make([]ShareGroup, 0, len(numCols))
	for _, nc := range numCols {
		if nc.Min < 0 || nc.Sum <= 0 {
			continue
		}
		mi, ok := colByName[nc.Name]
		if !ok {
			continue
		}
		agg := make(map[string]float64)
		var total float64
		for _, row := range rows {
			if mi >= len(row) {
				continue
			}
			v, ok := parseNumericCell(row[mi])
			if !ok || v < 0 {
				continue
			}
			label := "(boş)"
			if labelColIdx < len(row) && !isNullCell(row[labelColIdx]) {
				label = strings.TrimSpace(row[labelColIdx])
			}
			agg[label] += v
			total += v
		}
		if total <= 0 || len(agg) == 0 {
			continue
		}

		type kv struct {
			label string
			val   float64
		}
		ranked := make([]kv, 0, len(agg))
		for k, v := range agg {
			ranked = append(ranked, kv{label: k, val: v})
		}
		slices.SortFunc(ranked, func(a, b kv) int {
			if c := cmp.Compare(b.val, a.val); c != 0 {
				return c
			}
			return cmp.Compare(a.label, b.label)
		})

		limit := defaultTopShareLimit
		if len(ranked) <= maxTopShareLimit {
			limit = len(ranked)
		}

		items := make([]ShareItem, 0, limit)
		var shownPctSum float64
		var top3Sum float64
		for i := 0; i < limit; i++ {
			pct := round2((ranked[i].val / total) * 100)
			items = append(items, ShareItem{
				Rank:     i + 1,
				Label:    ranked[i].label,
				Value:    round2(ranked[i].val),
				SharePct: pct,
			})
			shownPctSum += pct
			if i < 3 {
				top3Sum += ranked[i].val
			}
		}

		top3Pct := round2((top3Sum / total) * 100)
		otherPct := round2(100 - shownPctSum)
		if otherPct < 0 || limit == len(ranked) {
			otherPct = 0
		}

		groups = append(groups, ShareGroup{
			LabelColumn:   columns[labelColIdx],
			MetricColumn:  nc.Name,
			Basis:         basis,
			Total:         round2(total),
			Top3SharePct:  top3Pct,
			OtherSharePct: otherPct,
			Items:         items,
		})
	}
	return groups
}
