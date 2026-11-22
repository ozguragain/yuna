package main

import (
	"context"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	sourceSchema = "ai"
	sourceTool   = "schemadump"
)

// viewsQuery resolves each view to the single base relation it reads.
//
// Table and column comments live on the base tables: PostgreSQL does not copy
// them to a view, so obj_description/col_description on the view return NULL.
// pg_depend has one row per referenced column, so the base relation repeats;
// count(DISTINCT) is what detects a view that reads more than one table.
const viewsQuery = `
SELECT vc.relname, min(coalesce(obj_description(d.refobjid), '')), count(DISTINCT d.refobjid)
FROM pg_class vc
JOIN pg_namespace vn ON vn.oid = vc.relnamespace
JOIN pg_rewrite rw ON rw.ev_class = vc.oid
JOIN pg_depend d ON d.objid = rw.oid
    AND d.classid = 'pg_rewrite'::regclass
    AND d.refclassid = 'pg_class'::regclass
JOIN pg_class bc ON bc.oid = d.refobjid AND bc.relkind = 'r'
WHERE vn.nspname = $1 AND vc.relkind = 'v' AND d.refobjid <> vc.oid
GROUP BY vc.relname
ORDER BY vc.relname`

// columnsQuery uses the view's own column list (it is the API surface, and
// projections hide sensitive columns) but takes nullability, comments and the
// primary key from the base column of the same name.
const columnsQuery = `
WITH v AS (
    SELECT vc.oid AS view_oid, d.refobjid AS base_oid,
           row_number() OVER (PARTITION BY vc.oid ORDER BY bc.oid) AS rn
    FROM pg_class vc
    JOIN pg_namespace vn ON vn.oid = vc.relnamespace
    JOIN pg_rewrite rw ON rw.ev_class = vc.oid
    JOIN pg_depend d ON d.objid = rw.oid
        AND d.classid = 'pg_rewrite'::regclass
        AND d.refclassid = 'pg_class'::regclass
    JOIN pg_class bc ON bc.oid = d.refobjid AND bc.relkind = 'r'
    WHERE vn.nspname = $1 AND vc.relkind = 'v' AND d.refobjid <> vc.oid
)
SELECT c.relname, va.attname, format_type(va.atttypid, va.atttypmod),
       coalesce(not ba.attnotnull, true),
       coalesce(col_description(v.base_oid, ba.attnum), ''),
       coalesce((SELECT true FROM pg_constraint con
                 WHERE con.conrelid = v.base_oid AND con.contype = 'p'
                   AND ba.attnum = ANY (con.conkey)), false)
FROM v
JOIN pg_class c ON c.oid = v.view_oid
JOIN pg_attribute va ON va.attrelid = v.view_oid AND va.attnum > 0 AND NOT va.attisdropped
LEFT JOIN pg_attribute ba ON ba.attrelid = v.base_oid AND ba.attname = va.attname AND ba.attnum > 0
WHERE v.rn = 1
ORDER BY c.relname, va.attnum`

// fkQuery reads constraints from the base tables, because a view carries none.
const fkQuery = `
SELECT src.relname, sa.attname, tgt.relname, ta.attname
FROM pg_constraint con
JOIN pg_class src ON src.oid = con.conrelid
JOIN pg_class tgt ON tgt.oid = con.confrelid
JOIN LATERAL unnest(con.conkey) WITH ORDINALITY AS k(attnum, ord) ON true
JOIN LATERAL unnest(con.confkey) WITH ORDINALITY AS f(attnum, ord) ON f.ord = k.ord
JOIN pg_attribute sa ON sa.attrelid = src.oid AND sa.attnum = k.attnum
JOIN pg_attribute ta ON ta.attrelid = tgt.oid AND ta.attnum = f.attnum
WHERE con.contype = 'f'
ORDER BY 1, 2`

type catalog struct {
	Database string
	Tables   []table
}

func readCatalog(ctx context.Context, pool *pgxpool.Pool, database, schema string) (catalog, error) {
	comments, err := viewComments(ctx, pool, schema)
	if err != nil {
		return catalog{}, err
	}
	tables, err := columns(ctx, pool, schema, comments)
	if err != nil {
		return catalog{}, err
	}
	if err := foreignKeys(ctx, pool, tables); err != nil {
		return catalog{}, err
	}
	return catalog{Database: database, Tables: tables}, nil
}

func viewComments(ctx context.Context, pool *pgxpool.Pool, schema string) (map[string]string, error) {
	rows, err := pool.Query(ctx, viewsQuery, schema)
	if err != nil {
		return nil, fmt.Errorf("views: %w", err)
	}
	defer rows.Close()

	comments := make(map[string]string)
	for rows.Next() {
		var name, comment string
		var bases int
		if err := rows.Scan(&name, &comment, &bases); err != nil {
			return nil, fmt.Errorf("views: %w", err)
		}
		if bases != 1 {
			return nil, fmt.Errorf("%s.%s: reads %d base relations, want 1", schema, name, bases)
		}
		comments[name] = comment
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("views: %w", err)
	}
	if len(comments) == 0 {
		return nil, fmt.Errorf("%s: no views found", schema)
	}
	return comments, nil
}

func columns(ctx context.Context, pool *pgxpool.Pool, schema string, comments map[string]string) ([]table, error) {
	rows, err := pool.Query(ctx, columnsQuery, schema)
	if err != nil {
		return nil, fmt.Errorf("columns: %w", err)
	}
	defer rows.Close()

	var tables []table
	for rows.Next() {
		var tableName, colName, colType, comment string
		var nullable, pk bool
		if err := rows.Scan(&tableName, &colName, &colType, &nullable, &comment, &pk); err != nil {
			return nil, fmt.Errorf("columns: %w", err)
		}
		if n := len(tables); n == 0 || tables[n-1].Name != tableName {
			tables = append(tables, table{Name: tableName, Comment: comments[tableName]})
		}
		last := &tables[len(tables)-1]
		last.Columns = append(last.Columns, column{
			Name: colName, Type: colType, Nullable: nullable, PK: pk, Comment: comment,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("columns: %w", err)
	}
	if len(tables) != len(comments) {
		// A view without columns means the column query dropped it silently.
		return nil, fmt.Errorf("columns: %d tables with columns, %d views", len(tables), len(comments))
	}
	return tables, nil
}

func foreignKeys(ctx context.Context, pool *pgxpool.Pool, tables []table) error {
	rows, err := pool.Query(ctx, fkQuery)
	if err != nil {
		return fmt.Errorf("fks: %w", err)
	}
	defer rows.Close()

	byName := make(map[string]*table, len(tables))
	for i := range tables {
		byName[tables[i].Name] = &tables[i]
	}
	for rows.Next() {
		var srcTable, srcColumn, dstTable, dstColumn string
		if err := rows.Scan(&srcTable, &srcColumn, &dstTable, &dstColumn); err != nil {
			return fmt.Errorf("fks: %w", err)
		}
		src, dst := byName[srcTable], byName[dstTable]
		// Either side can be outside the dump: the type would promise a join the
		// prompt cannot show.
		if src == nil || dst == nil {
			continue
		}
		i := slices.IndexFunc(src.Columns, func(c column) bool { return c.Name == srcColumn })
		if i < 0 || !slices.ContainsFunc(dst.Columns, func(c column) bool { return c.Name == dstColumn }) {
			continue
		}
		src.Columns[i].FK = &foreignKey{Table: dstTable, Column: dstColumn}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("fks: %w", err)
	}
	return nil
}
