"""Lightweight, zero-dependency language detection for locale='auto'."""

from __future__ import annotations

import re
from typing import Final

# Uniquely Turkish characters (not shared with German/French/Spanish).
_TR_UNIQUE_CHARS: Final = frozenset("ğĞşŞıİ")
_DE_UNIQUE_CHARS: Final = frozenset("ßäÄ")
_ES_UNIQUE_CHARS: Final = frozenset("ñÑ¿¡")

_ARABIC_RE: Final = re.compile(r"[\u0600-\u06FF]")
_CYRILLIC_RE: Final = re.compile(r"[\u0400-\u04FF]")
_KANA_RE: Final = re.compile(r"[\u3040-\u30FF]")
_HANGUL_RE: Final = re.compile(r"[\uAC00-\uD7AF]")
_CJK_RE: Final = re.compile(r"[\u4E00-\u9FFF]")

_WORD_RE: Final = re.compile(r"[^\W\d_]+", re.UNICODE)

_STOPWORDS: Final[dict[str, frozenset[str]]] = {
    "tr": frozenset(
        {
            "merhaba",
            "selam",
            "nasılsın",
            "nasilsin",
            "teşekkür",
            "tesekkur",
            "teşekkürler",
            "tesekkurler",
            "nedir",
            "kaç",
            "kac",
            "nasıl",
            "nasil",
            "neden",
            "niye",
            "hangi",
            "için",
            "icin",
            "göre",
            "gore",
            "satış",
            "satis",
            "satışları",
            "satislari",
            "satılan",
            "satilan",
            "sipariş",
            "siparis",
            "ürün",
            "urun",
            "ürünler",
            "urunler",
            "müşteri",
            "musteri",
            "ciro",
            "geçen",
            "gecen",
            "önceki",
            "onceki",
            "ay",
            "ayı",
            "ayi",
            "yıl",
            "yil",
            "yılı",
            "yili",
            "toplam",
            "en",
            "çok",
            "cok",
            "az",
            "ve",
            "ile",
            "bir",
            "bu",
            "bunu",
            "bunları",
            "bunlari",
            "peki",
            "özetle",
            "ozetle",
            "yorumla",
            "listele",
            "getir",
            "karşılaştır",
            "karsilastir",
            "ocak",
            "şubat",
            "subat",
            "mart",
            "nisan",
            "mayıs",
            "mayis",
            "haziran",
            "temmuz",
            "ağustos",
            "agustos",
            "eylül",
            "eylul",
            "ekim",
            "kasım",
            "kasim",
            "aralık",
            "aralik",
        }
    ),
    "en": frozenset(
        {
            "hello",
            "hi",
            "hey",
            "how",
            "are",
            "you",
            "what",
            "which",
            "why",
            "where",
            "when",
            "who",
            "the",
            "is",
            "was",
            "were",
            "can",
            "do",
            "does",
            "did",
            "top",
            "best",
            "show",
            "list",
            "get",
            "give",
            "total",
            "count",
            "many",
            "much",
            "sales",
            "revenue",
            "orders",
            "order",
            "products",
            "product",
            "customers",
            "customer",
            "last",
            "previous",
            "this",
            "month",
            "year",
            "about",
            "for",
            "from",
            "with",
            "by",
            "compare",
            "break",
            "breakdown",
            "summarize",
            "summary",
            "analyze",
            "please",
            "thanks",
            "thank",
            "january",
            "february",
            "march",
            "april",
            "june",
            "july",
            "august",
            "september",
            "october",
            "november",
            "december",
        }
    ),
    "de": frozenset(
        {
            "hallo",
            "guten",
            "danke",
            "bitte",
            "wie",
            "geht",
            "was",
            "welche",
            "warum",
            "wieso",
            "und",
            "der",
            "die",
            "das",
            "den",
            "dem",
            "ist",
            "sind",
            "für",
            "mit",
            "nach",
            "letzten",
            "monat",
            "jahr",
            "produkte",
            "umsatz",
            "bestellungen",
            "kunden",
            "verkäufe",
            "stadt",
            "zahlen",
        }
    ),
    "fr": frozenset(
        {
            "bonjour",
            "salut",
            "merci",
            "comment",
            "pourquoi",
            "quels",
            "quelles",
            "les",
            "des",
            "une",
            "pour",
            "dans",
            "avec",
            "par",
            "mois",
            "dernier",
            "année",
            "ventes",
            "produits",
            "commandes",
            "clients",
            "chiffre",
            "ville",
        }
    ),
    "es": frozenset(
        {
            "hola",
            "gracias",
            "como",
            "cómo",
            "qué",
            "cuáles",
            "cuales",
            "cuántos",
            "los",
            "las",
            "del",
            "para",
            "por",
            "con",
            "mes",
            "pasado",
            "año",
            "ventas",
            "productos",
            "pedidos",
            "clientes",
            "ciudad",
        }
    ),
}


def detect_language(text: str) -> str | None:
    """Return an ISO-639-1 language code when confidently detected, else None."""
    if not text or not text.strip():
        return None
    if _ARABIC_RE.search(text):
        return "ar"
    if _CYRILLIC_RE.search(text):
        return "ru"
    if _KANA_RE.search(text):
        return "ja"
    if _HANGUL_RE.search(text):
        return "ko"
    if _CJK_RE.search(text):
        return "zh"

    scores: dict[str, int] = {"tr": 0, "en": 0, "de": 0, "fr": 0, "es": 0}
    if any(ch in _TR_UNIQUE_CHARS for ch in text):
        scores["tr"] += 3
    if any(ch in _DE_UNIQUE_CHARS for ch in text):
        scores["de"] += 3
    if any(ch in _ES_UNIQUE_CHARS for ch in text):
        scores["es"] += 3

    words = [w.lower() for w in _WORD_RE.findall(text)]
    for word in words:
        for lang, vocab in _STOPWORDS.items():
            if word in vocab:
                scores[lang] += 1

    ranked = sorted(scores.items(), key=lambda kv: kv[1], reverse=True)
    top_lang, top_score = ranked[0]
    second_score = ranked[1][1]
    if top_score <= 0 or top_score == second_score:
        return None
    return top_lang
