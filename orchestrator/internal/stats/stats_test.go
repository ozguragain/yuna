package stats

import (
	"math"
	"strings"
	"testing"
)

func TestComputeEmpty(t *testing.T) {
	s := Compute([]string{"name", "total"}, nil, 0, false)
	if s.RowCount != 0 || s.VisibleRows != 0 {
		t.Fatalf("got rows=%d/%d, want 0/0", s.RowCount, s.VisibleRows)
	}
	if s.NumericColumns == nil || s.TopShares == nil || s.TimeSeries == nil {
		t.Fatal("slices must be non-nil empty slices for clean JSON")
	}
	if got := FormatInlineSummary(s); !strings.Contains(got, "bulunamadı") {
		t.Fatalf("FormatInlineSummary(empty) = %q", got)
	}
}

func TestComputeNumericAndIdentifierExclusion(t *testing.T) {
	cols := []string{"order_id", "id", "product_name", "qty", "revenue"}
	rows := [][]string{
		{"101", "1", "Laptop", "10", "50000"},
		{"102", "2", "Mouse", "30", "15000"},
		{"103", "3", "Keyboard", "20", "20000"},
		{"104", "4", "Monitor", "NULL", "15000"},
	}

	s := Compute(cols, rows, 4, false)
	if len(s.NumericColumns) != 2 {
		t.Fatalf("got %d numeric cols (%+v), want 2 (qty, revenue)", len(s.NumericColumns), s.NumericColumns)
	}
	qty := s.NumericColumns[0]
	if qty.Name != "qty" || qty.NonNull != 3 || qty.Sum != 60 || qty.Mean != 20 || qty.Median != 20 || qty.Min != 10 || qty.Max != 30 {
		t.Fatalf("unexpected qty stats: %+v", qty)
	}
	rev := s.NumericColumns[1]
	if rev.Name != "revenue" || rev.NonNull != 4 || rev.Sum != 100000 || rev.Mean != 25000 || rev.Median != 17500 {
		t.Fatalf("unexpected revenue stats: %+v", rev)
	}

	if len(s.TopShares) != 2 {
		t.Fatalf("got %d share groups, want 2", len(s.TopShares))
	}
	revShares := s.TopShares[1]
	if revShares.LabelColumn != "product_name" || revShares.MetricColumn != "revenue" || revShares.Basis != "all_rows" {
		t.Fatalf("unexpected share group header: %+v", revShares)
	}
	if revShares.Items[0].Label != "Laptop" || revShares.Items[0].SharePct != 50 {
		t.Fatalf("unexpected leader: %+v", revShares.Items[0])
	}
	if revShares.Top3SharePct != 85 {
		t.Fatalf("Top3SharePct = %v, want 85", revShares.Top3SharePct)
	}
	if revShares.OtherSharePct != 0 {
		t.Fatalf("OtherSharePct = %v, want 0 (all 4 items shown)", revShares.OtherSharePct)
	}
}

func TestComputeTruncatedShareBasis(t *testing.T) {
	cols := []string{"category", "sales"}
	rows := [][]string{
		{"Elektronik", "600"},
		{"Giyim", "400"},
	}
	s := Compute(cols, rows, 50, true)
	if !s.Truncated {
		t.Fatal("want Truncated=true")
	}
	if len(s.TopShares) != 1 || s.TopShares[0].Basis != "visible_rows" {
		t.Fatalf("want visible_rows basis, got %+v", s.TopShares)
	}
	inline := FormatInlineSummary(s)
	if !strings.Contains(inline, "Görünen ilk 2 satırda") || !strings.Contains(inline, "%60") {
		t.Fatalf("unexpected inline summary: %q", inline)
	}
}

func TestComputeTimeSeriesTrend(t *testing.T) {
	cols := []string{"month", "revenue"}
	rows := [][]string{
		{"2025-03", "150"},
		{"2025-01", "100"},
		{"2025-02", "125"},
		{"2025-04", "200"},
	}
	s := Compute(cols, rows, 4, false)
	if len(s.TimeSeries) != 1 {
		t.Fatalf("got %d time series, want 1", len(s.TimeSeries))
	}
	ts := s.TimeSeries[0]
	if ts.FirstPeriod != "2025-01" || ts.LastPeriod != "2025-04" || ts.PrevPeriod != "2025-03" {
		t.Fatalf("unexpected periods: %+v", ts)
	}
	if ts.OverallDelta != 100 || ts.OverallPctChange == nil || *ts.OverallPctChange != 100 {
		t.Fatalf("unexpected overall change: %+v", ts)
	}
	if ts.LatestDelta != 50 || ts.LatestPctChange == nil || math.Abs(*ts.LatestPctChange-33.33) > 0.01 {
		t.Fatalf("unexpected latest change: %+v", ts)
	}
	if ts.Direction != "up" || ts.SlopePerPeriod <= 0 {
		t.Fatalf("want up trend, got dir=%s slope=%v", ts.Direction, ts.SlopePerPeriod)
	}
	inline := FormatInlineSummary(s)
	if !strings.Contains(inline, "yükselen trend") || !strings.Contains(inline, "2025-01–2025-04") {
		t.Fatalf("unexpected time series inline summary: %q", inline)
	}
}

func TestComputeTimeSeriesFlatAndDown(t *testing.T) {
	flat := Compute([]string{"day", "orders"}, [][]string{
		{"2025-06-01", "100"},
		{"2025-06-02", "100.2"},
		{"2025-06-03", "99.9"},
	}, 3, false)
	if len(flat.TimeSeries) != 1 || flat.TimeSeries[0].Direction != "flat" {
		t.Fatalf("want flat trend, got %+v", flat.TimeSeries)
	}

	down := Compute([]string{"quarter", "margin"}, [][]string{
		{"2025-Q1", "500"},
		{"2025-Q2", "400"},
		{"2025-Q3", "300"},
	}, 3, false)
	if len(down.TimeSeries) != 1 || down.TimeSeries[0].Direction != "down" {
		t.Fatalf("want down trend, got %+v", down.TimeSeries)
	}
}

func TestFormatSingleRowKPIAndTRNumber(t *testing.T) {
	if got := FormatTRNumber(1234567.89); got != "1.234.567,89" {
		t.Fatalf("FormatTRNumber = %q, want 1.234.567,89", got)
	}
	if got := FormatTRNumber(42000); got != "42.000" {
		t.Fatalf("FormatTRNumber = %q, want 42.000", got)
	}
	if got := FormatTRNumber(-15.50); got != "-15,5" {
		t.Fatalf("FormatTRNumber = %q, want -15,5", got)
	}

	kpi := Compute([]string{"total_orders", "total_revenue"}, [][]string{{"842", "1245600"}}, 1, false)
	got := FormatInlineSummary(kpi)
	if !strings.Contains(got, "842") || !strings.Contains(got, "1.245.600") {
		t.Fatalf("unexpected single-row KPI summary: %q", got)
	}
}
