"""Unit tests for app.fidelity (numeric_guard)."""

from __future__ import annotations

import pytest

from app.fidelity import check_numerical_fidelity
from app.schemas import (
    NumericColStats,
    ResultStats,
    ShareGroup,
    ShareItem,
    TimeSeriesStats,
)


def _sample_stats() -> ResultStats:
    return ResultStats(
        row_count=5,
        visible_rows=5,
        truncated=False,
        numeric_columns=[
            NumericColStats(
                name="revenue",
                count=5,
                non_null=5,
                sum=1_250_000.0,
                mean=250_000.0,
                median=210_000.0,
                min=80_000.0,
                max=430_000.0,
            )
        ],
        top_shares=[
            ShareGroup(
                label_column="product_name",
                metric_column="revenue",
                basis="all_rows",
                total=1_250_000.0,
                top3_share_pct=76.8,
                other_share_pct=0.0,
                items=[
                    ShareItem(rank=1, label="Laptop Pro", value=430_000.0, share_pct=34.4),
                    ShareItem(rank=2, label="Phone X", value=320_000.0, share_pct=25.6),
                    ShareItem(rank=3, label="Tablet S", value=210_000.0, share_pct=16.8),
                ],
            )
        ],
        time_series=[
            TimeSeriesStats(
                time_column="month",
                metric_column="revenue",
                period_count=4,
                first_period="2025-01",
                first_value=100_000.0,
                prev_period="2025-03",
                prev_value=150_000.0,
                last_period="2025-04",
                last_value=200_000.0,
                overall_delta=100_000.0,
                overall_pct_change=100.0,
                latest_delta=50_000.0,
                latest_pct_change=33.33,
                slope_per_period=32500.0,
                direction="up",
            )
        ],
    )


def _sample_rows() -> list[list[str]]:
    return [
        ["Laptop Pro", "430000"],
        ["Phone X", "320000"],
        ["Tablet S", "210000"],
        ["Monitor", "210000"],
        ["Mouse", "80000"],
    ]


@pytest.mark.parametrize(
    "narrative",
    [
        "Toplam ciro 1.250.000 TL; Laptop Pro %34,4 payla (430.000) lider.",
        "Total revenue is $1,250,000 with Laptop Pro leading at 34.4% share.",
        "Toplam gelir 1,25 milyon TL seviyesinde, ortalama 250 bin TL.",
        "Revenue reached 1.25M with average 250K and max 430K.",
        "İlk 3 ürün toplam satışın %76,8'ini oluşturuyor; medyan 210 bin.",
        "2025 yılında (15.06.2025 itibarıyla) ciro %33,3 arttı.",
        "Q2 döneminde 2025-04 son ay geliri 200.000 TL oldu.",
        "1. sırada Laptop Pro, 2. sırada Phone X yer alıyor (top 5 ürün).",
        "Son 5 kayıtta 3 ana bulgu öne çıkıyor; #1 ürün 430.000 TL.",
        "Yuvarlanmış pay %34,5 ve toplam 1,24 milyon TL (±%1 tolerans içinde).",
        "En düşük ürün 80 bin TL; son dönem artışı +50.000 TL (%33,3).",
        "0,344 oranıyla Laptop Pro liderliği koruyor.",
        "14:30 raporu: 2025-01 ile 2025-04 arasında 100.000 TL artış var.",
        "İlk 3 ürün %77 paya sahip (yuvarlama toleransı içinde).",
        "1'inci ürün 430.000, 2'nci ürün 320.000 ciro üretti.",
        "TR ayraçlı 430.000,00 TL ve EN ayraçlı 430,000.00 TL eşleşir.",
    ],
)
def test_grounded_narratives_pass(narrative: str) -> None:
    res = check_numerical_fidelity(
        [narrative],
        stats=_sample_stats(),
        rows=_sample_rows(),
        row_count=5,
        col_count=2,
    )
    assert res.ok, f"expected pass for {narrative!r}, got ungrounded={res.ungrounded}"


@pytest.mark.parametrize(
    ("narrative", "bad_fragment"),
    [
        ("Toplam ciro 2.500.000 TL olarak gerçekleşti.", "2.500.000"),
        ("Laptop Pro %58,2 payla lider.", "%58,2"),
        ("Toplam gelir 3,4 milyon TL'ye ulaştı.", "3,4 milyon"),
        ("Ortalama sepet tutarı 999 bin TL.", "999 bin"),
        ("Son dönemde %75,0 büyüme kaydedildi.", "%75,0"),
        ("En düşük satış 12.345 TL seviyesinde.", "12.345"),
        ("İlk 3 ürün toplamın %92'sini oluşturuyor.", "%92"),
        ("Ciro 450.000 TL'ye yükseldi (tolerans dışı).", "450.000"),
        ("Revenue grew by 88.5% in the last quarter.", "88.5%"),
        ("Average revenue was $612,500 across products.", "$612,500"),
    ],
)
def test_hallucinated_numbers_caught(narrative: str, bad_fragment: str) -> None:
    res = check_numerical_fidelity(
        [narrative],
        stats=_sample_stats(),
        rows=_sample_rows(),
        row_count=5,
        col_count=2,
    )
    assert not res.ok, f"expected hallucination caught for {narrative!r}"
    assert any(bad_fragment in u for u in res.ungrounded), (
        f"expected {bad_fragment!r} in ungrounded={res.ungrounded}"
    )


def test_empty_texts_and_zero_rows() -> None:
    empty_stats = ResultStats(row_count=0, visible_rows=0, truncated=False)
    res = check_numerical_fidelity(
        ["Bu kriterlere uyan kayıt bulunamadı."],
        stats=empty_stats,
        rows=[],
        row_count=0,
        col_count=2,
    )
    assert res.ok
    assert res.checked_count == 0


def test_negative_delta_magnitude_matches_positive_narrative() -> None:
    down_stats = ResultStats(
        row_count=3,
        visible_rows=3,
        truncated=False,
        time_series=[
            TimeSeriesStats(
                time_column="month",
                metric_column="orders",
                period_count=3,
                first_period="2025-01",
                first_value=500.0,
                prev_period="2025-02",
                prev_value=400.0,
                last_period="2025-03",
                last_value=300.0,
                overall_delta=-200.0,
                overall_pct_change=-40.0,
                latest_delta=-100.0,
                latest_pct_change=-25.0,
                slope_per_period=-100.0,
                direction="down",
            )
        ],
    )
    res = check_numerical_fidelity(
        ["Siparişler 200 azalarak (%40 düşüş) 300 seviyesine geriledi."],
        stats=down_stats,
        rows=[["2025-01", "500"], ["2025-02", "400"], ["2025-03", "300"]],
        row_count=3,
        col_count=2,
    )
    assert res.ok, f"unexpected ungrounded: {res.ungrounded}"


def test_spelled_out_percentages_flagged_as_ungrounded() -> None:
    stats = ResultStats(row_count=5, visible_rows=5)
    rows = [["34", "92591.40"], ["29", "69276.71"]]

    tr_bad = check_numerical_fidelity(
        ["İlk üç satış bu toplamın yüzde yüzünü oluşturur."],
        stats=stats,
        rows=rows,
        row_count=5,
        col_count=2,
    )
    assert not tr_bad.ok
    assert any("yüzde yüz" in u.lower() for u in tr_bad.ungrounded)

    en_bad = check_numerical_fidelity(
        ["Top orders account for one hundred percent of sales."],
        stats=stats,
        rows=rows,
        row_count=5,
        col_count=2,
    )
    assert not en_bad.ok
    assert any("one hundred percent" in u.lower() for u in en_bad.ungrounded)

    # Non-numeric Turkish phrase containing "yüzde" must not false-positive.
    benign = check_numerical_fidelity(
        ["Kategori bazında yüzde payı dengelidir."],
        stats=stats,
        rows=rows,
        row_count=5,
        col_count=2,
    )
    assert benign.ok, f"unexpected false positive: {benign.ungrounded}"
