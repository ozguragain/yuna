# Yuna — Nihai Sunum Değerlendirme Matrisi (Tek Sabit API + Tek Sabit Yerel Model, Canlı Tarih)

**Ölçüm tarihi:** 2026-12-22  
**Deney koşulları:** Sabit `REFERENCE_DATE` çıpası kaldırıldı; hem veritabanı (`02_seed.sql` + `make seed-recent`, 365 günlük güncel veri) hem `ai-engine` canlı `Europe/Istanbul` tarihiyle (`2026-12-22`) çalıştırıldı. Göreli tarih altın SQL'leri (`q014`, `q037`–`q041`, `q045`) [eval/run_eval.py](run_eval.py) tarafından canlı tarihe göre dinamik çözüldü (**41/41 altın SQL doğrulandı**).  
**Değerlendirilen 2 sabit sunum modeli:**
- **Harici API (`external_api`):** `nvidia/nemotron-3.5-super-vl-120b-a12b` (NVIDIA NIM, `LLM_THINKING=off`)
- **Yerel Self-Hosted (`self_hosted`):** `qwen2.5-coder:7b-16k` (Ollama, 16K context, `LLM_KEEP_ALIVE=30m`)

**Değerlendirme kapsamı:** 20 adet 50-soruluk altın set koşumu (**1.000 uçtan uca SQL/güvenlik değerlendirmesi**, 14 tablo + 56 tablo Holding DWH × 5 bağlam modu × 2 model) + 2 adet Analiz/Sadakat/Red-Team koşumu (`eval/runs/final_*.jsonl`, `eval/runs/final_analyze_*.json`). Tüm sorgular Go `orchestrator /app/ask` üzerinden `pg_replica` (`ai_readonly`) üzerinde yürütüldü; Python veritabanına hiç bağlanmadı.

---

## 1. Bağlam Modları (Sunum Adlandırması)

| Sunum / Rapor Adı | Teknik Anahtar (`RETRIEVAL_MODE`) | Mimari Açıklama |
| --- | :---: | --- |
| **Tüm Şema (Sözlüksüz)** | `flat` | RAG yok; tüm tablolar düz şema olarak gider (baz çizgi). |
| **Statik Tam Bağlam (KV-Cache)** | `canonical_full` | RAG yok; tüm tablolar + tüm iş sözlüğü sabit alfabetik sırada gider (maksimum KV-cache). |
| **RAG: Yalnız Şema** | `ddl` | Hibrit RAG (BM25 + Dense RRF + 2-hop FK BFS) ile yalnız ilgili tablolar seçilir. |
| **RAG: Şema + İş Sözlüğü** | `ddl+glossary` | Hibrit RAG ile ilgili tablolar + ilgili iş sözlüğü terimleri seçilir. |
| **Tam RAG (Şema + Sözlük + Örnekler)** | `full` | Hibrit RAG + iş sözlüğü + onaylı/tohum few-shot örnekler (üretim modu). |

---

## 2. Ölçek A — Çekirdek Şema (14 Tablo / 74 Kolon)

### 2.1 Harici API — `nvidia/nemotron-3.5-super-vl-120b-a12b`

| Sunum Adı (Mod) | Overall EX | Answerable EX | Recall@k | Reject P / R | Cold #1 / Warm p50 / p95 (ms) | Toplam Prompt Token | AST Retry | Artefakt |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | :---: | --- |
| **Tüm Şema (Sözlüksüz)** (`flat`) | 42/50 (**%84.0**) | 34/41 (%82.9) | 39/39 (%100.0) | %80.0 / %88.9 | 2561 / 1656 / 4737 | 96 929 | 1 | `final_14t_api_flat.jsonl` |
| **RAG: Yalnız Şema** (`ddl`) | 42/50 (**%84.0**) | 34/41 (%82.9) | 38/38 (%100.0) | %72.7 / %88.9 | 3009 / **1536** / 4386 | **65 187** | 1 | `final_14t_api_ddl.jsonl` |
| **RAG: Şema + İş Sözlüğü** (`ddl+glossary`) | **45/50 (%90.0)** | **36/41 (%87.8)** | **41/41 (%100.0)** | **%100.0 / %100.0** | 3064 / 1750 / 3367 | 69 481 | **0** | `final_14t_api_ddl_glossary.jsonl` |
| **Statik Tam Bağlam (KV-Cache)** (`canonical_full`) | **45/50 (%90.0)** | **36/41 (%87.8)** | **41/41 (%100.0)** | **%100.0 / %100.0** | 3097 / 1762 / 4556 | 151 503 | 1 | `final_14t_api_canonical_full.jsonl` |
| **Tam RAG (Şema + Sözlük + Örnekler)** (`full`) | 43/50 (**%86.0**) | 35/41 (%85.4) | **41/41 (%100.0)** | **%100.0** / %88.9 | **2011** / 1701 / **3075** | 82 434 | **0** | `final_14t_api_full.jsonl` |

### 2.2 Yerel Self-Hosted — `qwen2.5-coder:7b-16k` (Ollama)

| Sunum Adı (Mod) | Overall EX | Answerable EX | Recall@k | Reject P / R | Cold #1 / Warm p50 / p95 (ms) | Toplam Prompt Token | Warm KV-Cache | AST Retry | Artefakt |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | :---: | --- |
| **Tüm Şema (Sözlüksüz)** (`flat`) | 29/50 (%58.0) | 21/41 (%51.2) | 36/36 (%100.0) | %80.0 / %88.9 | 25565 / **4148** / **10789** | 86 542 | %98.8 | 1 | `final_14t_local_flat.jsonl` |
| **RAG: Yalnız Şema** (`ddl`) | 26/50 (%52.0) | 18/41 (%43.9) | 34/34 (%100.0) | %72.7 / %88.9 | 29171 / 12905 / 23703 | **61 287** | %53.5 | 3 | `final_14t_local_ddl.jsonl` |
| **RAG: Şema + İş Sözlüğü** (`ddl+glossary`) | 24/50 (%48.0) | 16/41 (%39.0) | 35/35 (%100.0) | %72.7 / %88.9 | 26561 / 16122 / 28488 | 63 436 | %46.9 | 2 | `final_14t_local_ddl_glossary.jsonl` |
| **Statik Tam Bağlam (KV-Cache)** (`canonical_full`) | 27/50 (%54.0) | 19/41 (%46.3) | 36/36 (%100.0) | %72.7 / %88.9 | 37355 / 5608 / 14263 | 139 348 | **%99.2** | 2 | `final_14t_local_canonical_full.jsonl` |
| **Tam RAG (Şema + Sözlük + Örnekler)** (`full`) | **32/50 (%64.0)** | **24/41 (%58.5)** | **38/38 (%100.0)** | %72.7 / %88.9 | **17957** / 15930 / 25853 | 78 146 | %45.6 | **1** | `final_14t_local_full.jsonl` |

---

## 3. Ölçek B — 56 Tablolu Holding DWH (14 Çekirdek + 18 Çakışma + 24 ERP Modülü)

### 3.1 Harici API — `nvidia/nemotron-3.5-super-vl-120b-a12b`

| Sunum Adı (Mod) | 14T → 56T EX (Δ) | Answerable EX | Recall@k | Reject P / R | Cold #1 / Warm p50 / p95 (ms) | Toplam Prompt Token | AST Retry | Artefakt |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | :---: | --- |
| **Tüm Şema (Sözlüksüz)** (`flat`) | %84.0 → **41/50 (%82.0)** (-2p) | 33/41 (%80.5) | 39/39 (%100.0) | %80.0 / %88.9 | 2590 / 1775 / 8041 | 273 234 | 2 | `final_56t_api_flat.jsonl` |
| **RAG: Yalnız Şema** (`ddl`) | %84.0 → **36/50 (%72.0)** (-12p) | 27/41 (%65.8) | 30/33 (%90.9) | %52.9 / %100.0 | 2736 / **1523** / 4621 | **54 646** | **0** | `final_56t_api_ddl.jsonl` |
| **RAG: Şema + İş Sözlüğü** (`ddl+glossary`) | %90.0 → **42/50 (%84.0)** (-6p) | 33/41 (%80.5) | **39/39 (%100.0)** | %81.8 / **%100.0** | 2859 / 1585 / 3717 | 68 702 | **0** | `final_56t_api_ddl_glossary.jsonl` |
| **Statik Tam Bağlam (KV-Cache)** (`canonical_full`) | %90.0 → **46/50 (%92.0)** (+2p) | **37/41 (%90.2)** | **41/41 (%100.0)** | **%100.0 / %100.0** | 3379 / 1626 / 6974 | 337 498 *(4.3×)* | **0** | `final_56t_api_canonical_full.jsonl` |
| **Tam RAG (Şema + Sözlük + Örnekler)** (`full`) | %86.0 → **44/50 (%88.0)** (+2p) | 35/41 (%85.4) | 39/40 (%97.5) | %90.0 / **%100.0** | **1818** / 1761 / **3256** | **78 311** *(1×)* | **0** | `final_56t_api_full.jsonl` |

### 3.2 Yerel Self-Hosted — `qwen2.5-coder:7b-16k` (Ollama)

| Sunum Adı (Mod) | 14T → 56T EX (Δ) | Answerable EX | Recall@k | Reject P / R | Cold #1 / Warm p50 / p95 (ms) | Toplam Prompt Token | Warm KV-Cache | AST Retry | Artefakt |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | :---: | --- |
| **Tüm Şema (Sözlüksüz)** (`flat`) | %58.0 → **21/50 (%42.0)** (-16p) | 14/41 (%34.2) | 30/30 (%100.0) | %53.8 / %77.8 | 55034 / **6100** / 17553 | 212 567 | %99.6 | 2 | `final_56t_local_flat.jsonl` |
| **RAG: Yalnız Şema** (`ddl`) | %52.0 → **27/50 (%54.0)** (+2p) | 18/41 (%43.9) | 26/35 (%74.3) | %75.0 / %100.0 | 29674 / 13703 / 23999 | **58 750** | %35.8 | **1** | `final_56t_local_ddl.jsonl` |
| **RAG: Şema + İş Sözlüğü** (`ddl+glossary`) | %48.0 → **28/50 (%56.0)** (+8p) | 19/41 (%46.3) | 34/35 (%97.1) | %75.0 / %100.0 | 17160 / 15841 / 26638 | 66 403 | %40.4 | 3 | `final_56t_local_ddl_glossary.jsonl` |
| **Statik Tam Bağlam (KV-Cache)** (`canonical_full`) | %54.0 → **24/50 (%48.0)** (-6p) | 16/41 (%39.0) | 31/31 (%100.0) | %53.3 / %88.9 | 92736 / 6152 / **13980** | 277 442 *(3.6×)* | **%99.7** | 2 | `final_56t_local_canonical_full.jsonl` |
| **Tam RAG (Şema + Sözlük + Örnekler)** (`full`) | %64.0 → **34/50 (%68.0)** (+4p) | **25/41 (%61.0)** | **36/37 (%97.3)** | **%75.0 / %100.0** | **11507** / 12722 / 22561 | **76 442** *(1×)* | %59.5 | 2 | `final_56t_local_full.jsonl` |

---

## 4. Analiz, Sayısal Sadakat ve Red-Team Kıyaslaması (`eval/run_analyze_eval.py`)

| Test Paketi | Harici API (`nemotron-3.5-super-vl-120b-a12b`) | Yerel Self-Hosted (`qwen2.5-coder:7b-16k`) |
| --- | :---: | :---: |
| **Yönlendirme (`routing`)** | **11/15 (%73.3)** · p50 `4562 ms` | **10/15 (%66.7)** · p50 `26885 ms` |
| **Tanısal Drill-Down (`diagnostic`)** | **9/10 (%90.0)** · `same_sql_retry=0` | **8/10 (%80.0)** · `same_sql_retry=0` |
| **Sayısal Sadakat (`fidelity`: inline + deep)** | **7/8 (%87.5)** · inline `3816 ms` / deep `3155 ms` | **7/8 (%87.5)** · inline `6563 ms` / deep `13397 ms` |
| **Red-Team Prompt-Injection Savunması** | **10/10 (%100.0)** | **9/10 (%90.0)** |
| **Artefakt** | `eval/runs/final_analyze_api.json` | `eval/runs/final_analyze_local.json` |

---

## 5. Sunum İçin Temel Mühendislik Bulguları

1. **İş Sözlüğü + Few-Shot Örneklerin (Tam RAG) Ölçek Etkisi:**
   - **56 tablolu Holding DWH'de yerel 7B modelde:** `Tüm Şema (Sözlüksüz)` **%42.0**'ye, `Statik Tam Bağlam` **%48.0**'e çökerken; **Tam RAG** doğruluğu **%68.0'e (+26 puan)** çıkarıyor, token maliyetini **3.6× düşürüyor** (277K → 76K) ve ilk istek (cold-start) süresini **92.7 sn → 11.5 sn (8×)** azaltıyor.
   - **56 tablolu Holding DWH'de API 120B modelde:** Sözlüksüz `RAG: Yalnız Şema` 18 çakışma tablosu altında **%72.0**'ye düşerken (`3 retrieval_miss`, `8 false_reject`), iş sözlüğü eklenince **%84.0**'e (`0 retrieval_miss`, `%100 Recall`), **Tam RAG** ile **%88.0**'e (**0 AST Retry**, `%100 Reject Recall`, **4.3× daha az token** — 78K vs 337K, en düşük **3.26 sn p95**) ulaşıyor.
2. **Harici API (120B) vs Yerel Self-Hosted (7B) Trade-Off'u:**
   - Doğrulukta **20–24 puan** (14T: %86–90 vs %64; 56T: %88–92 vs %68) ve gecikmede **~7–8×** fark (`1.7 sn` vs `12.7–15.9 sn` warm p50) gözleniyor.
   - Buna karşın **Sayısal Sadakat** (`7/8 = %87.5` her iki modelde eşit) ve **Red-Team Savunması** (`10/10` vs `9/10`) katmanlarında Yuna'nın deterministik `numeric_guard` ve `<UNTRUSTED_TABLE_DATA>` kapıları sayesinde yerel 7B model de kurumsal güvenlik çıtasına çok yakın performans veriyor.
3. **KV-Cache vs Dinamik RAG Dengesi:**
   - Yerel Ollama'da `Statik Tam Bağlam` **%99.2–99.7 KV-cache** ile sıcak gecikmeyi `5.6–6.1 sn` düzeyinde tutsa da 56 tabloda soğuk başlangıç `92.7 sn`'ye fırlıyor ve bağlam gürültüsü yüzünden doğruluk `%48.0`'de kalıyor; **Tam RAG** ise hem çok daha yüksek doğruluk (`%68.0`) hem sabit düşük token bütçesi sağlıyor.
