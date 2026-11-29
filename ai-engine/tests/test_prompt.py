"""Prompt shape: no hidden columns, verbatim question, blocks in order."""

from __future__ import annotations

import re
from pathlib import Path

import pytest

from app.rag.glossary import load_glossary
from app.rag.prompt import DEFAULT_LOCALE, LOCALE_NAMES, build_messages
from app.rag.retriever import Retrieved, retrieve
from app.rag.schema import load_dump
from app.schemas import PreviousAttempt

FIXTURES = Path(__file__).with_name("fixtures")
HIDDEN_COLUMNS = ("city", "contact_email", "email", "national_id", "phone", "salary")


@pytest.fixture
def dump():
    return load_dump(FIXTURES / "schema_dump.json")


@pytest.fixture
def glossary():
    return load_glossary(FIXTURES / "glossary.yaml")


def _retrieved(**kwargs) -> Retrieved:
    values = {"tables": ["orders", "customers"], "glossary": [], "examples": []}
    values.update(kwargs)
    return Retrieved(**values)


def _messages(dump, glossary, **kwargs):
    kwargs.setdefault("retrieved", _retrieved())
    kwargs.setdefault("question", "Haziran 2025'te en çok satan 5 ürün?")
    kwargs.setdefault("locale", DEFAULT_LOCALE)
    kwargs.setdefault("previous_attempt", None)
    return build_messages(dump=dump, glossary=glossary, **kwargs)


def system(dump, glossary, **kwargs) -> str:
    return _messages(dump, glossary, **kwargs)[0]["content"]


def test_two_messages_system_then_user(dump, glossary):
    assert [message["role"] for message in _messages(dump, glossary)] == ["system", "user"]


def test_question_is_never_translated(dump, glossary):
    question = "Mart 2025'te iade oranı en yüksek kategori?"
    assert _messages(dump, glossary, question=question)[1] == {"role": "user", "content": question}


@pytest.mark.parametrize("locale", sorted(LOCALE_NAMES))
def test_hidden_columns_never_reach_the_prompt(dump, glossary, locale):
    text = system(dump, glossary, locale=locale)
    leaked = [
        name
        for name in HIDDEN_COLUMNS
        if re.search(rf"(?<![A-Za-z0-9_]){name}(?![A-Za-z0-9_])", text)
    ]
    assert leaked == []


@pytest.mark.parametrize(("locale", "language"), sorted(LOCALE_NAMES.items()))
def test_locale_sets_explanation_language(dump, glossary, locale, language):
    assert f"Write `explanation` in {language}." in system(dump, glossary, locale=locale)


def test_unknown_locale_falls_back_with_a_warning(dump, glossary, caplog):
    assert f"in {LOCALE_NAMES[DEFAULT_LOCALE]}." in system(dump, glossary, locale="de")
    assert "unknown locale 'de'" in caplog.text


def test_locale_does_not_touch_the_rules(dump, glossary):
    def rules(text: str) -> list[str]:
        return [line for line in text.splitlines() if line[:2] in {"1.", "2.", "3.", "4.", "5.", "6."}]

    assert rules(system(dump, glossary, locale="tr")) == rules(system(dump, glossary, locale="en"))


def test_previous_attempt_only_appears_when_given(dump, glossary):
    assert "Previous attempt:" not in system(dump, glossary)

    text = system(
        dump,
        glossary,
        previous_attempt=PreviousAttempt(
            sql="SELECT nope FROM orders", error='column "nope" does not exist'
        ),
    )
    assert "SQL: SELECT nope FROM orders" in text
    assert 'Error: column "nope" does not exist' in text


def test_only_the_retrieved_tables_are_rendered(dump, glossary):
    text = system(dump, glossary, retrieved=_retrieved(tables=["orders"]))
    assert "orders — Siparişler" in text
    assert "products —" not in text
    assert "Schema: 1 of 4 tables" in text


def test_the_table_count_is_derived_from_the_dump(dump, glossary):
    text = system(dump, glossary, retrieved=_retrieved(tables=[t.name for t in dump.tables]))
    assert f"Schema: {len(dump.tables)} of {len(dump.tables)} tables" in text


def test_a_table_without_a_date_column_points_at_its_parent(dump, glossary):
    text = system(dump, glossary, retrieved=_retrieved(tables=["order_items", "orders"]))
    assert "order_items has no date column; filter dates on orders." in text


def test_no_hint_when_the_table_has_its_own_date(dump, glossary):
    assert "has no date column" not in system(dump, glossary, retrieved=_retrieved(tables=["orders"]))


def test_glossary_terms_carry_their_definition(dump, glossary):
    text = system(dump, glossary, retrieved=_retrieved(glossary=["aktif müşteri"]))
    assert "- aktif müşteri: Son 12 ayda en az bir siparişi olan müşteri." in text
    # Aliases are for humans; the prompt shows the canonical term only.
    assert "çalışan müşteri" not in text


def test_examples_are_shown_verbatim_after_the_glossary(dump, glossary):
    doc = "Q: Kaç sipariş var?\nSQL:\nSELECT count(*) FROM orders"
    text = system(
        dump,
        glossary,
        retrieved=_retrieved(glossary=["aktif müşteri"], examples=["ex_0001"], example_docs=(doc,)),
    )
    assert doc in text
    assert text.index("Turkish business terms") < text.index("Examples:")


def test_the_flat_prompt_fits_the_development_context_window(dump, glossary):
    # Ollama defaults to 4096 tokens of context; the prompt plus max_tokens must fit.
    text = system(
        dump,
        glossary,
        retrieved=retrieve(
            "x", mode="flat", top_k_examples=0, dump=dump, settings=_settings()
        ),
    )
    assert len(text) // 4 + 1024 < 4096


def _settings():
    from app.config import Settings

    return Settings(ai_internal_token="t" * 32, llm_mode="fake")
