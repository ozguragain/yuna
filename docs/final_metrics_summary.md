# Yuna — Final Metrik Özeti (Tez Raporu & Slayt 8)

**Güncelleme tarihi:** 2026-12-21  
**Dal:** `feat/logical-replica-pgxpool` (base: `dev@08b6436`)  
**Kaynak artefaktlar:** [eval/matrix_week5.md](../eval/matrix_week5.md), [eval/matrix_week7.md](../eval/matrix_week7.md), [eval/matrix_week9.md](../eval/matrix_week9.md), [eval/matrix_week10_final.md](../eval/matrix_week10_final.md), `infra/postgres/verify_db.sh`, `infra/postgres/verify_replica.sh`, SQLite `state.db`.

---

## 1. 50-Soru Altın Set Evrimi (Execution Accuracy & Recall@k)

| Aşama / Profil | Model | Ölçek | Overall EX | Recall@k | Reject P / R | Warm p50 | Warm KV-Cache |
| --- | --- | :---: | ---: | ---: | ---: | ---: | ---: |
| **Hafta 4 Baseline** | `nemotron-3.5-bolt-e4b` | 14 tablo | 31/50 (**%62.0**) | %97.4 | %75.0 / %100.0 | 1035 ms | — |
| **Hafta 5 (`full` / `canonical_full`)** | `nemotron-3.5-bolt-e4b` | 14 tablo | 42/50 (**%84.0**) | **%100.0** | %90.0 / %100.0 | **939 ms** | **%98.6** |
| **Hafta 5 (`think=256`)** | `nemotron-3.5-bolt-e4b` | 14 & 56 tablo | **43/50 (%86.0)** | %97.5–100 | %90–100 / %89–100 | 4217–4794 ms | %21.7–90.3 |
| **Hafta 5 Holding DWH (`full`)** | `nemotron-3.5-bolt-e4b` | 56 tablo | 40/50 (**%80.0**) | **%100.0** | %69.2 / %100.0 | 1157 ms | %86.0 |
| **Hafta 5 Self-Hosted (`canonical_full`)** | `qwen2.5-coder:7b` | 14 tablo | 33/50 (**%66.0**) | **%100.0** | %90.0 / %100.0 | 4354 ms | **%99.0** |
| **Hafta 7 Öğrenen Döngü (5 zor soru)** | `nemotron-3.5-lightning-30b` | 14 tablo | **0/5 → 3/5 (+60p)** | **5/5 (%100)** | — | — | — |
| **Hafta 10 Final (`full`)** | `nemotron-3.5-super-120b` | 14 tablo | **39/50 (%78.0)** *(tarih-dışı 45 soruda **39/45, %86.7**)* | **41/41 (%100.0)** | **%100.0 / %100.0** | 1471 ms | %0.0 *(multi-tenant)* |

> **Metodoloji notu:** Hafta 10 final koşumunda `REFERENCE_DATE` canlı sistem tarihi (`2026-12-17`) olduğu için fixture (`2025-01-01..2025-09-30`) aralığına çıpalı 5 göreli tarih sorusu (`q037`–`q041`) 0/5 kalmıştır; ham skor düzeltilmeden `%78.0`, tarih-dışı 45 soru ise `%86.7` olarak raporlanır.

---

## 2. Analiz, Sayısal Sadakat ve Red-Team (Hafta 9–10 + Son Sertleştirme)

- **Yönlendirme & Fast-Path (`week9_analyze_eval.json`):** Fast-Path **12/12 (%100, 0 FP)**, Tanısal drill-down **8/10 (%80)**, Red-Team prompt-injection savunması **9/10 (%90)**.
- **Sayısal Sadakat (`numeric_guard`):** Inline özetlerde **4/4 (%100)**, sahte sayı saldırılarında **2/2 (%100)** yakalama; ek olarak TR/EN yazıyla yazılan yüzde koruması (`yüzde yüzünü`, `one hundred percent`) eklendi.
- **Sıfır Kelime Listesiyle Yapısal Metrik & Trend Koruması:**
  - Hibrid AST (`sql_analysis.py`) + Go runtime monotonluk kapısı (`time_series_eligible` + `>=3` satır + benzersiz dönem + monoton sıra).
  - AST `primary_metric` (`SUM > Mul/CTE-Mul > ORDER BY DESC`) + `non_additive_columns` (`AVG`, `/`, `COUNT(DISTINCT)`) + Go dil-bağımsız `C ≈ A × B` (`|A|!=1 && |B|!=1`) fallback ve 1-to-N fan-out koruması.
  - Tek `non_additive` metrikte sahte `SUM`/`% pay` engellenerek yalnızca lider + min–max aralığı üretilir.

---

## 3. Logical Replication (`pg_replica`) & Zero-Trust Doğrulama Metrikleri

Tek [docker-compose.yaml](../docker-compose.yaml) ile varsayılan olarak izole **Analytics Subscriber (`pg_replica`)** topolojisi çalışır:

| Kontrol | Sonuç | Kanıt / Detay |
| --- | :---: | --- |
| **Prod `postgres` İzolasyonu** | ✅ **PASS** | Prod `postgres` yalnız `replication_net` (`internal: true`) üzerinde; `ai` şeması (`0`) ve `ai_readonly` rolü (`0`) prod'da yok. `orchestrator` prod `postgres:5432`'ye ağ seviyesinde erişemez. |
| **PII Kolon Filtreleme (Subscriber)** | ✅ **PASS** | Kolon-filtreli `yuna_pub` + yalın [01_replica_schema.sql](../infra/postgres/01_replica_schema.sql) → `pg_replica` `public` şemasında **0 PII kolonu** (`email`, `phone`, `city`, `contact_email`, `salary`, `national_id` prod'dan hiç çıkmaz). |
| **İlk Sync & Canlı CDC (`make replica-verify`)** | ✅ **5/5 PASS** | 14 tablo `1.6s` içinde ilk sync (`srsubstate='r'`), tekrarlı `replica-init` `0.6s` idempotent; canlı `INSERT` < 1 sn içinde `pg_replica` `ai.categories`'e replike olur. |
| **DB Güvenlik Kontrolleri (`make verify-db`)** | ✅ **35/35 PASS** | `pg_replica` üzerinde 14 `ai.*` view erişimi, tüm PII kolon/DML/DDL/TEMP/public engelleri, `default_transaction_read_only=on`, `statement_timeout=15s`, `CONNECTION LIMIT 5` doğrulandı. |
| **Connection Pool & Timeout Hardening** | ✅ **PASS** | `pgxpool`: `MinConns=1`, `MaxConns=4`, `MaxConnLifetime=30m`, `MaxConnIdleTime=10m`, `HealthCheckPeriod=1m`, `QueryExecModeExec` + her transaction'da `SET LOCAL statement_timeout = 15000`. |

---

## 4. Canlı 2 Turlu Slack Test Süreleri (`state.db` + Konteyner Logları)

| Profil / Senaryo | İstek ID | Satır | `pg_replica` DB | Rewrite | SQL Üretimi (`ai_latency_ms`) | Analiz (`/v1/analyze` veya Go) | AST Retry | Egress (Satır Verisi) |
| --- | --- | ---: | ---: | ---: | ---: | ---: | :---: | :---: |
| **Nemotron API (inline açık) — Turn 1** | `req_8913daa7ed8a` | 5 | **2 ms** | — | 2137 ms | 1601 ms (inline LLM) | `false` | demo `true` |
| **Nemotron API (inline açık) — Turn 2** | `req_bf8966c30f73` | 13 | **10 ms** | 2140 ms | 6991 ms | 1865 ms (`numeric_guard` → Go yerel) | `false` | demo `true` |
| **Nemotron API (Zero-Egress) — Turn 1** | `req_988a6bcb2bea` | 5 | **5 ms** | — | **1680 ms** | **0 ms** (Go yerel özet) | `false` | **0 byte (`false`)** |
| **Nemotron API (Zero-Egress) — Turn 2** | `req_e8fed65914a6` | 72 | **6 ms** | **1359 ms** | 7285 ms | **0 ms** (Go yerel özet) | `false` | **0 byte (`false`)** |
| **Ollama Local #1 (inline açık) — Turn 1** | `req_dc756c2ec752` | 5 | **5 ms** | — | local | ~15.3 s (local inline) | `false` | **0 byte (local)** |
| **Ollama Local #1 (inline açık) — Turn 2** | `req_b68c1a06310c` | 13 | **7 ms** | timeout (8s) | local (`GROUP BY`) | ~15.2 s (local inline) | `false` | **0 byte (local)** |
| **Ollama Local #2 (inline açık) — Turn 1** | `req_195db6782dd0` | 5 | **5 ms** | — | local | ~8.1 s (local inline) | `false` | **0 byte (local)** |

- **Turn 2 gecikme iyileşmesi:** Önceki `ast_retried=true` (`16.4 s`, `6753` prompt token) durumundan `ast_retried=false` (`~7.0–7.3 s`, `~3193–3429` prompt token) seviyesine **~%55 hızlanma**.
- **Prod DB yükü:** Tüm canlı sorgular boyunca prod `postgres` üzerine düşen analitik sorgu sayısı **0**.

---

## 5. Nihai Otomasyon Test Sayıları (Kod Dondurma Anı)

| Katman | Komut | Sonuç |
| --- | --- | --- |
| **Python (`ai-engine`)** | `cd ai-engine && uv run pytest` | **256 passed** (`0.67s`) |
| **Go (`orchestrator`)** | `cd orchestrator && go vet ./...` | **0 uyarı / 0 hata** |
| **Go (`orchestrator`, `-race`)** | `cd orchestrator && go test -race -count=1 ./...` | **11/11 paket PASS (168 `Test*` fonksiyonu)** |
| **DB Güvenlik Doğrulaması** | `make verify-db` | **35/35 PASS** (`pg_replica`) |
| **Logical Replication & Ağ İzolasyonu** | `make replica-verify` | **5/5 PASS** |
| **Toplam Birim / Entegrasyon Testi** | Python + Go | **424 test** (`256` Python + `168` Go) |
