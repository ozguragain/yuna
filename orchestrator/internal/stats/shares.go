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

func isExplanatoryDimensionName(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	for _, token := range []string{
		"kategori", "category",
		"urun", "ürün", "product",
		"kanal", "channel", "platform",
		"sehir", "şehir", "city",
		"bolge", "bölge", "region",
		"segment", "marka", "brand",
		"departman", "department",
	} {
		if strings.Contains(lower, token) {
			return true
		}
	}
	return false
}

// isOneToOneWithEntityID returns true when each entity ID maps to exactly one
// label value and each label value maps to exactly one entity ID (e.g.
// siparis_id <-> musteri_adi on a Top-5 orders fan-out table).
func isOneToOneWithEntityID(rows [][]string, entityIDCol, labelCol int) bool {
	if entityIDCol < 0 {
		return false
	}
	idToLabel := make(map[string]string)
	labelToID := make(map[string]string)
	for _, row := range rows {
		if entityIDCol >= len(row) || labelCol >= len(row) {
			continue
		}
		if isNullCell(row[entityIDCol]) || isNullCell(row[labelCol]) {
			continue
		}
		id := strings.TrimSpace(row[entityIDCol])
		lbl := strings.TrimSpace(row[labelCol])
		if prev, ok := idToLabel[id]; ok && prev != lbl {
			return false
		}
		if prev, ok := labelToID[lbl]; ok && prev != id {
			return false
		}
		idToLabel[id] = lbl
		labelToID[lbl] = id
	}
	return len(idToLabel) >= 2 && len(idToLabel) == len(labelToID)
}

func detectLabelColumn(columns []string, rows [][]string, timeColIdx int, numericIdx map[int]bool, entityIDCol int) int {
	if entityIDCol < 0 {
		for ci, name := range columns {
			if ci == timeColIdx || numericIdx[ci] || isIdentifierColumn(name) {
				continue
			}
			for _, row := range rows {
				if ci < len(row) && !isNullCell(row[ci]) {
					return ci
				}
			}
		}
		return -1
	}

	// Fan-out table (repeating entity ID): prefer lower-cardinality explanatory
	// dimensions (kategori_adi, kanal, urun_adi, sehir...) over columns that map
	// 1:1 with the repeating entity ID (e.g. musteri_adi).
	type labelCand struct {
		idx         int
		oneToOne    bool
		explanatory bool
		distinct    int
	}
	var cands []labelCand
	for ci, name := range columns {
		if ci == timeColIdx || numericIdx[ci] || isIdentifierColumn(name) {
			continue
		}
		uniq := make(map[string]struct{})
		for _, row := range rows {
			if ci < len(row) && !isNullCell(row[ci]) {
				uniq[strings.TrimSpace(row[ci])] = struct{}{}
			}
		}
		if len(uniq) == 0 {
			continue
		}
		cands = append(cands, labelCand{
			idx:         ci,
			oneToOne:    isOneToOneWithEntityID(rows, entityIDCol, ci),
			explanatory: isExplanatoryDimensionName(name),
			distinct:    len(uniq),
		})
	}
	if len(cands) == 0 {
		return -1
	}
	slices.SortFunc(cands, func(a, b labelCand) int {
		// 1. Prefer columns with >= 2 distinct values (non-constant).
		aMulti := a.distinct >= 2
		bMulti := b.distinct >= 2
		if aMulti != bMulti {
			if aMulti {
				return -1
			}
			return 1
		}
		// 2. Demote columns that are 1:1 with the repeating entity ID.
		if a.oneToOne != b.oneToOne {
			if !a.oneToOne {
				return -1
			}
			return 1
		}
		// 3. Prefer explicit explanatory dimension names (kategori, urun, kanal, sehir...).
		if a.explanatory != b.explanatory {
			if a.explanatory {
				return -1
			}
			return 1
		}
		// 4. Prefer lower cardinality (cleaner summary breakdown), then column order.
		if c := cmp.Compare(a.distinct, b.distinct); c != 0 {
			return c
		}
		return cmp.Compare(a.idx, b.idx)
	})
	return cands[0].idx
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
