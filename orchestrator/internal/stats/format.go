package stats

import (
	"fmt"
	"math"
	"strings"
)

// FormatTRNumber formats a float64 using Turkish thousand ('.') and decimal (',')
// separators, trimming trailing zeros after the decimal point.
func FormatTRNumber(v float64) string {
	v = round2(v)
	neg := v < 0
	if neg {
		v = -v
	}

	// Format with 2 decimals, then strip trailing zeros.
	raw := fmt.Sprintf("%.2f", v)
	intPart, fracPart, _ := strings.Cut(raw, ".")
	fracPart = strings.TrimRight(fracPart, "0")

	var b strings.Builder
	if neg {
		b.WriteByte('-')
	}
	rem := len(intPart) % 3
	for i := 0; i < len(intPart); i++ {
		if i > 0 && (i-rem)%3 == 0 {
			b.WriteByte('.')
		}
		b.WriteByte(intPart[i])
	}
	if fracPart != "" {
		b.WriteByte(',')
		b.WriteString(fracPart)
	}
	return b.String()
}

// FormatInlineSummary renders a crisp 1-2 sentence active Turkish insight
// directly from deterministic Go statistics (zero LLM egress).
func FormatInlineSummary(s Summary) string {
	if s.RowCount == 0 || s.VisibleRows == 0 {
		return "Bu kriterlere uyan kayıt bulunamadı."
	}

	// 1. Time series takes precedence when chronological periods exist.
	if len(s.TimeSeries) > 0 {
		ts := s.TimeSeries[0]
		trendLabel := "yatay seyir"
		switch ts.Direction {
		case "up":
			trendLabel = "yükselen trend"
		case "down":
			trendLabel = "düşen trend"
		}
		changeText := formatSignedDelta(ts.OverallDelta, ts.OverallPctChange)
		sentence1 := fmt.Sprintf(
			"`%s` metriği %s–%s arasında %s değişti (%s).",
			ts.MetricColumn, ts.FirstPeriod, ts.LastPeriod, changeText, trendLabel,
		)
		if ts.PeriodCount >= 3 {
			latestText := formatSignedDelta(ts.LatestDelta, ts.LatestPctChange)
			return fmt.Sprintf(
				"%s Son dönemde (%s → %s) %s ile %s seviyesine ulaştı.",
				sentence1, ts.PrevPeriod, ts.LastPeriod, latestText, FormatTRNumber(ts.LastValue),
			)
		}
		return sentence1
	}

	// 2. Single-row KPI summary.
	if s.RowCount == 1 && len(s.NumericColumns) > 0 {
		parts := make([]string, 0, min(3, len(s.NumericColumns)))
		for i := 0; i < len(s.NumericColumns) && i < 3; i++ {
			nc := s.NumericColumns[i]
			parts = append(parts, fmt.Sprintf("`%s` %s", nc.Name, FormatTRNumber(nc.Sum)))
		}
		return fmt.Sprintf("Sonuçta %s olarak gerçekleşti.", strings.Join(parts, ", "))
	}

	// 3. Categorical Top-N share summary.
	if len(s.TopShares) > 0 && len(s.TopShares[0].Items) > 0 {
		g := s.TopShares[0]
		leader := g.Items[0]
		scopePrefix := fmt.Sprintf("%d kayıtta", s.RowCount)
		if g.Basis == "visible_rows" {
			scopePrefix = fmt.Sprintf("Görünen ilk %d satırda", s.VisibleRows)
		}
		sentence1 := fmt.Sprintf(
			"%s `%s` toplamı %s; *%s* %%%s payla (%s) lider.",
			scopePrefix,
			g.MetricColumn,
			FormatTRNumber(g.Total),
			leader.Label,
			FormatTRNumber(leader.SharePct),
			FormatTRNumber(leader.Value),
		)
		if len(g.Items) >= 3 && g.Top3SharePct < 100 {
			return fmt.Sprintf(
				"%s İlk 3 öğe toplamda %%%s paya sahip.",
				sentence1, FormatTRNumber(g.Top3SharePct),
			)
		}
		return sentence1
	}

	// 4. Generic numeric summary fallback.
	if len(s.NumericColumns) > 0 {
		nc := s.NumericColumns[0]
		if nc.NonAdditive {
			if nc.MaxLabel != "" {
				return fmt.Sprintf(
					"%d kayıtta `%s` %s–%s aralığında; *%s* (%s) lider.",
					s.RowCount,
					nc.Name,
					FormatTRNumber(nc.Min),
					FormatTRNumber(nc.Max),
					nc.MaxLabel,
					FormatTRNumber(nc.Max),
				)
			}
			return fmt.Sprintf(
				"%d kayıtta `%s` %s–%s aralığında (en yüksek %s).",
				s.RowCount,
				nc.Name,
				FormatTRNumber(nc.Min),
				FormatTRNumber(nc.Max),
				FormatTRNumber(nc.Max),
			)
		}
		return fmt.Sprintf(
			"%d satırda `%s` toplamı %s (ortalama %s, medyan %s).",
			s.RowCount,
			nc.Name,
			FormatTRNumber(nc.Sum),
			FormatTRNumber(nc.Mean),
			FormatTRNumber(nc.Median),
		)
	}

	return fmt.Sprintf("Sorgu toplam %d satır döndürdü.", s.RowCount)
}

func formatSignedDelta(delta float64, pct *float64) string {
	sign := "+"
	if delta < 0 {
		sign = "-"
	}
	absDelta := FormatTRNumber(math.Abs(delta))
	if pct == nil {
		return sign + absDelta
	}
	pctSign := "+"
	if *pct < 0 {
		pctSign = "-"
	}
	return fmt.Sprintf("%s%s (%s%%%s)", sign, absDelta, pctSign, FormatTRNumber(math.Abs(*pct)))
}
