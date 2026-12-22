"""Deterministic numerical fidelity verifier (numeric_guard) for POST /v1/analyze.

Checks that numeric claims in an LLM narrative are grounded in Go's deterministic
ResultStats or the visible result rows, with flexible TR/EN formatting, magnitude
abbreviations (bin/K, milyon/M, milyar/B), +/-1% rounding tolerance, and safe
exclusions for years, dates, ordinals, and small narrative counts.
"""

from __future__ import annotations

import math
import re
from dataclasses import dataclass
from typing import Final

from app.schemas import ResultStats

REL_TOLERANCE: Final = 0.01
ABS_TOLERANCE: Final = 0.05

_DATE_OR_TIME_RE: Final = re.compile(
    r"(?:"
    r"\b\d{4}-\d{2}-\d{2}(?:[T\s]\d{2}:\d{2}(?::\d{2})?)?\b"
    r"|\b\d{1,2}[./-]\d{1,2}[./-]\d{2,4}\b"
    r"|\b\d{4}-\d{2}\b"
    r"|\b\d{2}/\d{4}\b"
    r"|\b\d{4}-?[Qq][1-4]\b"
    r"|\b[Qq][1-4]\b"
    r"|\b\d{1,2}:\d{2}(?::\d{2})?\b"
    r")"
)

_RANK_PHRASE_RE: Final = re.compile(
    r"(?i)(?:"
    r"\b(?:ilk|son|top|first|last|bottom)\s+\d+(?![.,]\d)\b"
    r"|\ben\s+(?:çok|az)\s+satan\s+\d+(?![.,]\d)\b"
    r"|#\d+\b"
    r"|\b\d+(?:'(?:inci|ıncı|üncü|uncu|nci|ncı|st|nd|rd|th)|st|nd|rd|th)\b"
    r"|(?:^|\s)\d+\.(?=\s|$)"
    r")"
)

_NUMBER_TOKEN_RE: Final = re.compile(
    r"(?P<pre_pct>%)?\s*"
    r"(?P<currency>[₺$€])?\s*"
    r"(?P<sign>[+-])?"
    r"(?P<num>\d+(?:[.,]\d+)*)"
    r"(?P<post_pct>%)?"
    r"(?:\s*(?P<unit>milyar|milyon|mln|bin|bn|B|M|K|k)\b)?",
    re.UNICODE,
)

_UNIT_SCALE: Final[dict[str, float]] = {
    "bin": 1e3,
    "k": 1e3,
    "milyon": 1e6,
    "mln": 1e6,
    "m": 1e6,
    "milyar": 1e9,
    "bn": 1e9,
    "b": 1e9,
}

# Catch spelled-out percentages (e.g. "yüzde yüzünü", "one hundred percent") that
# would otherwise bypass digit-based numeric verification.
_SPELLED_PERCENT_RE: Final = re.compile(
    r"(?i)(?:"
    r"\byüzde\s+(?:sıfır|bir|iki|üç|dört|beş|altı|yedi|sekiz|dokuz|"
    r"on|yirmi|otuz|kırk|elli|altmış|yetmiş|seksen|doksan|yüz)\w*\b"
    r"|\b(?:(?:one|two|three|four|five|six|seven|eight|nine|ten|"
    r"twenty|thirty|forty|fifty|sixty|seventy|eighty|ninety)\s+)?"
    r"(?:zero|one|two|three|four|five|six|seven|eight|nine|ten|"
    r"twenty|thirty|forty|fifty|sixty|seventy|eighty|ninety|hundred)\s+percent\b"
    r")",
    re.UNICODE,
)


@dataclass(frozen=True, slots=True)
class FidelityResult:
    ok: bool
    ungrounded: tuple[str, ...]
    checked_count: int


def check_numerical_fidelity(
    texts: list[str],
    *,
    stats: ResultStats,
    rows: list[list[str]],
    row_count: int,
    col_count: int,
) -> FidelityResult:
    """Verify numeric mentions in `texts` against `stats`, `rows`, and table counts."""
    grounded = _collect_grounded_numbers(stats, rows, row_count, col_count)
    ungrounded: list[str] = []
    seen_ungrounded: set[str] = set()
    checked = 0

    for text in texts:
        if not text:
            continue
        cleaned = _strip_non_metric_spans(text)
        for sp_match in _SPELLED_PERCENT_RE.finditer(cleaned):
            checked += 1
            token = sp_match.group(0).strip()
            if token not in seen_ungrounded:
                seen_ungrounded.add(token)
                ungrounded.append(token)
        for match in _NUMBER_TOKEN_RE.finditer(cleaned):
            raw_num = match.group("num")
            if not raw_num:
                continue
            has_pct = bool(match.group("pre_pct") or match.group("post_pct"))
            has_currency = bool(match.group("currency"))
            unit_raw = match.group("unit") or ""
            scale = _UNIT_SCALE.get(unit_raw.lower(), 1.0)
            has_unit = bool(unit_raw)

            candidates = _parse_tr_en_number(raw_num)
            if not candidates:
                continue

            if not has_pct and not has_currency and not has_unit:
                if _is_excluded_bare_integer(raw_num, candidates):
                    continue

            checked += 1
            scaled = [c * scale for c in candidates]
            if not _matches_any(scaled, grounded, is_percent=has_pct):
                token = match.group(0).strip()
                if token not in seen_ungrounded:
                    seen_ungrounded.add(token)
                    ungrounded.append(token)

    return FidelityResult(
        ok=len(ungrounded) == 0,
        ungrounded=tuple(ungrounded),
        checked_count=checked,
    )


def _strip_non_metric_spans(text: str) -> str:
    without_dates = _DATE_OR_TIME_RE.sub(" ", text)
    return _RANK_PHRASE_RE.sub(" ", without_dates)


def _is_excluded_bare_integer(raw_num: str, candidates: list[float]) -> bool:
    if "." in raw_num or "," in raw_num:
        return False
    val = candidates[0]
    if val != math.floor(val):
        return False
    ival = int(val)
    if 1900 <= ival <= 2099:
        return True
    if 0 <= ival <= 5:
        return True
    return False


def _parse_tr_en_number(raw: str) -> list[float]:
    """Return possible float interpretations of a TR/EN formatted numeric string."""
    has_dot = "." in raw
    has_comma = "," in raw

    if not has_dot and not has_comma:
        return _safe_float_list(raw)

    if has_dot and has_comma:
        # Whichever separator appears last is the decimal separator.
        if raw.rfind(",") > raw.rfind("."):
            normalized = raw.replace(".", "").replace(",", ".")
        else:
            normalized = raw.replace(",", "")
        return _safe_float_list(normalized)

    if has_comma:
        return _parse_single_sep(raw, ",")
    return _parse_single_sep(raw, ".")


def _parse_single_sep(raw: str, sep: str) -> list[float]:
    parts = raw.split(sep)
    if len(parts) > 2:
        return _safe_float_list("".join(parts))
    left, right = parts
    if len(right) == 3 and 1 <= len(left) <= 3 and left.isdigit():
        return _safe_float_list(left + right) + _safe_float_list(f"{left}.{right}")
    return _safe_float_list(f"{left}.{right}")


def _safe_float_list(text: str) -> list[float]:
    try:
        v = float(text)
    except ValueError:
        return []
    if math.isnan(v) or math.isinf(v):
        return []
    return [v]


def _collect_grounded_numbers(
    stats: ResultStats,
    rows: list[list[str]],
    row_count: int,
    col_count: int,
) -> list[float]:
    refs: set[float] = {
        float(row_count),
        float(len(rows)),
        float(max(row_count - len(rows), 0)),
        float(col_count),
        float(stats.row_count),
        float(stats.visible_rows),
        float(max(stats.row_count - stats.visible_rows, 0)),
    }

    def add(v: float | int | None) -> None:
        if v is None:
            return
        fv = float(v)
        if math.isnan(fv) or math.isinf(fv):
            return
        refs.add(fv)
        refs.add(abs(fv))

    for row in rows:
        for cell in row:
            s = cell.strip()
            if not s:
                continue
            try:
                add(float(s))
            except ValueError:
                pass

    for nc in stats.numeric_columns:
        add(nc.count)
        add(nc.non_null)
        add(nc.sum)
        add(nc.mean)
        add(nc.median)
        add(nc.min)
        add(nc.max)

    def add_pct(v: float | None) -> None:
        if v is None:
            return
        add(v)
        add(v / 100.0)

    for grp in stats.top_shares:
        add(grp.total)
        add_pct(grp.top3_share_pct)
        add_pct(grp.other_share_pct)
        for item in grp.items:
            add(item.value)
            add_pct(item.share_pct)

    for ts in stats.time_series:
        add(ts.period_count)
        add(ts.first_value)
        add(ts.prev_value)
        add(ts.last_value)
        add(ts.overall_delta)
        add_pct(ts.overall_pct_change)
        add(ts.latest_delta)
        add_pct(ts.latest_pct_change)
        add(ts.slope_per_period)

    return sorted(refs)


def _matches_any(candidates: list[float], grounded: list[float], *, is_percent: bool) -> bool:
    expanded = list(candidates)
    if is_percent:
        for c in candidates:
            expanded.append(c / 100.0)
            expanded.append(c * 100.0)

    for cand in expanded:
        c_abs = abs(cand)
        for ref in grounded:
            r_abs = abs(ref)
            scale = max(c_abs, r_abs)
            diff = abs(c_abs - r_abs)
            abs_tol = 0.005 if scale < 1.0 else ABS_TOLERANCE
            if diff <= abs_tol:
                return True
            if diff <= REL_TOLERANCE * scale:
                return True
    return False
