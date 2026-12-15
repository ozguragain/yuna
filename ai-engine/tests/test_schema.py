"""The dump contract: what `schemadump` must produce for the engine to boot."""

from __future__ import annotations

import json
from pathlib import Path
from typing import Any

import pytest
from fastapi.testclient import TestClient

from app.config import get_settings
from app.main import app
from app.rag.schema import Dump, DumpError, load_dump


def _dump(**overrides: Any) -> dict[str, Any]:
    base: dict[str, Any] = {
        "version": 1,
        "generated_at": "2026-11-16T09:00:00Z",
        "source": {"database": "company", "schema": "ai", "tool": "schemadump"},
        "fingerprint": "sha256:" + "0" * 64,
        "tables": [
            {
                "name": "customers",
                "comment": "Müşteriler",
                "columns": [{"name": "id", "type": "integer", "nullable": False, "pk": True}],
            },
            {
                "name": "orders",
                "comment": "Siparişler",
                "columns": [
                    {"name": "id", "type": "integer", "nullable": False, "pk": True},
                    {
                        "name": "customer_id",
                        "type": "integer",
                        "nullable": False,
                        "fk": {"table": "customers", "column": "id"},
                        "comment": "Siparişi veren",
                    },
                ],
            },
        ],
    }
    return base | overrides


def _write(tmp_path: Path, payload: dict[str, Any]) -> Path:
    path = tmp_path / "schema_dump.json"
    path.write_text(json.dumps(payload))
    return path


def test_loads_a_well_formed_dump(tmp_path: Path) -> None:
    dump = load_dump(_write(tmp_path, _dump()))

    assert dump.source.schema_name == "ai"
    assert [t.name for t in dump.tables] == ["customers", "orders"]
    assert dump.table("orders").column("customer_id").fk.table == "customers"
    assert dump.table("orders").column("id").fk is None


def test_rejects_an_unknown_contract_version(tmp_path: Path) -> None:
    # A producer change without a version bump is the failure this catches.
    with pytest.raises(DumpError, match="version: 2"):
        load_dump(_write(tmp_path, _dump(version=2)))


def test_rejects_a_field_the_engine_does_not_know(tmp_path: Path) -> None:
    payload = _dump()
    payload["tables"][0]["has_date"] = True

    with pytest.raises(DumpError, match="has_date"):
        load_dump(_write(tmp_path, payload))


def test_rejects_an_fk_pointing_outside_the_dump(tmp_path: Path) -> None:
    payload = _dump()
    payload["tables"][1]["columns"][1]["fk"] = {"table": "invoices", "column": "id"}

    with pytest.raises(DumpError, match="fk target invoices is not in the dump"):
        load_dump(_write(tmp_path, payload))


def test_rejects_duplicate_tables(tmp_path: Path) -> None:
    payload = _dump()
    payload["tables"].append(payload["tables"][0])

    with pytest.raises(DumpError, match=r"duplicate names \['customers'\]"):
        load_dump(_write(tmp_path, payload))


def test_missing_file_names_the_command_that_writes_it(tmp_path: Path) -> None:
    with pytest.raises(DumpError, match="make dump-schema"):
        load_dump(tmp_path / "absent.json")


def test_validates_without_touching_the_filesystem() -> None:
    dump = Dump.model_validate(_dump())

    assert dump.table("missing") is None


def test_boot_fails_when_the_dump_is_missing(
    monkeypatch: pytest.MonkeyPatch, tmp_path: Path
) -> None:
    monkeypatch.setenv("LLM_MODE", "fake")
    monkeypatch.setenv("AI_INTERNAL_TOKEN", "t" * 32)
    monkeypatch.setenv("DUMP_PATH", str(tmp_path / "absent.json"))
    get_settings.cache_clear()

    try:
        with pytest.raises(DumpError, match="make dump-schema"):
            with TestClient(app):
                pass
    finally:
        get_settings.cache_clear()


def test_wire_contract_week8_error_codes_and_defaults() -> None:
    from app.schemas import ERROR_STATUS, GenerateResponse, ModelInfo, UserContext

    assert ERROR_STATUS["OUT_OF_SCOPE"] == 422
    assert ERROR_STATUS["NOT_FOUND"] == 404

    ctx = UserContext()
    assert ctx.locale == "tr"
    assert ctx.role == "member"
    assert UserContext(role="analyst").role == "analyst"

    resp = GenerateResponse(
        request_id="req_123456",
        sql="SELECT 1",
        model=ModelInfo(provider="fake", name="fake"),
        latency_ms=1,
    )
    assert resp.sql_tables == []
