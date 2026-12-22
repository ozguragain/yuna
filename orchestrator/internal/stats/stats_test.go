package stats

import (
	"math"
	"strings"
	"testing"
)

func TestComputeEmpty(t *testing.T) {
	s := Compute([]string{"name", "total"}, nil, 0, false, false)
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

	s := Compute(cols, rows, 4, false, false)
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
	s := Compute(cols, rows, 50, true, false)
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
	rowsAsc := [][]string{
		{"2025-01", "100"},
		{"2025-02", "125"},
		{"2025-03", "150"},
		{"2025-04", "200"},
	}
	s := Compute(cols, rowsAsc, 4, false, true)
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

	// Strictly descending monotonic rows are also accepted and normalized chronologically.
	rowsDesc := [][]string{
		{"2025-04", "200"},
		{"2025-03", "150"},
		{"2025-02", "125"},
		{"2025-01", "100"},
	}
	sDesc := Compute(cols, rowsDesc, 4, false, true)
	if len(sDesc.TimeSeries) != 1 || sDesc.TimeSeries[0].Direction != "up" {
		t.Fatalf("want up trend for strictly descending time series, got %+v", sDesc.TimeSeries)
	}
}

func TestComputeTimeSeriesGuards(t *testing.T) {
	cols := []string{"month", "revenue"}
	clean := [][]string{
		{"2025-01", "100"},
		{"2025-02", "125"},
		{"2025-03", "150"},
	}
	// 1. AST flag false -> no time series even with clean monotonic dates.
	if s := Compute(cols, clean, 3, false, false); len(s.TimeSeries) != 0 {
		t.Fatalf("want 0 time series when timeSeriesEligible=false, got %+v", s.TimeSeries)
	}
	// 2. Fewer than 3 rows -> no time series.
	if s := Compute(cols, clean[:2], 2, false, true); len(s.TimeSeries) != 0 {
		t.Fatalf("want 0 time series for <3 rows, got %+v", s.TimeSeries)
	}
	// 3. Duplicate dates (distinct_dates != row_count) -> no time series.
	dup := [][]string{
		{"2025-01", "100"},
		{"2025-01", "120"},
		{"2025-02", "150"},
	}
	if s := Compute(cols, dup, 3, false, true); len(s.TimeSeries) != 0 {
		t.Fatalf("want 0 time series for duplicate dates, got %+v", s.TimeSeries)
	}
	// 4. Non-monotonic dates (e.g. Top-5 orders sorted by amount) -> no time series.
	topN := [][]string{
		{"7", "30", "23596.95", "2025-01-06T00:00:00Z"},
		{"1", "13", "22242.90", "2025-01-01T00:00:00Z"},
		{"6", "29", "21249.15", "2025-01-05T00:00:00Z"},
		{"4", "20", "16597.20", "2025-01-03T00:00:00Z"},
		{"12", "11", "16493.40", "2025-01-24T00:00:00Z"},
	}
	if s := Compute([]string{"siparis_id", "musteri_id", "toplam_tutar", "siparis_tarihi"}, topN, 5, false, true); len(s.TimeSeries) != 0 {
		t.Fatalf("want 0 time series for non-monotonic Top-N dates, got %+v", s.TimeSeries)
	}
}

func TestComputeTimeSeriesFlatAndDown(t *testing.T) {
	flat := Compute([]string{"day", "orders"}, [][]string{
		{"2025-06-01", "100"},
		{"2025-06-02", "100.2"},
		{"2025-06-03", "99.9"},
	}, 3, false, true)
	if len(flat.TimeSeries) != 1 || flat.TimeSeries[0].Direction != "flat" {
		t.Fatalf("want flat trend, got %+v", flat.TimeSeries)
	}

	down := Compute([]string{"quarter", "margin"}, [][]string{
		{"2025-Q1", "500"},
		{"2025-Q2", "400"},
		{"2025-Q3", "300"},
	}, 3, false, true)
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

	kpi := Compute([]string{"total_orders", "total_revenue"}, [][]string{{"842", "1245600"}}, 1, false, false)
	got := FormatInlineSummary(kpi)
	if !strings.Contains(got, "842") || !strings.Contains(got, "1.245.600") {
		t.Fatalf("unexpected single-row KPI summary: %q", got)
	}
}

func TestComputeFanOutNonAdditiveAndExplanatoryDimension(t *testing.T) {
	// Exact 13-row structure from req_fc92d7816829 (1-to-N order -> order_items fan-out).
	cols := []string{
		"siparis_id", "musteri_adi", "kanal", "durum", "toplam_tutar",
		"urun_adi", "kategori_adi", "adet", "birim_fiyat", "satir_tutari",
	}
	rows := [][]string{
		{"34", "Mustafa Çelik", "hepsiburada", "delivered", "92591.40", "Akıllı Telefon X20", "Elektronik", "4", "20899.05", "83596.20"},
		{"34", "Mustafa Çelik", "hepsiburada", "delivered", "92591.40", "Akıllı Saat S3", "Elektronik", "2", "3149.10", "6298.20"},
		{"34", "Mustafa Çelik", "hepsiburada", "delivered", "92591.40", "Cilt Bakım Seti", "Kozmetik", "3", "899.00", "2697.00"},
		{"29", "İrem Kılıç", "mobile", "delivered", "69276.71", "Akıllı Telefon X20", "Elektronik", "3", "21999.00", "65997.00"},
		{"29", "İrem Kılıç", "mobile", "delivered", "69276.71", "Kablosuz Kulaklık Pro", "Elektronik", "2", "1234.90", "2469.80"},
		{"29", "İrem Kılıç", "mobile", "delivered", "69276.71", "Bluetooth Hoparlör", "Elektronik", "1", "809.91", "809.91"},
		{"37", "Uğur Taş", "hepsiburada", "delivered", "56836.00", "Dizüstü Bilgisayar 14\"", "Elektronik", "2", "24999.00", "49998.00"},
		{"37", "Uğur Taş", "hepsiburada", "delivered", "56836.00", "Akıllı Saat S3", "Elektronik", "2", "3324.05", "6648.10"},
		{"37", "Uğur Taş", "hepsiburada", "delivered", "56836.00", "Şampuan 400 ml", "Kozmetik", "1", "189.90", "189.90"},
		{"33", "Ayşe Yıldız", "mobile", "cancelled", "34560.70", "Robot Süpürge", "Ev & Yaşam", "4", "7999.00", "31996.00"},
		{"33", "Ayşe Yıldız", "mobile", "cancelled", "34560.70", "Bluetooth Hoparlör", "Elektronik", "3", "854.90", "2564.70"},
		{"21", "Onur Kurt", "n11", "cancelled", "27873.15", "Akıllı Telefon X20", "Elektronik", "1", "19799.10", "19799.10"},
		{"21", "Onur Kurt", "n11", "cancelled", "27873.15", "Şehir Bisikleti", "Spor & Outdoor", "1", "8074.05", "8074.05"},
	}

	s := Compute(cols, rows, 13, false, false)

	// 1. Non-additive parent column `toplam_tutar` (inflated 780980.03) must be excluded;
	// true row-grain `satir_tutari` must sum to 281137.96.
	var satirCol *NumericCol
	for i := range s.NumericColumns {
		if s.NumericColumns[i].Name == "toplam_tutar" {
			t.Fatalf("non-additive fan-out column toplam_tutar must be excluded from NumericColumns: %+v", s.NumericColumns)
		}
		if s.NumericColumns[i].Name == "satir_tutari" {
			satirCol = &s.NumericColumns[i]
		}
	}
	if satirCol == nil {
		t.Fatalf("missing additive satir_tutari in NumericColumns: %+v", s.NumericColumns)
	}
	if math.Abs(satirCol.Sum-281137.96) > 0.01 {
		t.Fatalf("satir_tutari.Sum = %v, want 281137.96 (not inflated 780980.03)", satirCol.Sum)
	}

	// 2. Primary TopShares must prioritize lower-cardinality explanatory dimension
	// (kanal / kategori_adi), NOT 1:1 musteri_adi, and must never use toplam_tutar.
	if len(s.TopShares) == 0 {
		t.Fatal("expected non-empty TopShares")
	}
	for _, g := range s.TopShares {
		if g.MetricColumn == "toplam_tutar" {
			t.Fatalf("TopShares must not use non-additive toplam_tutar: %+v", g)
		}
		if g.LabelColumn == "musteri_adi" {
			t.Fatalf("TopShares should prioritize explanatory dimension over 1:1 musteri_adi, got %+v", g)
		}
	}
	if s.TopShares[0].LabelColumn != "kanal" && s.TopShares[0].LabelColumn != "kategori_adi" {
		t.Fatalf("expected kanal or kategori_adi as primary label column, got %q", s.TopShares[0].LabelColumn)
	}

	// 3. Verify exact additive shares on durum (delivered = 77.79%) and musteri_adi (Mustafa Çelik = 32.93%).
	byName := map[string]int{"satir_tutari": 9}
	durumShares := computeTopShares(cols, rows, 3, []NumericCol{*satirCol}, byName, "all_rows")
	if len(durumShares) != 1 || durumShares[0].Items[0].Label != "delivered" || math.Abs(durumShares[0].Items[0].SharePct-77.79) > 0.01 {
		t.Fatalf("delivered share = %+v, want delivered=77.79%%", durumShares)
	}
	custShares := computeTopShares(cols, rows, 1, []NumericCol{*satirCol}, byName, "all_rows")
	if len(custShares) != 1 || custShares[0].Items[0].Label != "Mustafa Çelik" || math.Abs(custShares[0].Items[0].SharePct-32.93) > 0.01 {
		t.Fatalf("customer share = %+v, want Mustafa Çelik=32.93%%", custShares)
	}

	// 4. Normal 1:1 table regression check: unique siparis_id keeps toplam_tutar intact.
	oneToOne := [][]string{
		{"34", "Mustafa Çelik", "92591.40"},
		{"29", "İrem Kılıç", "69276.71"},
		{"37", "Uğur Taş", "56836.00"},
	}
	s1 := Compute([]string{"siparis_id", "musteri_adi", "toplam_tutar"}, oneToOne, 3, false, false)
	if len(s1.NumericColumns) != 1 || s1.NumericColumns[0].Name != "toplam_tutar" || math.Abs(s1.NumericColumns[0].Sum-218704.11) > 0.01 {
		t.Fatalf("1:1 table regression: got %+v", s1.NumericColumns)
	}
	if len(s1.TopShares) != 1 || s1.TopShares[0].LabelColumn != "musteri_adi" {
		t.Fatalf("1:1 table label regression: got %+v", s1.TopShares)
	}
}

func TestPrimaryMetricASTHintsAndProductFallback(t *testing.T) {
	// 1. AST hints with language-agnostic column names: non-additive excluded, primary_metric promoted.
	cols := []string{"dim", "col_a", "col_ratio", "col_b"}
	rows := [][]string{
		{"hepsiburada", "4", "0.25", "83596.20"},
		{"mobile", "3", "0.50", "65997.00"},
	}
	s := ComputeWithHints(cols, rows, len(rows), false, false, MetricHints{
		PrimaryMetric:      "col_b",
		NonAdditiveColumns: []string{"col_ratio"},
	})
	if len(s.NumericColumns) != 2 {
		t.Fatalf("expected 2 additive cols (col_ratio excluded), got %+v", s.NumericColumns)
	}
	if s.NumericColumns[0].Name != "col_b" {
		t.Fatalf("primary metric = %q, want col_b", s.NumericColumns[0].Name)
	}
	if len(s.TopShares) == 0 || s.TopShares[0].MetricColumn != "col_b" {
		t.Fatalf("TopShares primary metric = %+v, want col_b", s.TopShares)
	}

	// 2. Language-agnostic C ≈ A * B fallback (no AST hints, anonymous column names).
	prodCols := []string{"dim", "m_unit", "m_cnt", "m_line"}
	prodRows := [][]string{
		{"hepsiburada", "20899.05", "4", "83596.20"},
		{"mobile", "21999.00", "3", "65997.00"},
		{"hepsiburada", "3149.10", "2", "6298.20"},
	}
	sp := Compute(prodCols, prodRows, len(prodRows), false, false)
	if len(sp.NumericColumns) != 3 || sp.NumericColumns[0].Name != "m_line" {
		t.Fatalf("product fallback primary = %+v, want m_line first", sp.NumericColumns)
	}
	if !strings.Contains(FormatInlineSummary(sp), "m_line") {
		t.Fatalf("FormatInlineSummary should lead with m_line, got %q", FormatInlineSummary(sp))
	}

	// 3. Symmetry trap guard: when every row has factor 1 (1 * 50 = 50), do not promote arbitrarily.
	unitCols := []string{"dim", "m_one", "m_x", "m_y"}
	unitRows := [][]string{
		{"a", "1", "50", "50"},
		{"b", "1", "80", "80"},
	}
	su := Compute(unitCols, unitRows, len(unitRows), false, false)
	if len(su.NumericColumns) != 3 || su.NumericColumns[0].Name != "m_one" {
		t.Fatalf("unit-factor symmetry trap triggered unexpectedly: %+v", su.NumericColumns)
	}
}

func TestSoleNonAdditiveMetricRendersLeaderAndRangeWithoutSumOrShare(t *testing.T) {
	cols := []string{"platform", "siparis_sayisi"}
	rows := [][]string{
		{"trendyol", "22"},
		{"hepsiburada", "15"},
		{"mobile", "9"},
		{"web", "6"},
		{"n11", "4"},
	}

	s := ComputeWithHints(cols, rows, len(rows), false, false, MetricHints{
		NonAdditiveColumns: []string{"siparis_sayisi"},
	})
	if len(s.NumericColumns) != 1 {
		t.Fatalf("expected sole non-additive column kept, got %+v", s.NumericColumns)
	}
	nc := s.NumericColumns[0]
	if !nc.NonAdditive || nc.MaxLabel != "trendyol" || nc.Min != 4 || nc.Max != 22 {
		t.Fatalf("unexpected sole non-additive col: %+v", nc)
	}
	if len(s.TopShares) != 0 {
		t.Fatalf("expected no TopShares for non-additive metric, got %+v", s.TopShares)
	}

	summary := FormatInlineSummary(s)
	if strings.Contains(summary, "toplamı") || strings.Contains(summary, "%") {
		t.Fatalf("non-additive summary must not include SUM or %% share: %q", summary)
	}
	if !strings.Contains(summary, "trendyol") || !strings.Contains(summary, "4–22") {
		t.Fatalf("expected leader and min-max range in summary, got %q", summary)
	}
}
