"""AST shape, security, and identifier guard on the model's SQL.

Permissions still live in Postgres, so this is not a replacement for DB grants.
What it does enforce on the parse tree before SQL crosses back to Go:
1. Security/policy boundary (`retryable=False`, immediate 502): single SELECT/WITH
   statement, no nested DML/DDL, no system catalogs (`pg_catalog`, `information_schema`,
   `pg_roles`, `pg_shadow`, `pg_authid`, ...), no dangerous functions (`pg_sleep`,
   `pg_read_file`, `dblink`, `lo_import`, ...), and no volatile clock functions
   (`CURRENT_DATE`, `NOW()`, ...) unless `allow_volatile_time_funcs=True`.
2. Model-slip boundary (`retryable=True`, eligible for 1 append-only micro-retry):
   SQL syntax errors and unknown tables/columns resolved strictly within each
   query's FROM/JOIN/CTE scope (with SELECT projection aliases allowed in
   GROUP BY / ORDER BY / HAVING).
"""

from __future__ import annotations

import re
from typing import Any, Final

import sqlglot
from sqlglot import exp
from sqlglot.errors import ParseError
from sqlglot.optimizer.scope import Scope, build_scope

from app.api.errors import ApiError
from app.rag.schema import Dump

DIALECT: Final = "postgres"

# Matches redacted PII placeholders produced by Go internal/redact
# (e.g. [REDACTED_EMAIL], [REDACTED_TCKN]). Filtering a DB column against a
# redacted placeholder would silently return 0 rows instead of rejecting.
_REDACTED_LITERAL_RE: Final = re.compile(r"\[REDACTED_[A-Z0-9_]+\]")

SYSTEM_SCHEMAS: Final[frozenset[str]] = frozenset({"pg_catalog", "information_schema"})
SYSTEM_TABLES: Final[frozenset[str]] = frozenset(
    {
        "pg_shadow",
        "pg_authid",
        "pg_roles",
        "pg_user",
        "pg_catalog",
        "information_schema",
        "pg_stat_activity",
        "pg_settings",
        "pg_class",
        "pg_namespace",
        "pg_attribute",
        "pg_tables",
        "pg_views",
        "pg_indexes",
        "pg_proc",
        "pg_database",
    }
)
DANGEROUS_FUNCTIONS: Final[frozenset[str]] = frozenset(
    {
        "pg_sleep",
        "pg_read_file",
        "pg_read_binary_file",
        "pg_ls_dir",
        "pg_stat_file",
        "dblink",
        "dblink_exec",
        "dblink_connect",
        "dblink_open",
        "lo_import",
        "lo_export",
        "pg_terminate_backend",
        "pg_cancel_backend",
        "pg_reload_conf",
        "set_config",
        "query_to_xml",
    }
)
VOLATILE_TIME_NODES: Final = (
    exp.CurrentDate,
    exp.CurrentTimestamp,
    exp.CurrentTime,
    exp.Localtime,
    exp.Localtimestamp,
)
VOLATILE_TIME_FUNCTIONS: Final[frozenset[str]] = frozenset(
    {
        "now",
        "current_date",
        "current_timestamp",
        "current_time",
        "localtime",
        "localtimestamp",
        "clock_timestamp",
        "statement_timestamp",
        "transaction_timestamp",
        "timeofday",
    }
)
WRITE_OR_DDL_NODES: Final = (
    exp.Insert,
    exp.Update,
    exp.Delete,
    exp.Drop,
    exp.Create,
    exp.Alter,
    exp.Merge,
    exp.Command,
    exp.Copy,
)


class GuardError(ApiError):
    """Validation failure raised by `check_sql` with an explicit retry policy."""

    def __init__(
        self,
        message: str,
        *,
        retryable: bool,
        request_id: str | None = None,
    ) -> None:
        super().__init__("INVALID_OUTPUT", message, request_id)
        self.retryable = retryable


class Checked:
    __slots__ = (
        "sql",
        "unknown",
        "tables",
        "time_series_eligible",
        "primary_metric",
        "non_additive_columns",
    )

    def __init__(
        self,
        sql: str,
        unknown: list[str],
        tables: tuple[str, ...] = (),
        time_series_eligible: bool = False,
        primary_metric: str = "",
        non_additive_columns: tuple[str, ...] = (),
    ) -> None:
        self.sql = sql
        self.unknown = unknown
        self.tables = tables
        self.time_series_eligible = time_series_eligible
        self.primary_metric = primary_metric
        self.non_additive_columns = non_additive_columns


def check_sql(
    raw: str,
    *,
    dump: Dump | None = None,
    mode: str = "off",
    allow_volatile_time_funcs: bool = False,
) -> Checked:
    """Return the cleaned statement plus unknown identifiers and tables, or raise GuardError."""
    sql = _strip_fence(raw)
    if not sql:
        raise GuardError("output is empty", retryable=False)
    try:
        statements = [s for s in sqlglot.parse(sql, dialect=DIALECT) if s is not None]
    except ParseError:
        # The parser message quotes the statement; keep the model's text off the wire.
        raise GuardError("output is not valid SQL", retryable=True) from None
    if len(statements) != 1:
        raise GuardError("output has more than one statement", retryable=False)
    tree = statements[0]
    if not isinstance(tree, exp.Query) or _has_write_or_ddl(tree):
        raise GuardError(
            "output is not a single SELECT or WITH statement", retryable=False
        )

    allowed_schema = (
        (dump.source.schema_name or "ai").lower() if dump is not None else "ai"
    )
    _check_security(
        tree,
        allow_volatile_time_funcs=allow_volatile_time_funcs,
        allowed_schema=allowed_schema,
    )

    unknown = _unknown(tree, dump) if dump is not None and mode != "off" else []
    if unknown and mode == "enforce":
        raise GuardError(
            f"unknown identifier: {', '.join(unknown[:3])}", retryable=True
        )
    tables = _referenced_tables(tree, dump)
    ts_eligible = _is_time_series_eligible(tree, dump)
    primary_metric, non_additive = _extract_metric_metadata(tree)
    return Checked(
        sql=sql.rstrip().rstrip(";").rstrip(),
        unknown=unknown,
        tables=tables,
        time_series_eligible=ts_eligible,
        primary_metric=primary_metric,
        non_additive_columns=non_additive,
    )


def _has_write_or_ddl(tree: exp.Expression) -> bool:
    return any(True for _ in tree.find_all(WRITE_OR_DDL_NODES))


def _check_security(
    tree: exp.Expression, *, allow_volatile_time_funcs: bool, allowed_schema: str = "ai"
) -> None:
    for table in tree.find_all(exp.Table):
        catalog_name = (table.catalog or "").lower()
        schema_name = (table.db or "").lower()
        table_name = (table.name or "").lower()
        if (
            schema_name in SYSTEM_SCHEMAS
            or table_name in SYSTEM_TABLES
            or table_name.startswith("pg_")
        ):
            raise GuardError("system catalog access is not allowed", retryable=False)
        if catalog_name or (schema_name and schema_name != allowed_schema):
            raise GuardError("disallowed schema qualifier", retryable=False)

    for func in tree.find_all(exp.Func):
        name = _func_name(func)
        if name in DANGEROUS_FUNCTIONS:
            raise GuardError("disallowed SQL function", retryable=False)
        if not allow_volatile_time_funcs and name in VOLATILE_TIME_FUNCTIONS:
            raise GuardError("volatile time functions are not allowed", retryable=False)

    if not allow_volatile_time_funcs:
        for _ in tree.find_all(VOLATILE_TIME_NODES):
            raise GuardError("volatile time functions are not allowed", retryable=False)

    for lit in tree.find_all(exp.Literal):
        if lit.is_string and _REDACTED_LITERAL_RE.search(lit.this or ""):
            raise GuardError(
                "REDACTED_PLACEHOLDER_IN_SQL: SQL cannot filter on a redacted PII placeholder",
                retryable=False,
            )
    for ident in tree.find_all(exp.Identifier):
        if _REDACTED_LITERAL_RE.search(ident.name or ""):
            raise GuardError(
                "REDACTED_PLACEHOLDER_IN_SQL: SQL cannot reference a redacted PII placeholder",
                retryable=False,
            )


def _func_name(func: exp.Func) -> str:
    if isinstance(func, exp.Anonymous):
        return (func.name or "").lower()
    return (func.sql_name() or "").lower()


def _referenced_tables(tree: exp.Expression, dump: Dump | None) -> tuple[str, ...]:
    """Return canonical, unqualified, sorted base table names (CTEs excluded)."""
    root = build_scope(tree)
    if root is None:
        return ()
    canonical = (
        {table.name.lower(): table.name for table in dump.tables}
        if dump is not None
        else None
    )
    found: set[str] = set()
    for scope in root.traverse():
        for source in scope.sources.values():
            if not isinstance(source, exp.Table) or not source.name:
                continue
            table_key = source.name.lower()
            if canonical is not None:
                if table_key in canonical:
                    found.add(canonical[table_key])
            else:
                found.add(table_key)
    return tuple(sorted(found))


def _unknown(tree: exp.Expression, dump: Dump) -> list[str]:
    known = {table.name.lower(): {c.name.lower() for c in table.columns} for table in dump.tables}
    root = build_scope(tree)
    if root is None:
        return []

    scopes = list(root.traverse())
    # Maps id(scope) -> set of lowercase output column names, or None if unconstrained.
    scope_outputs: dict[int, set[str] | None] = {}
    # Maps id(scope) -> {lowercase alias: set of lowercase column names | None}.
    scope_source_cols: dict[int, dict[str, set[str] | None]] = {}
    unknown: list[str] = []

    # Pass 1 (bottom-up): resolve every scope's FROM/JOIN/CTE sources and output columns.
    for scope in scopes:
        sources: dict[str, set[str] | None] = {}
        for alias, source in scope.sources.items():
            alias_key = alias.lower()
            if isinstance(source, exp.Table):
                table_name = source.name
                table_key = table_name.lower()
                if table_key not in known:
                    unknown.append(table_name)
                    sources[alias_key] = None
                else:
                    sources[alias_key] = known[table_key]
            elif isinstance(source, Scope):
                sources[alias_key] = scope_outputs.get(id(source))
            else:
                sources[alias_key] = None
        scope_source_cols[id(scope)] = sources
        scope_outputs[id(scope)] = _projected_columns(scope, sources, scope_outputs)

    # Pass 2: validate columns once all enclosing scopes are populated (supports correlated subqueries).
    for scope in scopes:
        select_aliases = _select_aliases(scope)
        for column in scope.columns:
            # sqlglot's scope.columns includes unqualified columns bubbled up from child
            # subqueries as potential correlated refs; validate each column only in its
            # owning query (which already walks _accessible_scopes for correlations).
            if column.find_ancestor(exp.Query) is not scope.expression:
                continue
            if isinstance(column.this, exp.Star):
                if column.table and not any(
                    column.table.lower() in scope_source_cols.get(id(s), {})
                    for s in _accessible_scopes(scope)
                ):
                    unknown.append(column.table)
                continue
            _check_column(column, scope, scope_source_cols, select_aliases, unknown)

    return list(dict.fromkeys(unknown))


def _select_aliases(scope: Scope) -> set[str]:
    expr = scope.expression
    if not isinstance(expr, exp.Select):
        return set()
    aliases: set[str] = set()
    for item in expr.expressions:
        if isinstance(item, exp.Alias) and item.alias:
            aliases.add(item.alias.lower())
    return aliases


def _in_alias_clause(column: exp.Column, select_expr: exp.Expression) -> bool:
    """True when column sits inside GROUP BY, ORDER BY, or HAVING of `select_expr`."""
    node = column.parent
    while node is not None and node is not select_expr:
        if isinstance(node, (exp.Order, exp.Group, exp.Having)):
            return True
        node = node.parent
    return False


def _accessible_scopes(scope: Scope) -> list[Scope]:
    """Current scope plus any enclosing scopes reachable via subquery correlation."""
    chain = [scope]
    current = scope
    while current.parent is not None and (current.is_subquery or current.is_correlated_subquery):
        current = current.parent
        chain.append(current)
    return chain


def _check_column(
    column: exp.Column,
    scope: Scope,
    scope_source_cols: dict[int, dict[str, set[str] | None]],
    select_aliases: set[str],
    unknown: list[str],
) -> None:
    col_name = column.name
    col_key = col_name.lower()
    qualifier = column.table

    if qualifier:
        qual_key = qualifier.lower()
        for candidate_scope in _accessible_scopes(scope):
            sources = scope_source_cols.get(id(candidate_scope), {})
            if qual_key in sources:
                cols = sources[qual_key]
                if cols is not None and col_key not in cols:
                    unknown.append(f"{qualifier}.{col_name}")
                return
        # Qualifier matched no FROM/JOIN/CTE alias in this or any enclosing scope.
        unknown.append(qualifier)
        return

    # Unqualified column: SELECT aliases are valid in GROUP BY / ORDER BY / HAVING.
    if col_key in select_aliases and _in_alias_clause(column, scope.expression):
        return

    # Otherwise it must belong to a table/CTE actually present in FROM/JOIN scope.
    has_unconstrained = False
    for candidate_scope in _accessible_scopes(scope):
        sources = scope_source_cols.get(id(candidate_scope), {})
        for cols in sources.values():
            if cols is None:
                has_unconstrained = True
            elif col_key in cols:
                return
    if not has_unconstrained:
        unknown.append(col_name)


def _projected_columns(
    scope: Scope,
    sources: dict[str, set[str] | None],
    scope_outputs: dict[int, set[str] | None],
) -> set[str] | None:
    expr = scope.expression
    parent = expr.parent
    if isinstance(parent, exp.CTE):
        cte_alias = parent.args.get("alias")
        if isinstance(cte_alias, exp.TableAlias) and cte_alias.columns:
            return {col.name.lower() for col in cte_alias.columns if col.name}
    if scope.set_operation_scopes:
        return scope_outputs.get(id(scope.set_operation_scopes[0]))
    if not isinstance(expr, exp.Select):
        return None

    out: set[str] = set()
    for item in expr.expressions:
        if isinstance(item, exp.Star):
            for cols in sources.values():
                if cols is None:
                    return None
                out.update(cols)
        elif isinstance(item, exp.Column) and isinstance(item.this, exp.Star):
            qual_key = (item.table or "").lower()
            cols = sources.get(qual_key)
            if cols is None:
                return None
            out.update(cols)
        elif isinstance(item, exp.Alias) and item.alias:
            out.add(item.alias.lower())
        elif isinstance(item, exp.Column) and item.name:
            out.add(item.name.lower())
        elif item.alias_or_name:
            out.add(item.alias_or_name.lower())
    return out


def _strip_fence(raw: str) -> str:
    # Models wrap SQL in a markdown fence even under json_mode; strip it instead of
    # rejecting, otherwise every second answer costs a retry.
    text = raw.strip()
    if text.startswith("```"):
        _, _, text = text.partition("\n")
    if "```" in text:
        text = text.rsplit("```", 1)[0]
    # Trailing semicolons are noise, not a second statement: sqlglot drops the empty
    # ones anyway, so stripping them keeps the returned text equal to what parsed.
    return text.strip().rstrip(";").rstrip()


def _canonical_sql(raw: str) -> str:
    cleaned = _strip_fence(raw)
    if not cleaned:
        return ""
    try:
        expr = sqlglot.parse_one(cleaned, read=DIALECT)
    except ParseError:
        return " ".join(cleaned.lower().split())
    return expr.sql(dialect=DIALECT, normalize=True, comments=False).lower()


def extract_tables(raw: str, dump: Dump | None = None) -> tuple[str, ...]:
    """Best-effort canonical base table extraction for carry-over/retry grounding."""
    cleaned = _strip_fence(raw)
    if not cleaned:
        return ()
    try:
        tree = sqlglot.parse_one(cleaned, read=DIALECT)
    except ParseError:
        return ()
    if not isinstance(tree, exp.Query):
        return ()
    return _referenced_tables(tree, dump)


def _strip_projection_aliases(expr: exp.Expression) -> exp.Expression:
    """Clone AST and strip top-level/CTE SELECT projection aliases for structural comparison."""
    cloned = expr.copy()
    for select in cloned.find_all(exp.Select):
        new_exprs: list[exp.Expression] = []
        for item in select.expressions:
            if isinstance(item, exp.Alias):
                new_exprs.append(item.this)
            else:
                new_exprs.append(item)
        select.set("expressions", new_exprs)
    return cloned


def is_same_sql(sql_a: str, sql_b: str) -> bool:
    """Return True when two PostgreSQL statements normalize to the same AST."""
    ca = _canonical_sql(sql_a)
    cb = _canonical_sql(sql_b)
    return bool(ca) and ca == cb


def is_effectively_same_sql(sql_a: str, sql_b: str) -> bool:
    """Return True when two queries are AST-identical or differ only by SELECT aliases."""
    if is_same_sql(sql_a, sql_b):
        return True
    cleaned_a = _strip_fence(sql_a)
    cleaned_b = _strip_fence(sql_b)
    if not cleaned_a or not cleaned_b:
        return False
    try:
        tree_a = sqlglot.parse_one(cleaned_a, read=DIALECT)
        tree_b = sqlglot.parse_one(cleaned_b, read=DIALECT)
    except ParseError:
        return False
    norm_a = _strip_projection_aliases(tree_a).sql(
        dialect=DIALECT, normalize=True, comments=False
    ).lower()
    norm_b = _strip_projection_aliases(tree_b).sql(
        dialect=DIALECT, normalize=True, comments=False
    ).lower()
    return bool(norm_a) and norm_a == norm_b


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


def _is_time_series_eligible(tree: exp.Expression, dump: Dump | None) -> bool:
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


def _extract_metric_metadata(tree: exp.Expression) -> tuple[str, tuple[str, ...]]:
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
