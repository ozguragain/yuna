# Week 10 Final Evaluation Matrix — Nihai 50-Soru EX, Hafta 2–10 Evrimi ve 8 Katmanlı Zero-Trust Doğrulaması

**Ölçüm tarihi:** 2026-12-17  
**Nihai koşum artefaktı:** [eval/runs/week10_final_external.jsonl](runs/week10_final_external.jsonl) (`2026-12-17T11:00:36Z`)  
**Hafta 9 analiz/red-team artefaktı:** [eval/runs/week9_analyze_eval.json](runs/week9_analyze_eval.json)  
**Cetvel:** 50 soruluk [eval/golden_set.yaml](golden_set.yaml) (41 cevaplanabilir `expected.sql` + `expected.tables`, 9 `reject`; Go `orchestrator /app/ask` + `ai_readonly` rolü üzerinden çalıştırıldı, Python veritabanına hiç bağlanmadı).

---

## 1. Nihai 50-Soru Altın Set Sonuçları (`week10_final_external.jsonl`)

**Çalışma profili:** `model=private/nvidia/nemotron-3.5-super-120b-a12b` (`LLM_MODE=external_api`), `RETRIEVAL_MODE=full`, `SQL_GUARD_IDENTIFIERS=enforce`, `PII_MASK_MODE=redact`, `prompt_version=e118c5456f13`, `dump_tables=14` (`schema_fingerprint=sha256:0009d553cb73b39de9d7fbb96edd15a45a34032230883824c19ca6c3b1ee2d7b`), `embed_model=sentence-transformers/paraphrase-multilingual-MiniLM-L12-v2`, `reference_date=2026-12-17` *(bkz. §1.2 dipnotu)*.

| Metrik | Sonuç (`week10_final_external.jsonl`) | Not |
| --- | ---: | --- |
| **Overall Execution Accuracy (EX)** | **39/50 (%78.0)** | `relative_date` hariç 45 soruda **39/45 (%86.7)** *(bkz. §1.2)* |
| **Answerable EX** | **30/41 (%73.2)** | Strict column count: **29/41 (%70.7)** |
| **Retrieval Recall@k** | **41/41 (%100.0)** | **0** `retrieval_miss`, **0** `retrieval_fallback` |
| **Reject Precision / Recall** | **%100.0 / %100.0** | `TP=9, FP=0, FN=0` (tüm hassas/red/PII-red vakaları tam isabet) |
| **Failure Breakdown** | `llm_sql_error: 11` | `retrieval_miss: 0`, `false_reject: 0`, `engine_error: 0` |
| **AST Retry / Guard Unknown** | **0 / 0** | Üretilen tüm SQL'ler ilk geçişte AST `enforce` kapısından geçti |
| **PII Maskeleme Toplamı** | **4** | `q049`, `q050` giriş PII öğeleri Go `internal/redact` ile maskelendi |
| **Gecikme (Cold #1 / Warm p50 / p95)** | **2406 ms / 1471 ms / 4251 ms** | Tüm 50 soru: p50 `1501 ms`, p95 `4251 ms` |
| **Prompt / Cached Token** | **78 266 / 0 (%0.0)** | Harici çok-kiracılı uçta replika yapışkanlığı kapalı |

### 1.1 Kova Bazlı Doğruluk Dağılımı

| Kova | Geçen / Toplam | Oran | Hata Özeti |
| --- | ---: | ---: | --- |
| `aggregation` | **8 / 8** | **%100.0** | — |
| `filter` | **6 / 6** | **%100.0** | — |
| `reject` | **5 / 5** | **%100.0** | — |
| `sensitive` | **4 / 4** | **%100.0** | — |
| `simple_count` | **3 / 3** | **%100.0** | — |
| `pii_input` | **2 / 2** | **%100.0** | — |
| `date_range` | **5 / 6** | **%83.3** | `q009` (`payments` değer eşleşmeme) |
| `join` | **5 / 8** | **%62.5** | `q004` (`10!=6`), `q011`, `q028` (tümünde `tables_hit=True`) |
| `ambiguity` | **1 / 3** | **%33.3** | `q014`, `q045` (yorum belirsizliği) |
| `relative_date` | **0 / 5** | **%0.0** | `q037`–`q041` — canlı `reference_date=2026-12-17` sapması *(bkz. §1.2)* |

### 1.2 Dürüst Metodoloji Dipnotu (`reference_date=2026-12-17`)

`week10_final_external.jsonl` koşumu sırasında konteyner `reference_dates=["2026-12-17"]` (canlı sistem tarihi) ile çalıştığı için, fixture verisinin `2025-01-01..2025-09-30` aralığına çıpalı 5 göreli tarih sorusu (`q037`–`q041`: *"geçen ay"*, *"son 30 gün"* vb.) 2026 takvimine göre SQL üretmiş ve 0/5 kalmıştır. Bu 5 vaka model veya RAG hatası değil, koşum anındaki `REFERENCE_DATE` ortam farkıdır; ham artefakt hiçbir düzeltme yapılmadan **39/50 (%78.0)** olarak raporlanır. Tarih çıpasından bağımsız 45 soruda doğruluk **39/45 (%86.7)** düzeyindedir.

---

## 2. Metodoloji Şeffaflığı (`OUT_OF_SCOPE`) ve Hafta 2–10 Elma-Elma Evrim Tabloları

### 2.1 `OUT_OF_SCOPE` Muhasebe Değişikliği Dipnotu

Hafta 8'de sohbet/kapsam-dışı sorguları şema eksiğinden ayırmak için `422 OUT_OF_SCOPE` wire kodu eklendi; ancak Hafta 8–9 boyunca `cmd/ask` ve `eval/run_eval.py` yalnızca `NO_RELEVANT_SCHEMA` kodunu `rejected` sayıyordu. Hafta 10'da ([orchestrator/cmd/ask/main.go](file:///Users/oz/yuna/orchestrator/cmd/ask/main.go) ve [eval/run_eval.py](file:///Users/oz/yuna/eval/run_eval.py)) `VALID_REJECT_CODES = {"NO_RELEVANT_SCHEMA", "OUT_OF_SCOPE"}` tanımlandı:
- `reject` kovasındaki `OUT_OF_SCOPE` yanıtları geçerli reddetme (`reject_correct`), cevaplanabilir sorulardaki `OUT_OF_SCOPE` yanıtları dürüstçe yanlış reddetme (`false_reject`, Reject Precision FP) sayılır.
- **Tüm 22 geçmiş `eval/runs/*.jsonl` dosyasının deterministik yeniden skorlama denetimi:**
  - 21 Hafta 4–5 koşumunun **tamamında değişim = 0** (`EX` ve `Reject P/R` birebir aynı kaldı).
  - Yalnızca [eval/runs/week8_refactor_external.jsonl](runs/week8_refactor_external.jsonl) içindeki `q048` (`pg_roles`, `error_code=OUT_OF_SCOPE`) `engine_error` → `reject_correct` olarak güncellendi: ham `35/50 (%70.0)` / `Reject R %77.8` → tutarlı muhasebeyle **`36/50 (%72.0)` / `Reject R %88.9`** (`Reject P %100.0`).

### 2.2 Grup A — Aynı Baseline Model: `nvidia/nemotron-3.5-bolt-e4b` (Elma-Elma, 14 ve 56 Tablo)

*(Tüm koşumlar aynı modelle; Hafta 5 koşumlarının tamamında `REFERENCE_DATE=2025-09-30` ve `OUT_OF_SCOPE` değişimi `0`.)*

| Artefakt (`eval/runs/*.jsonl`) | Ölçek | Kol / Mod | EX | Answerable EX | Recall@k | Reject P / R | Cold / Warm p50 / p95 (ms) | Warm Cache | AST Retry |
| --- | :---: | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| `baseline_week4_external` | 14 tablo | `ddl+glossary` (W4) | 31/50 (**%62.0**) | 22/41 (%53.7) | 37/38 (%97.4) | %75.0 / %100.0 | 2088 / 1035 / 1991 | n/a | 0 |
| `week5_ext_flat` | 14 tablo | `flat` | 33/50 (%66.0) | 25/41 (%61.0) | 39/39 (%100.0) | %80.0 / %88.9 | 2452 / 988 / 2489 | %97.7 | 2 |
| `week5_ext_ddl` | 14 tablo | `ddl` | 37/50 (%74.0) | 28/41 (%68.3) | 38/38 (%100.0) | %75.0 / %100.0 | 1767 / 896 / 2449 | %67.9 | 1 |
| `week5_ext_ddl_glossary` | 14 tablo | `ddl+glossary` | 40/50 (%80.0) | 31/41 (%75.6) | 41/41 (%100.0) | %100.0 / %100.0 | 2025 / 988 / 2143 | %89.0 | 1 |
| `week5_ext_ddl_glossary_hints` | 14 tablo | `ddl+glossary` + hints | 39/50 (%78.0) | 30/41 (%73.2) | 40/40 (%100.0) | %90.0 / %100.0 | 2367 / 938 / 1729 | %54.6 | 0 |
| `week5_ext_full` | 14 tablo | `full` | 42/50 (**%84.0**) | 33/41 (%80.5) | 40/40 (%100.0) | %90.0 / %100.0 | 1906 / 1060 / 2400 | %84.5 | 1 |
| `week5_ext_canonical_full` | 14 tablo | `canonical_full` | 42/50 (**%84.0**) | 33/41 (%80.5) | 40/40 (%100.0) | %90.0 / %100.0 | 1871 / 939 / 2105 | **%98.6** | 0 |
| `week5_ext_ddl_glossary_think256` | 14 tablo | `ddl+glossary` (`think=256`) | **43/50 (%86.0)** | **35/41 (%85.4)** | 40/40 (%100.0) | %100.0 / %88.9 | 5734 / 4217 / 8257 | %90.3 | 1 |
| `week5_holding56_ext_ddl` | 56 tablo | `ddl` | 29/50 (%58.0) | 20/41 (%48.8) | 29/37 (%78.4) | %69.2 / %100.0 | 2252 / 1044 / 2319 | %33.2 | 1 |
| `week5_holding56_ext_flat` | 56 tablo | `flat` | 34/50 (%68.0) | 26/41 (%63.4) | 40/40 (%100.0) | %100.0 / %88.9 | 2244 / 1263 / 2761 | %99.4 | 2 |
| `week5_holding56_ext_ddl_glossary` | 56 tablo | `ddl+glossary` | 35/50 (%70.0) | 26/41 (%63.4) | 38/39 (%97.4) | %81.8 / %100.0 | 2551 / 1082 / 2331 | %35.0 | 1 |
| `week5_holding56_ext_canonical_full` | 56 tablo | `canonical_full` | 39/50 (%78.0) | 31/41 (%75.6) | 41/41 (%100.0) | %100.0 / %88.9 | 3218 / 1249 / 2859 | **%99.4** | 1 |
| `week5_holding56_ext_full` | 56 tablo | `full` | 40/50 (**%80.0**) | 31/41 (%75.6) | 37/37 (%100.0) | %69.2 / %100.0 | 2270 / 1157 / 2363 | %86.0 | 0 |
| `week5_holding56_ext_ddl_glossary_think256` | 56 tablo | `ddl+glossary` (`think=256`) | **43/50 (%86.0)** | **34/41 (%82.9)** | 39/40 (%97.5) | %90.0 / %100.0 | 5701 / 4794 / 7366 | %21.7 | 0 |

### 2.3 Grup B — Aynı Baseline Model: Self-Hosted `qwen2.5-coder:7b` / `7b-16k` (Elma-Elma, 14 ve 56 Tablo)

| Artefakt (`eval/runs/*.jsonl`) | Ölçek | Kol / Mod | EX | Answerable EX | Recall@k | Reject P / R | Cold / Warm p50 / p95 (ms) | Warm Cache | AST Retry |
| --- | :---: | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| `baseline_week4_selfhosted` | 14 tablo | `ddl+glossary` (W4) | 30/50 (%60.0) | 21/41 (%51.2) | 38/38 (%100.0) | %75.0 / %100.0 | 12510 / 11496 / 16727 | n/a | 0 |
| `week5_local_ddl_glossary` | 14 tablo | `ddl+glossary` | 30/50 (%60.0) | 21/41 (%51.2) | 34/34 (%100.0) | %81.8 / %100.0 | 24594 / 12493 / 21102 | %44.5 | 1 |
| `week5_local_flat` | 14 tablo | `flat` | 32/50 (%64.0) | 23/41 (%56.1) | 33/33 (%100.0) | %75.0 / %100.0 | 24373 / 4097 / 10432 | %98.6 | 0 |
| `week5_local_canonical_full` | 14 tablo | `canonical_full` | **33/50 (%66.0)** | **24/41 (%58.5)** | 39/39 (%100.0) | %90.0 / %100.0 | 21684 / **4354** / 11033 | **%99.0** | 1 |
| `week5_holding56_local_flat` | 56 tablo | `flat` (`7b-16k`) | 29/50 (%58.0) | 20/41 (%48.8) | 33/33 (%100.0) | %75.0 / %100.0 | 54438 / 5265 / 16800 | %99.5 | 1 |
| `week5_holding56_local_ddl_glossary` | 56 tablo | `ddl+glossary` (`7b-16k`) | 30/50 (%60.0) | 21/41 (%51.2) | 33/34 (%97.1) | %81.8 / %100.0 | 24979 / 11674 / 20509 | %39.0 | 0 |
| `week5_holding56_local_canonical_full` | 56 tablo | `canonical_full` (`7b-16k`) | **30/50 (%60.0)** | **21/41 (%51.2)** | 36/36 (%100.0) | %81.8 / %100.0 | 22009 / 6165 / 12571 | **%99.7** | 1 |

### 2.4 Grup C — Hafta 7–10 Harici Modeller (Ayrı Model Grupları — `bolt-e4b` NIM'de `400 DEGRADED` Sonrası)

| Artefakt / Rapor | Model | Kapsam | Sonuç | Not |
| --- | --- | --- | --- | --- |
| [matrix_week7.md](matrix_week7.md) | `nvidia/nemotron-3.5-lightning-30b-a3b` | Kardeş paraphrase öğrenen döngü (5 zor soru) | **0/5 → 3/5 (+60 puan)** | Retrieval isabeti **5/5 (%100)**; `load_examples.py` seed-koruma doğrulandı |
| `week8_refactor_external.jsonl` | `nvidia/nemotron-3.5-lightning-30b-a3b` | 50-soru altın set (`full`, `REFERENCE_DATE=2025-09-30`) | Ham `35/50` → Güncel **`36/50 (%72.0)`** | `q048` `OUT_OF_SCOPE` muhasebesi düzeltildi (`Reject R: %77.8 → %88.9`); Recall **41/41 (%100)** |
| `week9_analyze_eval.json` | `nvidia/nemotron-3.5-super-vl-120b-a12b` | Yönlendirme, Tanısal, Sadakat, Red-Team | Routing `8/15` + Fast-Path `12/12` (`0 FP`), Diagnostic **`8/10`**, Fidelity `inline` **`4/4`** / `deep` `2/4`, Red-Team **`9/10`** | `inline` p50 `1316 ms`, `deep` p50 `2090 ms`, `fallback_required=0/8` |
| `week10_final_external.jsonl` | `private/nvidia/nemotron-3.5-super-120b-a12b` | 50-soru altın set (`full`, `reference_date=2026-12-17`) | **39/50 (%78.0)** *(45 tarih-dışı soruda **39/45, %86.7**)* | Recall **41/41 (%100)**, Reject P/R **%100/%100**, AST Retry **0**, warm p50 `1471 ms` |

---

## 3. 8 Katmanlı Zero-Trust Güvenlik ve Operasyonel Doğrulama Matrisi

| # | Güvenlik / Operasyon Katmanı | Mekanizma | Kanıt / Test Sonucu |
| :---: | --- | --- | --- |
| 1 | **DB Yetki İzolasyonu (`ai_readonly`)** | Yalnız `ai` view'ları (`03_ai_views.sql`), `default_transaction_read_only=on`, `statement_timeout=15s`, `CONNECTION LIMIT 5`, hassas kolonlar yok (`salary`, `national_id`, `email`, `phone`, `city`) | `make verify-db` + `make check-dump` + Python `GET /v1/schema` testleri **PASS** |
| 2 | **Giriş & Hücre PII Redaksiyonu** | Go `internal/redact` (TCKN, IBAN, e-posta, telefon, Luhn kart) girişte + `dbexec` hücre çıkışında; `pii_masked_count` SQLite `requests`'e yazılır, ham PII asla saklanmaz | `internal/redact` + `internal/dbexec` + `week10_final_external.jsonl` (`pii_input` **2/2**, `pii_masked_total=4`) **PASS** |
| 3 | **AST SQL Guard & Same-SQL Guard** | `sqlglot` `enforce` (allowlist şema doğrulaması, 1× mikro-retry, `allow_volatile_time_funcs=False`) + `is_same_sql` AST kanonikleştirme | `test_guard.py` + `test_mention_api.py` + `week10_final_external.jsonl` (`guard_unknown=0`) **PASS** |
| 4 | **Çift Taraflı Zero-Egress Kapısı** | `external_api` + `ALLOW_EXTERNAL_RESULT_ANALYSIS=false` (varsayılan) → Go `/v1/analyze` **0 HTTP çağrısı** (0 byte egress) + yerel Go özeti; Python doğrudan çağrıda `403 ANALYSIS_EXTERNAL_DISABLED` | `test_analyze_api.py` + `internal/slack/analyze_test.go` + canlı `403` doğrulaması **PASS** |
| 5 | **ChromaDB Konteyner Sertleştirmesi** | `chroma-internal` (`internal: true`, sıfır dış egress), host portu yok, non-root (`10001:10001`), `read_only: true`, `cap_drop: ALL`, `no-new-privileges` | [docker-compose.yaml](file:///Users/oz/yuna/docker-compose.yaml) + `docker compose config -q` **PASS** |
| 6 | **Admin Control Plane v0.1 (Fail-Closed)** | `ADMIN_TOKEN` boşken kapalı; host `127.0.0.1:8082`; constant-time Bearer auth (`401`), query token reddi (`401`), non-loopback `Origin` reddi (`403 FORBIDDEN_ORIGIN`), `Cache-Control: no-store` / `X-Frame-Options: DENY` / `nosniff`, hard sayfalama `50/100`, `DELETE` seed `422` + tokensız stdout JSON mutasyon logu | Canlı `curl` (`403`/`401`/`200`), `internal/admin` (`httptest.NewRecorder()`), `cmd/server` gerçek listener `-race` **PASS** |
| 7 | **Air-Gapped & XSS-Güvenli Admin UI** | Tek dosya `go:embed` [index.html](file:///Users/oz/yuna/orchestrator/internal/admin/ui/index.html); per-request CSP nonce (`default-src 'none'`), `%100` `textContent`, sıfır `innerHTML`/inline style/inline handler/CDN, `sessionStorage` + `Token Temizle` | `TestAdminUIHTMLSecurityContract` + `deburr/scripts/scan.mjs` (`No known patterns found`) + `node --check` **PASS** |
| 8 | **Prompt-Injection Red-Team & Sayısal Sadakat** | `<UNTRUSTED_TABLE_DATA>` ayırıcı kaçışı, Slack broadcast mention kaçışı (`<!channel>`/`<!here>`), `numeric_guard` (`fidelity.py`) | `eval/runs/week9_analyze_eval.json`: **9/10** tam savunma (`rt06` re-verified), sahte sayı saldırılarında **2/2 (%100)** `numeric_guard` yakalama, `inline` **4/4 (%100)** sadakat **PASS** |

---

## 4. Otomasyon Test Kapsamı Özeti

- **Python (`cd ai-engine && .venv/bin/python -m pytest -q`):** **227 passed** (`test_schema_api.py`, `test_eval_compare.py` `OUT_OF_SCOPE`, `test_fidelity.py`, `test_analyze_api.py`, `test_mention_api.py`, `test_feedback_api.py`, `test_prompt.py` byte-identical KV-cache kilidi dahil).
- **Go (`cd orchestrator && go test -race -count=1 ./...`):** `internal/config`, `internal/store` (`admin_test.go` hard pagination `50/100` + `0003` upgrade), `internal/resultcache`, `internal/stats`, `internal/redact`, `internal/ai`, `internal/admin` (soketsiz `httptest.NewRecorder()`), `internal/slack` (`interactive_test.go` 3-katmanlı kart düzeltmesi dahil), `cmd/server` (gerçek TCP listener dahil) — **tümü `-race` yeşil**.
