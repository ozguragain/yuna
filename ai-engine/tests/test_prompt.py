"""Prompt shape (WEEK2.md Day 3): no hidden columns, verbatim question, locale scope."""

from __future__ import annotations

import re

import pytest

from app.rag.prompt import DEFAULT_LOCALE, LOCALE_NAMES, build_messages, load_schema
from app.schemas import PreviousAttempt

HIDDEN_COLUMNS = ("city", "contact_email", "email", "national_id", "phone", "salary")


def _messages(**kwargs):
    kwargs.setdefault("schema", load_schema())
    kwargs.setdefault("question", "Haziran 2025'te en çok satan 5 ürün?")
    kwargs.setdefault("locale", DEFAULT_LOCALE)
    kwargs.setdefault("previous_attempt", None)
    return build_messages(**kwargs)


def test_two_messages_system_then_user():
    assert [message["role"] for message in _messages()] == ["system", "user"]


def test_question_is_never_translated():
    question = "Mart 2025'te iade oranı en yüksek kategori?"
    assert _messages(question=question)[1] == {"role": "user", "content": question}


@pytest.mark.parametrize("locale", sorted(LOCALE_NAMES))
def test_hidden_columns_never_reach_the_prompt(locale):
    system = _messages(locale=locale)[0]["content"]
    leaked = [
        name
        for name in HIDDEN_COLUMNS
        if re.search(rf"(?<![A-Za-z0-9_]){name}(?![A-Za-z0-9_])", system)
    ]
    assert leaked == []


@pytest.mark.parametrize(("locale", "language"), sorted(LOCALE_NAMES.items()))
def test_locale_sets_explanation_language(locale, language):
    assert f"Write `explanation` in {language}." in _messages(locale=locale)[0]["content"]


def test_unknown_locale_falls_back_with_a_warning(caplog):
    system = _messages(locale="de")[0]["content"]
    assert f"in {LOCALE_NAMES[DEFAULT_LOCALE]}." in system
    assert "unknown locale 'de'" in caplog.text


def test_locale_does_not_touch_the_rules():
    rules = [
        line
        for line in _messages(locale="tr")[0]["content"].splitlines()
        if line[:2] in {"1.", "2.", "3.", "4.", "5.", "6."}
    ]
    assert rules == [
        line
        for line in _messages(locale="en")[0]["content"].splitlines()
        if line[:2] in {"1.", "2.", "3.", "4.", "5.", "6."}
    ]


def test_previous_attempt_only_appears_when_given():
    assert "Previous attempt:" not in _messages()[0]["content"]

    system = _messages(
        previous_attempt=PreviousAttempt(
            sql="SELECT nope FROM orders", error='column "nope" does not exist'
        )
    )[0]["content"]
    assert "SQL: SELECT nope FROM orders" in system
    assert 'Error: column "nope" does not exist' in system


def test_schema_is_the_injected_text():
    system = _messages(schema="## tiny (1 columns)\n- id (integer, PK)")[0]["content"]
    assert "## tiny (1 columns)" in system


def test_prompt_fits_the_development_context_window():
    # Ollama defaults to 4096 tokens of context; the prompt plus max_tokens must fit.
    system = _messages()[0]["content"]
    assert len(system) // 4 + 1024 < 4096
