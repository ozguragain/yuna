"""Prompt shape: KV-cache prefix ordering, relative dates, no hidden columns, verbatim question."""

from __future__ import annotations

import re
from datetime import date
from pathlib import Path

import pytest

from app.rag.glossary import load_glossary
from app.rag.prompt import (
    DEFAULT_LOCALE,
    LOCALE_NAMES,
    _SHARED_RULES,
    build_mention_messages,
    build_messages,
    prompt_version,
)
from app.rag.retriever import Retrieved, retrieve
from app.rag.schema import load_dump
from app.schemas import PreviousAttempt, PriorReport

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
    assert f"Write natural-language text in {language}." in system(dump, glossary, locale=locale)


def test_unknown_locale_falls_back_with_a_warning(dump, glossary, caplog):
    assert f"in {LOCALE_NAMES[DEFAULT_LOCALE]}." in system(dump, glossary, locale="zz")
    assert "unknown locale 'zz'" in caplog.text


def test_auto_locale_and_bcp47_tags_set_clean_language_instructions(dump, glossary):
    auto_sys = system(dump, glossary, locale="auto", question="Hello yuna how are you")
    assert "strictly in the same language as the user's latest message." in auto_sys
    assert "Write natural-language text in Turkish." not in auto_sys
    assert "The user's message is in English. Write reply/explanation ONLY in English." in auto_sys
    assert "NEVER reply in Turkish" in auto_sys

    auto_de = build_mention_messages(
        dump=dump,
        retrieved=_retrieved(),
        glossary=glossary,
        message="Hallo Yuna, wie geht es dir?",
        locale="auto",
        reference_date=date(2025, 9, 30),
    )[0]["content"]
    assert "The user's message is in German. Write reply/explanation ONLY in German." in auto_de
    # Language lock sits at the very end of the system prompt for maximum recency.
    assert auto_de.index("Strict mention guardrails:") < auto_de.index("Language lock (MANDATORY):")

    auto_tr = build_mention_messages(
        dump=dump,
        retrieved=_retrieved(),
        glossary=glossary,
        message="Merhaba Yuna nasılsın?",
        locale="auto",
        reference_date=date(2025, 9, 30),
    )[0]["content"]
    assert "The user's message is in Turkish." in auto_tr

    en_us = system(dump, glossary, locale="en-US")
    assert "Write natural-language text in English." in en_us
    de_de = system(dump, glossary, locale="de-DE")
    assert "Write natural-language text in German." in de_de


def test_locale_does_not_touch_the_rules(dump, glossary):
    def rules(text: str) -> list[str]:
        return [line for line in text.splitlines() if re.match(r"\d+\.", line)]

    tr_text = system(dump, glossary, locale="tr")
    en_text = system(dump, glossary, locale="en")
    assert rules(tr_text) == rules(en_text)
    assert '"reason": "OUT_OF_SCOPE"' in tr_text
    assert "Never invent a default or fallback query" in tr_text


def test_kv_cache_block_order_static_prefix_before_dynamic_suffix(dump, glossary):
    doc = "Q: Kaç sipariş var?\nSQL:\nSELECT count(*) FROM orders"
    text = system(
        dump,
        glossary,
        retrieved=_retrieved(
            tables=["orders", "customers", "order_items"],
            glossary=["aktif müşteri"],
            examples=["ex_0001"],
            example_docs=(doc,),
        ),
        reference_date=date(2025, 9, 30),
        previous_attempt=PreviousAttempt(sql="SELECT bad FROM orders", error="unknown column"),
    )

    # Static prefix: shared rules -> language -> glossary -> alphabetical tables -> date hints
    # Dynamic suffix: Today -> mode rules -> reply shapes -> Examples -> Previous attempt
    positions = [
        text.index("Rules:"),
        text.index("Write natural-language text in Turkish."),
        text.index("Business glossary terms:"),
        text.index("Schema: 3 of 4 tables."),
        text.index("customers —"),
        text.index("order_items —"),
        text.index("orders —"),
        text.index("order_items has no date column; filter dates on orders."),
        text.index("Today is 2025-09-30 (Europe/Istanbul)."),
        text.index("Mode rules (/query"),
        text.index("Reply shapes:"),
        text.index("Examples:"),
        text.index("Previous attempt:"),
    ]
    assert positions == sorted(positions)


def test_generate_and_mention_share_byte_identical_static_prefix(dump, glossary):
    ret = _retrieved(
        tables=["orders", "customers", "order_items"],
        glossary=["aktif müşteri"],
        examples=["ex_0001"],
        example_docs=("Q: Kaç sipariş var?\nSQL:\nSELECT COUNT(*) FROM orders",),
    )
    gen_sys = build_messages(
        dump=dump,
        retrieved=ret,
        glossary=glossary,
        question="Toplam sipariş?",
        locale="tr",
        previous_attempt=None,
        reference_date=date(2025, 9, 30),
    )[0]["content"]
    men_sys = build_mention_messages(
        dump=dump,
        retrieved=ret,
        glossary=glossary,
        message="Hangi tablolar var?",
        locale="tr",
        prior_report=PriorReport(
            question="En çok satan 5 ürün?",
            sql="SELECT id FROM orders LIMIT 5",
            explanation="İlk 5 sipariş",
            columns=["id"],
            row_count=5,
        ),
        reference_date=date(2025, 9, 30),
    )[0]["content"]

    marker = "Today is "
    gen_prefix = gen_sys[: gen_sys.index(marker)]
    men_prefix = men_sys[: men_sys.index(marker)]
    assert gen_prefix == men_prefix
    assert len(gen_prefix) > 0


def test_shared_prefix_has_zero_mode_rule_leakage(dump, glossary):
    forbidden = (
        "can_answer",
        "OUT_OF_SCOPE",
        "SCHEMA_MISSING",
        "meta_chat",
        "sql_query",
        "analyze_result",
        "intent",
        "active voice",
        "max 1 comma",
        "Schema privacy",
        "Connection boundary",
        "No unprompted intro",
        "Elbette",
        "hariç tuttum",
    )
    for token in forbidden:
        assert token not in _SHARED_RULES

    gen_sys = system(dump, glossary, reference_date=date(2025, 9, 30))
    prefix = gen_sys[: gen_sys.index("Today is ")]
    for token in forbidden:
        assert token not in prefix


def test_prior_report_only_appears_in_dynamic_suffix(dump, glossary):
    ret = _retrieved(tables=["orders", "customers"])
    without = build_mention_messages(
        dump=dump,
        retrieved=ret,
        glossary=glossary,
        message="Kaç müşteri var?",
        locale="tr",
        prior_report=None,
        reference_date=date(2025, 9, 30),
    )[0]["content"]
    with_prior = build_mention_messages(
        dump=dump,
        retrieved=ret,
        glossary=glossary,
        message="Bunu ilk 3 ile sınırla",
        locale="tr",
        prior_report=PriorReport(
            question="En çok satan ürünler?",
            sql="SELECT id FROM orders",
            explanation="Siparişleri listeler.",
            columns=["id"],
            row_count=12,
        ),
        reference_date=date(2025, 9, 30),
    )[0]["content"]

    assert "Prior published report in this thread" not in without
    assert without[: without.index("Today is ")] == with_prior[: with_prior.index("Today is ")]
    assert with_prior.index("Today is ") < with_prior.index("Reply shapes:") < with_prior.index(
        "Prior published report in this thread"
    )
    assert "Row count: 12" in with_prior
    assert "Columns: id" in with_prior


def test_mention_mode_rules_enforce_business_language_and_refuse_schema_dumps(dump, glossary):
    men_sys = build_mention_messages(
        dump=dump,
        retrieved=_retrieved(),
        glossary=glossary,
        message="Neler yapabilirsin?",
        locale="tr",
        prior_report=PriorReport(
            question="En çok satan ürünler?",
            sql="SELECT id FROM orders",
            explanation="Siparişler",
            columns=["id"],
            row_count=5,
        ),
        reference_date=date(2025, 9, 30),
    )[0]["content"]
    suffix = men_sys[men_sys.index("Today is ") :]
    for expected in (
        "Communication style (reply & explanation)",
        "active voice",
        "max 1 comma each; 2-3 sentences max in meta_chat",
        "Drop filler openings and adverbs",
        "Frame positively",
        "Never sacrifice critical accuracy",
        "Strict mention guardrails:",
        "Connection boundary: you CANNOT connect to new databases or data warehouses",
        'No unprompted intro: do NOT start with "Merhaba! Ben Yuna"',
        "Schema privacy: NEVER write raw snake_case table or column names",
        "Politely refuse bulk schema dump requests",
        "give 2 concrete natural-language questions",
        "thread follow-ups work via @Yuna",
    ):
        assert expected in suffix
    # Guardrails must sit at the very end of the dynamic suffix for small-model recency.
    assert suffix.index("Prior published report in this thread") < suffix.index("Strict mention guardrails:")

    sql_sys = system(dump, glossary, reference_date=date(2025, 9, 30))
    sql_suffix = sql_sys[sql_sys.index("Today is ") :]
    assert "Style for explanation: write one short active-voice sentence" in sql_suffix


def test_reference_date_defaults_to_istanbul_today(dump, glossary):
    text = system(dump, glossary)
    assert re.search(r"Today is \d{4}-\d{2}-\d{2} \(Europe/Istanbul\)\.", text)


def test_prompt_version_is_deterministic_and_tracks_sql_hints(glossary):
    v_off = prompt_version(glossary, glossary_sql_hints=False)
    v_off_again = prompt_version(glossary, glossary_sql_hints=False)
    v_on = prompt_version(glossary, glossary_sql_hints=True)

    assert len(v_off) == 12
    assert v_off == v_off_again
    assert v_off != v_on


def test_rules_include_simple_count_and_redaction_calibration(dump, glossary):
    text = system(dump, glossary)
    assert "COUNT(*)" in text
    assert "[REDACTED_*]" in text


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


def test_glossary_terms_carry_their_definition_and_optional_sql_hint(dump, glossary):
    text = system(dump, glossary, retrieved=_retrieved(glossary=["aktif müşteri"]))
    assert "- aktif müşteri: Son 12 ayda en az bir siparişi olan müşteri." in text
    # Aliases are for humans; the prompt shows the canonical term only.
    assert "çalışan müşteri" not in text
    assert "SQL hint:" not in text

    from app.rag.glossary import Glossary, Term

    hinted = Glossary(
        terms=(
            Term(
                term="ciro",
                definition="İptal edilmeyen sipariş tutarları.",
                sql_hint="WHERE o.status <> 'cancelled'",
            ),
        )
    )
    text_off = system(
        dump, hinted, retrieved=_retrieved(glossary=["ciro"]), glossary_sql_hints=False
    )
    text_on = system(
        dump, hinted, retrieved=_retrieved(glossary=["ciro"]), glossary_sql_hints=True
    )
    assert "SQL hint:" not in text_off
    assert "(SQL hint: WHERE o.status <> 'cancelled')" in text_on


def test_examples_are_shown_verbatim_after_the_glossary(dump, glossary):
    doc = "Q: Kaç sipariş var?\nSQL:\nSELECT count(*) FROM orders"
    text = system(
        dump,
        glossary,
        retrieved=_retrieved(glossary=["aktif müşteri"], examples=["ex_0001"], example_docs=(doc,)),
    )
    assert doc in text
    assert text.index("Business glossary terms") < text.index("Examples:")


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
