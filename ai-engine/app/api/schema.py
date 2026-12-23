"""Read-only schema catalog and fingerprint endpoint (GET /v1/schema).

Serves only the in-memory schema_dump.json catalog and glossary term count loaded
at boot; never connects to PostgreSQL or triggers ingest hot-reload.
"""

from __future__ import annotations

from fastapi import APIRouter, Depends, Request

from app.api.deps import require_internal_token
from app.schemas import (
    SchemaColumnInfo,
    SchemaForeignKey,
    SchemaResponse,
    SchemaSourceInfo,
    SchemaTableInfo,
)

router = APIRouter()


@router.get("/v1/schema", response_model=SchemaResponse)
def get_schema(
    request: Request,
    _: None = Depends(require_internal_token),
) -> SchemaResponse:
    dump = request.app.state.dump
    glossary = getattr(request.app.state, "glossary", ())
    settings = request.app.state.settings

    tables: list[SchemaTableInfo] = []
    column_count = 0
    for table in dump.tables:
        cols: list[SchemaColumnInfo] = []
        for col in table.columns:
            fk = (
                SchemaForeignKey(table=col.fk.table, column=col.fk.column)
                if col.fk is not None
                else None
            )
            cols.append(
                SchemaColumnInfo(
                    name=col.name,
                    type=col.type,
                    nullable=col.nullable,
                    pk=col.pk,
                    fk=fk,
                    comment=col.comment,
                )
            )
        column_count += len(cols)
        tables.append(SchemaTableInfo(name=table.name, comment=table.comment, columns=cols))

    return SchemaResponse(
        version=dump.version,
        generated_at=dump.generated_at,
        source=SchemaSourceInfo(
            database=dump.source.database,
            schema_name=dump.source.schema_name,
            tool=dump.source.tool,
        ),
        fingerprint=dump.fingerprint,
        retrieval_mode=settings.retrieval_mode,
        table_count=len(tables),
        column_count=column_count,
        glossary_terms_count=len(glossary),
        tables=tables,
    )
