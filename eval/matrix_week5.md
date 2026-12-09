# Week 5 Evaluation Matrix — Execution Accuracy, KV/Prefix Cache, Thinking & Scale Crossover

**Ölçüm tarihi:** 2026-12-09  
**Cetvel:** 50 soruluk [eval/golden_set.yaml](golden_set.yaml) (41 cevaplanabilir `expected.sql` + `expected.tables`, 9 `reject`; `pii_input`, `relative_date`, `simple_count`, `sensitive`, `ambiguity`, `join`, `aggregation`, `filter`, `date_range` kovaları).  
**Çalıştırma hattı:** [eval/run_eval.py](run_eval.py) — hem altın SQL (`cmd/ask -sql`) hem üretilen SQL (`cmd/ask -q`) Go `orchestrator` üzerinden `ai_readonly` rolüyle PostgreSQL'de yürütülür; Python veritabanına bağlanmaz.  
**Sabit deney koşulları:** `REFERENCE_DATE=2025-09-30` (fixture aralığı `2025-01-01..2025-09-30`), `SQL_GUARD_IDENTIFIERS=enforce`, `PII_MASK_MODE=redact`, `LLM_MAX_TOKENS=1024`, doğrudan tek sağlayıcı (provider pinning: harici uç NVIDIA NIM `https://integrate.api.nvidia.com/v1`, yerel uç Ollama `http://host.docker.internal:11434/v1`).

Tüm ham `.jsonl` çıktıları [eval/runs/](runs/) altında arşivlenmiştir (21 koşum: 2 Hafta 4 baz + 10 adet 14-tablo + 9 adet 56-tablo Holding DWH).

---

## 1. Öncesi / Sonrası Tablosu — Ölçek A (14 Tablo / 74 Kolon)

| Koşum (`eval/runs/*.jsonl`) | Model / Kol | `prompt_version` | Overall EX | Answerable EX | Recall@k | Reject P/R | Cold #1 / Warm p50 / p95 (ms) | Prompt / Cached Tokens | Cold / Warm / All Cache | AST Retry |
| --- | --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| `baseline_week4_external` | Nemotron / `ddl+glossary` (W4) | `-` | 31/50 (**62.0%**) | 22/41 (53.7%) | 37/38 (97.4%) | 75.0 / 100.0 | 2088 / 1035 / 1991 | n/a | n/a | 0 |
| `week5_ext_flat` | Nemotron / `flat` (`think=off`) | `ab52168d2cc6` | 33/50 (66.0%) | 25/41 (61.0%) | 39/39 (100%) | 80.0 / 88.9 | 2452 / 988 / 2489 | 85 714 / 81 728 | 0.0% / 97.7% / 95.3% | 2 |
| `week5_ext_ddl` | Nemotron / `ddl` (`think=off`) | `ab52168d2cc6` | 37/50 (74.0%) | 28/41 (68.3%) | 38/38 (100%) | 75.0 / 100.0 | 1767 / **896** / 2449 | 50 533 / 33 920 | 36.4% / 67.9% / 67.1% | 1 |
| `week5_ext_ddl_glossary` | Nemotron / `ddl+glossary` (`think=off`) | `ab52168d2cc6` | 40/50 (80.0%) | 31/41 (75.6%) | 41/41 (100%) | **100.0 / 100.0** | 2025 / 988 / 2143 | 56 137 / 50 048 | 95.8% / 89.0% / 89.1% | 1 |
| `week5_ext_ddl_glossary_hints` | Nemotron / `ddl+glossary` + `SQL_HINTS` | `a8ee3fadbd3a` | 39/50 (78.0%) | 30/41 (73.2%) | 40/40 (100%) | 90.0 / 100.0 | 2367 / 938 / 1729 | 55 112 / 30 592 | 98.6% / 54.6% / 55.5% | 0 |
| `week5_ext_full` | Nemotron / `full` (`think=off`) | `ab52168d2cc6` | 42/50 (84.0%) | 33/41 (80.5%) | 40/40 (100%) | 90.0 / 100.0 | 1906 / 1060 / 2400 | 63 153 / 53 088 | 69.1% / 84.5% / 84.1% | 1 |
| `week5_ext_canonical_full` | Nemotron / `canonical_full` (`think=off`) | `ab52168d2cc6` | **42/50 (84.0%)** | **33/41 (80.5%)** | 40/40 (100%) | 90.0 / 100.0 | 1871 / **939** / 2105 | 109 006 / 107 488 | 97.4%* / **98.6%** / 98.6% | 0 |
| `week5_ext_ddl_glossary_think256` | Nemotron / `ddl+glossary` (`think=256`) | `ab52168d2cc6` | **43/50 (86.0%)** | **35/41 (85.4%)** | 40/40 (100%) | 100.0 / 88.9 | 5734 / 4217 / 8257 | 56 510 / 51 136 | 98.4%* / 90.3% / 90.5% | 1 |
| `baseline_week4_selfhosted` | Qwen 7B / `ddl+glossary` (W4) | `-` | 30/50 (60.0%) | 21/41 (51.2%) | 38/38 (100%) | 75.0 / 100.0 | 12510 / 11496 / 16727 | n/a | n/a | 0 |
| `week5_local_flat` | Qwen 7B / `flat` | `ab52168d2cc6` | 32/50 (64.0%) | 23/41 (56.1%) | 33/33 (100%) | 75.0 / 100.0 | 24373 / 4097 / 10432 | 66 285 / 65 377 | n/a / 98.6% / 98.6% | 0 |
| `week5_local_ddl_glossary` | Qwen 7B / `ddl+glossary` | `ab52168d2cc6` | 30/50 (60.0%) | 21/41 (51.2%) | 34/34 (100%) | 81.8 / 100.0 | 24594 / 12493 / 21102 | 46 158 / 20 555 | n/a / 44.5% / 44.5% | 1 |
| `week5_local_canonical_full` | Qwen 7B / `canonical_full` | `ab52168d2cc6` | **33/50 (66.0%)** | **24/41 (58.5%)** | 39/39 (100%) | 90.0 / 100.0 | 21684 / **4354** / 11033 | 108 170 / 104 399 | 0.1% / **99.0%** / 96.5% | 1 |

*\*Not: `week5_ext_canonical_full` ve `think256` koşumlarının 1. isteği, hemen önceki smoke/kol koşumları aynı sabit öneki NVIDIA NIM KV cache'inde sıcak bıraktığı için yüksek `coldC` göstermiştir. Gerçek soğuk→sıcak geçişi `week5_local_canonical_full` (`0.1% → 99.0%`) ve 56-tablo `week5_holding56_ext_canonical_full` (`5.7% → 99.4%`) koşumlarında açıkça ölçülmüştür.*

---

## 2. Ölçek B — 56 Tablolu Holding DWH Kesişim Deneyi (14 Çekirdek + 18 Çakışma + 24 ERP Modülü, 317 Kolon, Sızıntısız 38 Terim)

Mevcut 14 tabloya dokunulmadan [infra/postgres/05_holding_overlay.sql](../infra/postgres/05_holding_overlay.sql) (+42 tablo: `b2b_orders`, `order_drafts`, `supplier_invoices`, `proforma_invoices`, `supplier_payments`, `warehouse_transfers`, `shipment_tracking_events`, `freight_invoices` gibi 18 isim/anlam çakışması + 24 İK/CRM/Muhasebe/BT tablosu) ve sızıntısız 38 terimlik [data/glossary.yaml](../data/glossary.yaml) (`sql_hint` yok, soru kopyası yok) üzerinde aynı 50 soru tekrar koşturuldu (`prompt_version=4bf9133ab5d2`).

| Koşum (`eval/runs/week5_holding56_*.jsonl`) | Model / Kol | 14T EX → 56T EX (Δ) | Recall@k | Cold #1 / Warm p50 / p95 (ms) | Prompt / Cached Tokens | Cold / Warm Cache | Hata Kırılımı |
| --- | --- | ---: | ---: | ---: | ---: | ---: | --- |
| `ext_flat` | Nemotron / `flat` | 66% → 68% (+2) | 40/40 (100%) | 2244 / 1263 / 2761 | 268 811 / 260 896 | 0.0% / 99.4% | 14 sql, 1 eng, 1 fa |
| `ext_ddl` | Nemotron / `ddl` (sözlüksüz) | 74% → **58% (-16)** | **29/37 (78.4%)** | 2252 / 1044 / 2319 | 50 280 / 16 288 | 0.0% / 33.2% | **8 retrieval_miss**, 9 sql, 4 fr |
| `ext_ddl_glossary` | Nemotron / `ddl+glossary` | 80% → 70% (-10) | **38/39 (97.4%)** | 2551 / 1082 / 2331 | 56 584 / 20 544 | 98.2% / 35.0% | 1 retrieval_miss, 12 sql, 2 fr |
| `ext_full` | Nemotron / `full` | 84% → **80% (-4)** | 37/37 (100%) | 2270 / **1157** / 2363 | 59 976 / 51 328 | 69.5% / 86.0% | 6 sql, 4 fr |
| `ext_canonical_full` | Nemotron / `canonical_full` | 84% → 78% (-6) | 41/41 (100%) | 3218 / 1249 / 2859 | **337 849** / 328 512 | 5.7% / **99.4%** | 10 sql, 1 fa |
| `ext_ddl_glossary_think256` | Nemotron / `ddl+glossary` (`think=256`) | 86% → **86% (0)** | 39/40 (97.5%) | 5701 / 4794 / 7366 | 56 766 / 12 064 | 0.0% / 21.7% | 6 sql, 1 fr |
| `local_flat` *(16K ctx)* | Qwen 7B-16k / `flat` | 64% → 58% (-6) | 33/33 (100%) | 54438 / 5265 / 16800 | 207 643 / 206 675 | n/a / 99.5% | 13 sql, 5 eng, 3 fr |
| `local_ddl_glossary` *(16K ctx)* | Qwen 7B-16k / `ddl+glossary` | 60% → **60% (0)** | 33/34 (97.1%) | 24979 / 11674 / 20509 | **47 807** / 18 648 | n/a / 39.0% | 12 sql, 5 eng, 2 fr, 1 rm |
| `local_canonical_full` *(16K ctx)* | Qwen 7B-16k / `canonical_full` | 66% → 60% (-6) | 36/36 (100%) | 22009 / **6165** / 12571 | **289 685** / 288 662 | n/a / **99.7%** | 15 sql, 3 eng, 2 fr |

---

## 3. Özel Analiz Bölümleri

### 3.1 Dinamik `ddl+glossary` (RRF+BFS) vs `canonical_full` — Ölçek Kesişimi
- **Küçük şemada (14 tablo, ~2.180 token):** `canonical_full` açık ara kazanan oldu. Dış API'de **42/50 (%84)** ve **939 ms** (%98.6 cache) ile `ddl+glossary`'yi (40/50, 988 ms) geçti; yerel Ollama'da ise **33/50 (%66)** ve **4.35 s** (%99.0 cache) ile dinamik RAG'dan (30/50, **12.49 s**) **~2.9× daha hızlı** ve +6 puan daha doğru çalıştı (dinamik tablo seçimi her soruda KV-cache önekini bozduğu için yerel model her seferinde baştan prefill ödüyor).
- **Holding DWH ölçeğinde (56 tablo, ~6.756 token):** Tablo tersine döndü:
  1. Sözlüksüz `ddl` kolu 18 çakışma tablosu altında **%74 → %58 (-16 puan)** çöktü (**8 `retrieval_miss`**); sızıntısız sözlük eklenince (`ddl+glossary`) Recall **%78.4 → %97.4**'e fırladı.
  2. `canonical_full` dış API'de **%84 → %78 (-6 puan)** düştü ve **5.6× daha fazla prompt tokenı** tüketti (6.756 vs 1.199). `full` (%80, 1.157 ms) ve `ddl+glossary + think=256` (%86, 1.135 token) `canonical_full`'u geçti.
  3. **Mimari karar:** Sabit tek mod yerine şema boyutuna göre adaptif politika (`len(dump.tables) <= MAX_FLAT_TABLES (30)` → `canonical_full`; `> 30` → `ddl+glossary` / `full`).

### 3.2 `thinking=off` vs Düşük Bütçeli Thinking (`nvidia/nemotron-3.5-bolt-e4b`)
- `LLM_THINKING=on` (`LLM_THINKING_BUDGET=256`, `LLM_MAX_TOKENS=1024`) hem 14 tabloda (**40 → 43/50, %86.0**) hem 56 tabloda (**35 → 43/50, %86.0 — sıfır ölçek kaybı!**) en yüksek doğruluğu verdi; `budget` kaynaklı kesilme yaşanmadı (yalnızca 14T koşumunda 1 adet upstream `LLM malformed` görüldü).
- Bedeli **4.3× gecikme** (988 ms → 4.22 s; 56T'de 1.08 s → 4.79 s). Bu nedenle varsayılan `thinking=off` tutulmalı; thinking yalnızca karmaşık/başarısız sorgularda 2. kademe (escalation) olarak açılmalıdır.

### 3.3 `self_hosted` (7B) vs `external_api` — Doğruluk, Gecikme ve Context Duvarı
- `nvidia/nemotron-3.5-bolt-e4b` (harici) ile `qwen2.5-coder:7b` (yerel) arasında **18–26 puan EX** ve **5–10× gecikme** farkı ölçüldü (14T: %84 / 0.94 s vs %66 / 4.35 s; 56T: %80–86 vs %60).
- **4096 context duvarı bizzat doğrulandı:** 56 tabloda Ollama'nın varsayılan 4096 penceresi `flat` (~5.5K token) ve `canonical_full` (~7.0K token) sistem prompt'unu baştan kırparak JSON/kural bloğunu sildi ve ilk 7 sorunun tamamında `output is not JSON` / `no boolean can_answer` ile **%0** çalıştı. `ddl+glossary` (~956 token) 4K pencerede sorunsuz çalıştı; `canonical_full` ancak 16K context açıldığında (`qwen2.5-coder:7b-16k`) çalışabildi (cold #1: 22–54 s, warm p50: 6.17 s). Gizlilik kısıtı olan ortamlarda 7B yerel model kabul edilebilir temel sorgularda çalışsa da çoklu-join / CTE sorularında belirgin şekilde geride kalıyor.

### 3.4 Hata Taksonomisi, Negatif Bulgular ve Metodoloji Şerhleri
- **Hafta 4 → Hafta 5 sıçramasının gerçek kaynağı (+22 puan: %62 → %84):** En büyük kazanç dinamik RAG'dan değil, **KV-cache dostu sabit prompt sırası + `REFERENCE_DATE` + negatif tuzaklardan temizlenmiş `glossary.yaml` + kalibre edilmiş kurallar (`COUNT(*)`, yaşam döngüsü statüsü, half-open `DATE` literal'leri)** bileşiminden geldi.
- **Negatif ablasyon (`GLOSSARY_SQL_HINTS=true`):** Doğruluğu düşürdü (40 → 39/50), cache hit'i kırdı (%89.0 → %54.6) ve `<today+1d>` ipucu modeli `DATE '2025-09-31'` geçersiz tarihine itti. `sql_hint` alanı prod `glossary.yaml`'dan tamamen temizlendi.
- **AST Guard denetim bulgusu:** İlk Gün 5 koşumlarında `sql_guard.py`'nin `sqlglot` `scope.columns` üzerinden `IN / NOT IN (SELECT ...)` alt sorgularındaki niteliksiz kolonları üst kapsama taşıyarak `q026` ve `q049`'da false-positive ürettiği saptandı; kapsam filtresi (`column.find_ancestor(exp.Query) is scope.expression`) ile düzeltilip etkilenen kollar yeniden koşturuldu. Python içi AST mikro-retry tüm koşumlarda nadir tetiklendi (en iyi kollarda 0–1/50); güvenlik kapısı (`SELECT`/`WITH`, sistem katalogları, tehlikeli fonksiyonlar, volatile clock) kritik değer taşırken, identifier retry katmanı Hafta 7'de Go tarafında gerçek PostgreSQL `EXPLAIN` retry eklendiğinde sadeleştirilebilir.
- **Statik few-shot (`full`) şerhi:** 56 tabloda `full` (%80) ile `ddl+glossary` (%70) arasındaki +10 puan farkının bir kısmı, 8 statik örneğin (`seed_examples.yaml`) yalnızca çekirdek 14 tabloya ait olmasından doğan dolaylı bir öncelik (prior) etkisidir. Üretimde adil genelleme Hafta 7'deki onaylı geri bildirim havuzuyla sağlanacaktır.
