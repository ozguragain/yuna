"""Language-agnostic SQL AST metadata extraction for Go deterministic stats.

Pure read-only AST inspection (no DB connection, no row data):
- `is_time_series_eligible`: checks whether a SELECT is a 1D time-bucketed series
  suitable for monotonic trend analysis.
- `extract_metric_metadata`: derives `primary_metric` (SUM > Mul/CTE-Mul > ORDER BY DESC)
  and `non_additive_columns` (AVG, division, COUNT(DISTINCT)) so Go stats never
  sums ratios/averages or mis-selects secondary columns.
"""

from __future__ import annotations

from typing import Any, Final

from sqlglot import exp
from sqlglot.optimizer.scope import Scope, build_scope

from app.rag.schema import Dump

_TIME_BUCKET_NODES: Final = (
    exp.TimestampTrunc,
    exp.DateTrunc,
    exp.Extract,
    exp.TimeToStr,
    exp.ToChar,
    exp.Date,
)
_TIME_BUCKET_FUNCS: Final[frozenset[str]] = frozenset(
    {"date_trunc", "date_part", "extract", "to_char"}
)
_DATE_CAST_TYPES: Final = (
    exp.DataType.Type.DATE,
    exp.DataType.Type.DATETIME,
    exp.DataType.Type.TIMESTAMP,
    exp.DataType.Type.TIMESTAMPTZ,
    exp.DataType.Type.TIMESTAMPLTZ,
)


def _func_name(func: exp.Func) -> str:
    if isinstance(func, exp.Anonymous):
        return (func.name or "").lower()
    return (func.sql_name() or "").lower()


def _is_time_expr(
    expr: exp.Expression,
    scope: Scope | None,
    date_cols_by_table: dict[str, set[str]],
    *,
    depth: int = 0,
) -> bool:
    """Return True when `expr` is a date/time bucketing expression or date/timestamp column."""
    if depth > 3:
        return False
    while isinstance(expr, (exp.Paren, exp.Alias)):
        expr = expr.this

    if isinstance(expr, _TIME_BUCKET_NODES):
        return True
    if isinstance(expr, exp.Func) and _func_name(expr) in _TIME_BUCKET_FUNCS:
        return True
    if isinstance(expr, (exp.Cast, exp.TryCast)):
        target = expr.to
        if isinstance(target, exp.DataType) and target.is_type(*_DATE_CAST_TYPES):
            return True
        return False

    if not isinstance(expr, exp.Column) or scope is None:
        return False

    col_name = expr.name.lower()
    tbl_alias = (expr.table or "").lower()

    def _source_has_date_col(source: Any) -> bool:
        if isinstance(source, exp.Table):
            return col_name in date_cols_by_table.get(source.name.lower(), set())
        if isinstance(source, Scope) and isinstance(source.expression, exp.Select):
            for proj in source.expression.expressions:
                if isinstance(proj, exp.Alias) and proj.alias.lower() == col_name:
                    return _is_time_expr(
                        proj.this, source, date_cols_by_table, depth=depth + 1
                    )
                if isinstance(proj, exp.Column) and proj.name.lower() == col_name:
                    return _is_time_expr(
                        proj, source, date_cols_by_table, depth=depth + 1
                    )
        return False

    if tbl_alias:
        source = scope.sources.get(tbl_alias)
        return _source_has_date_col(source)

    return any(_source_has_date_col(src) for src in scope.sources.values())


def is_time_series_eligible(tree: exp.Expression, dump: Dump | None) -> bool:
    """Return True iff the top-level SELECT is a 1-dimensional time-bucketed series.

    Requires:
    1. Top-level SELECT with GROUP BY containing exactly 1 date/time dimension
       (DATE_TRUNC, EXTRACT, TO_CHAR, CAST AS DATE/TIMESTAMP, or schema date/timestamp col).
    2. ORDER BY is either absent or ordered primarily by that time dimension
       (rejects Top-N metric rankings such as ORDER BY total_amount DESC LIMIT 5).
    """
    if not isinstance(tree, exp.Select):
        return False

    group = tree.args.get("group")
    if (
        group is None
        or len(group.expressions) != 1
        or group.args.get("grouping_sets")
        or group.args.get("cube")
        or group.args.get("rollup")
    ):
        return False

    root = build_scope(tree)
    date_cols_by_table = (
        {
            table.name.lower(): {
                col.name.lower()
                for col in table.columns
                if col.type.lower().startswith(("date", "timestamp"))
            }
            for table in dump.tables
        }
        if dump is not None
        else {}
    )

    alias_map: dict[str, exp.Expression] = {}
    pos_list: list[exp.Expression] = []
    for item in tree.expressions:
        if isinstance(item, exp.Alias):
            if item.alias:
                alias_map[item.alias.lower()] = item.this
            pos_list.append(item.this)
        else:
            pos_list.append(item)

    def _resolve_ref(expr: exp.Expression) -> exp.Expression:
        if isinstance(expr, exp.Literal) and expr.is_int:
            idx = int(expr.this) - 1
            if 0 <= idx < len(pos_list):
                return pos_list[idx]
        if isinstance(expr, exp.Column) and not expr.table:
            aliased = alias_map.get(expr.name.lower())
            if aliased is not None:
                return aliased
        return expr

    dim_raw = group.expressions[0]
    dim_resolved = _resolve_ref(dim_raw)
    if not _is_time_expr(dim_resolved, root, date_cols_by_table):
        return False

    order = tree.args.get("order")
    if order is not None:
        if not order.expressions:
            return False
        first_order = order.expressions[0].this
        order_resolved = _resolve_ref(first_order)
        if not (
            first_order == dim_raw
            or order_resolved == dim_resolved
            or _is_time_expr(order_resolved, root, date_cols_by_table)
        ):
            return False

    return True


def _is_non_additive_expr(expr: exp.Expression) -> bool:
    """Return True for AVG(...), division (/), or COUNT(DISTINCT ...) expressions."""
    if expr.find(exp.Avg) is not None or expr.find(exp.Div) is not None:
        return True
    for cnt in expr.find_all(exp.Count):
        if isinstance(cnt.this, exp.Distinct):
            return True
    return False


def extract_metric_metadata(tree: exp.Expression) -> tuple[str, tuple[str, ...]]:
    """Derive language-agnostic primary_metric and non_additive_columns from AST.

    Priority for primary_metric (among additive projections):
      1. SUM(...) aggregation
      2. Multiplication expression (e.g. quantity * unit_price), including 1-hop CTE aliases
      3. First DESC column in top-level ORDER BY matching a projected column
    """
    if not isinstance(tree, exp.Select):
        return "", ()

    cte_exprs: dict[str, dict[str, exp.Expression]] = {}
    with_clause = tree.args.get("with_")
    if with_clause is not None:
        for cte in with_clause.expressions:
            cte_name = (cte.alias or "").lower()
            cte_query = cte.this
            if not cte_name or not isinstance(cte_query, exp.Select):
                continue
            col_map: dict[str, exp.Expression] = {}
            for proj in cte_query.expressions:
                cname = (proj.alias_or_name or "").lower()
                if cname and cname != "*":
                    col_map[cname] = proj.this if isinstance(proj, exp.Alias) else proj
            cte_exprs[cte_name] = col_map

    alias_to_cte: dict[str, str] = {}
    for tbl in tree.find_all(exp.Table):
        tname = (tbl.name or "").lower()
        if tname in cte_exprs:
            alias = (tbl.alias or tname).lower()
            alias_to_cte[alias] = tname

    def _resolve_cte_expr(expr: exp.Expression) -> exp.Expression:
        if not isinstance(expr, exp.Column) or not cte_exprs:
            return expr
        col_key = (expr.name or "").lower()
        tbl_key = (expr.table or "").lower()
        if tbl_key and tbl_key in alias_to_cte:
            return cte_exprs[alias_to_cte[tbl_key]].get(col_key, expr)
        if not tbl_key:
            for cmap in cte_exprs.values():
                if col_key in cmap:
                    return cmap[col_key]
        return expr

    non_additive: list[str] = []
    non_additive_lower: set[str] = set()
    projected_by_lower: dict[str, str] = {}
    projected_by_source: dict[str, str] = {}
    projected_pos: list[str] = []

    sum_col = ""
    mul_col = ""

    for proj in tree.expressions:
        col_name = (proj.alias_or_name or "").strip()
        if not col_name or col_name == "*":
            projected_pos.append("")
            continue
        col_lower = col_name.lower()
        projected_by_lower[col_lower] = col_name
        projected_pos.append(col_name)

        inner = proj.this if isinstance(proj, exp.Alias) else proj
        if isinstance(inner, exp.Column) and inner.name:
            projected_by_source.setdefault(inner.name.lower(), col_name)
        resolved = _resolve_cte_expr(inner)

        if _is_non_additive_expr(inner) or _is_non_additive_expr(resolved):
            if col_lower not in non_additive_lower:
                non_additive_lower.add(col_lower)
                non_additive.append(col_name)
            continue

        if not sum_col and (
            inner.find(exp.Sum) is not None or resolved.find(exp.Sum) is not None
        ):
            sum_col = col_name
        elif not mul_col and (
            inner.find(exp.Mul) is not None or resolved.find(exp.Mul) is not None
        ):
            mul_col = col_name

    order_col = ""
    order = tree.args.get("order")
    if order is not None:
        for ordered in order.expressions:
            if not ordered.args.get("desc"):
                continue
            target = ordered.this
            cand = ""
            if isinstance(target, exp.Literal) and target.is_int:
                idx = int(target.this) - 1
                if 0 <= idx < len(projected_pos):
                    cand = projected_pos[idx]
            elif isinstance(target, exp.Column):
                tname = (target.name or "").lower()
                cand = projected_by_lower.get(tname) or projected_by_source.get(
                    tname, ""
                )
            if cand and cand.lower() not in non_additive_lower:
                order_col = cand
                break

    primary = sum_col or mul_col or order_col
    return primary, tuple(non_additive)
