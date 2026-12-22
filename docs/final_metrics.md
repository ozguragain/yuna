# Yuna — Final Metrik Özeti (Tez Raporu & Slayt 8)

**Güncelleme tarihi:** 2026-12-22  
**Dal:** `feat/logical-replica-pgxpool` (base: `dev@08b6436`)  
**Kaynak artefaktlar:** [eval/matrix_final_presentation.md](../eval/matrix_final_presentation.md) *(20×50-soru + 2×Analiz/Red-Team canlı tarih nihai matrisi)*, `infra/postgres/verify_db.sh`, `infra/postgres/verify_replica.sh`, SQLite `state.db`.

---

## 1. Nihai 50-Soru Altın Set Matrisi (Sabit 2 Sunum Modeli, Canlı Tarih)

Tüm koşumlar sabit `REFERENCE_DATE` olmadan, canlı `2026-12-22` tarihi ve `make seed-recent` (365 günlük güncel veri) üzerinde, **aynı iki sunum modeliyle** elma-elma gerçekleştirilmiştir (**41/41 altın SQL doğrulandı**).

### 1.1 Harici API — `nvidia/nemotron-3.5-super-vl-120b-a12b`

| Sunum Adı (Mod) | 14 Tablo EX | 56 Tablo EX | 56T Recall@k | 56T Reject P / R | 56T Warm p50 / p95 | 56T Prompt Token |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| **Tüm Şema (Sözlüksüz)** (`flat`) | 42/50 (%84.0) | 41/50 (%82.0) | %100.0 | %80.0 / %88.9 | 1775 / 8041 ms | 273 234 |
| **RAG: Yalnız Şema** (`ddl`) | 42/50 (%84.0) | 36/50 (%72.0) | %90.9 | %52.9 / %100.0 | **1523** / 4621 ms | **54 646** |
| **RAG: Şema + İş Sözlüğü** (`ddl+glossary`) | **45/50 (%90.0)** | 42/50 (%84.0) | **%100.0** | %81.8 / **%100.0** | 1585 / 3717 ms | 68 702 |
| **Statik Tam Bağlam (KV-Cache)** (`canonical_full`) | **45/50 (%90.0)** | **46/50 (%92.0)** | **%100.0** | **%100.0 / %100.0** | 1626 / 6974 ms | 337 498 *(4.3×)* |
| **Tam RAG (Şema + Sözlük + Örnekler)** (`full`) | 43/50 (%86.0) | **44/50 (%88.0)** | %97.5 | %90.0 / **%100.0** | 1761 / **3256 ms** | **78 311** *(1×)* |

### 1.2 Yerel Self-Hosted — `qwen2.5-coder:7b-16k` (Ollama)

| Sunum Adı (Mod) | 14 Tablo EX | 56 Tablo EX | 56T Recall@k | 56T Reject P / R | 56T Warm p50 | 56T Warm KV-Cache | 56T Prompt Token |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| **Tüm Şema (Sözlüksüz)** (`flat`) | 29/50 (%58.0) | 21/50 (%42.0) | %100.0 | %53.8 / %77.8 | **6100 ms** | %99.6 | 212 567 |
| **RAG: Yalnız Şema** (`ddl`) | 26/50 (%52.0) | 27/50 (%54.0) | %74.3 | %75.0 / %100.0 | 13703 ms | %35.8 | **58 750** |
| **RAG: Şema + İş Sözlüğü** (`ddl+glossary`) | 24/50 (%48.0) | 28/50 (%56.0) | %97.1 | %75.0 / %100.0 | 15841 ms | %40.4 | 66 403 |
| **Statik Tam Bağlam (KV-Cache)** (`canonical_full`) | 27/50 (%54.0) | 24/50 (%48.0) | %100.0 | %53.3 / %88.9 | 6152 ms | **%99.7** | 277 442 *(3.6×)* |
| **Tam RAG (Şema + Sözlük + Örnekler)** (`full`) | **32/50 (%64.0)** | **34/50 (%68.0)** | **%97.3** | **%75.0 / %100.0** | 12722 ms | %59.5 | **76 442** *(1×)* |

---

## 2. Analiz, Sayısal Sadakat ve Red-Team (`final_analyze_api.json` & `final_analyze_local.json`)

- **Harici API (`nemotron-3.5-super-vl-120b-a12b`):** Yönlendirme **11/15 (%73.3)**, Tanısal drill-down **9/10 (%90.0, 0 same-SQL retry)**, Sayısal sadakat **7/8 (%87.5)**, Red-Team prompt-injection savunması **10/10 (%100.0)**.
- **Yerel Self-Hosted (`qwen2.5-coder:7b-16k`):** Yönlendirme **10/15 (%66.7)**, Tanısal drill-down **8/10 (%80.0, 0 same-SQL retry)**, Sayısal sadakat **7/8 (%87.5)**, Red-Team prompt-injection savunması **9/10 (%90.0)**.
- **Fast-Path & Yapısal Korumalar:** Go Fast-Path **12/12 (%100, 0 FP)**; hibrid AST (`sql_analysis.py`) + Go runtime monotonluk kapısı (`time_series_eligible` + `>=3` satır + benzersiz dönem + monoton sıra), AST `primary_metric` / `non_additive_columns` ve TR/EN yazıyla yazılan yüzde koruması.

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
