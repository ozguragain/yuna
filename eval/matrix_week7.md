# Week 7 Evaluation Matrix — Öğrenen Döngü (Paraphrase Genelleme) & Retry Escalation

**Ölçüm tarihi:** 2026-12-14  
**Model & Ortam:** `nvidia/nemotron-3.5-lightning-30b-a3b` (`LLM_MODE=external_api`, NVIDIA NIM — `nvidia/nemotron-3.5-bolt-e4b` ölçüm gününde NVIDIA NIM tarafında `400 DEGRADED` olduğu için), `RETRIEVAL_MODE=full`, `LLM_THINKING=off` (ilk deneme), `EXAMPLES_MAX_DISTANCE=0.45`, `FEEDBACK_DEDUP_DISTANCE=0.08`, `REFERENCE_DATE=2025-09-30`, 14 tablo (`schema_fingerprint=sha256:0009d553cb73b39de9d7fbb96edd15a45a34032230883824c19ca6c3b1ee2d7b`).  
**Çalıştırma hattı:** Hem öğretim SQL doğrulamaları hem değerlendirme sorguları Go `orchestrator /app/ask` üzerinden `ai_readonly` rolüyle PostgreSQL'de çalıştırıldı; Python veritabanına bağlanmadı.

---

## 1. Hijyenik Öğrenen Döngü Deneyi — Kardeş / Paraphrase Genellemesi (Sıfır Veri Sızıntısı)

**Metodoloji (Eval Hijyeni):** `eval/golden_set.yaml` soruları **asla birebir indekslenmedi**. Önce Hafta 5'in en zor 13 sorusunda Tur 1 baz ölçümü alındı (`6/13` EX; 7 `llm_sql_error`: `q009`, `q011`, `q014`, `q027`, `q028`, `q034`, `q045`). Bunlardan farklı iş/SQL kalıplarını temsil eden 5 soru (`q009`, `q011`, `q027`, `q028`, `q034`) için **farklı ay, çeyrek, kategori, Top-N ve ifade** içeren 5 kardeş öğretim sorusu hazırlanıp canlı Postgres'te doğrulandıktan sonra gerçek `POST /v1/feedback` ucuna gönderildi. Ardından dokunulmamış altın sorular Tur 2'de tekrar ölçüldü ve deney sonunda tüm test `origin="feedback"` kayıtları ChromaDB'den temizlendi (`seed=8 total=8`).

| Altın Soru | Kardeş Öğretim Sorusu (İndekslenen — Birebir Kopya Yok) | Feedback ID | Tur 1 EX (Önce) | Tur 2 `retrieved_examples` | Tur 2 EX (Sonra) | Transfer Özeti |
| --- | --- | --- | :---: | --- | :---: | --- |
| `q009` *(Haziran ödemeleri)* | *2025 Mayıs ayında ödeme yöntemine göre ödeme toplamları nedir?* | `ex_fbb054cdfa6d27` | **FAIL** | **`ex_fbb054cdfa6d27`** (#1), `ex_0003`, `ex_fb75f0a4466ed0` | **PASS** (1562 ms) | `p.status = 'success'` kalıbı Mayıs → Haziran'a genellendi |
| `q011` *(En yüksek 3 kategori)* | *En yüksek toplam satış tutarına sahip ilk 5 ürün kategorisi hangileri?* | `ex_fb99ab67e5cb57` | **FAIL** | **`ex_fb99ab67e5cb57`** (#1), `ex_fbb174f86ef5f4`, `ex_0001` | **PASS** (1156 ms) | `SUM(o.total_amount)` fanout hatası → `SUM(oi.quantity * oi.unit_price)` olarak düzeldi |
| `q027` *(Hem siparişi hem iadesi olanlar)* | *İadesi bulunan müşterilerin adı, geçerli sipariş tutarı toplamı ve iade tutarı toplamı nedir?* | `ex_fb93812b592cb4` | **FAIL** | **`ex_fb93812b592cb4`** (#1), `ex_0007`, `ex_0008` | **FAIL** (2600 ms) | Kısmi transfer: 2-CTE (`WITH ord, ret`) yapısını aldı ama `INNER JOIN` yerine `LEFT JOIN` seçti (`30!=12`) |
| `q028` *(Elektronik Top-3 müşteri)* | *Moda kategorisinde iptal edilmeyen siparişlerde en çok harcama yapan ilk 5 müşteri...* | `ex_fbb174f86ef5f4` | **FAIL** | `ex_fb93812b592cb4`, **`ex_fbb174f86ef5f4`** (#2), `ex_0004` | **FAIL** (4192 ms) | Rekabet eden `ex_0004` (`SUM(o.total_amount)`) seed örneği baskın geldi |
| `q034` *(Q3 teslim edilen kargo)* | *1 Nisan–30 Haziran 2025 arasında teslim edilen toplam kargo adedi ve siparişlerin toplam tutarı nedir?* | `ex_fb75f0a4466ed0` | **FAIL** | **`ex_fb75f0a4466ed0`** (#1), `ex_0007`, `ex_0003` | **PASS** (2980 ms) | Q2 → Q3'e `s.delivered_at` filtresi ve `carrier` gruplamasız toplam genellendi |

**Özet (Kardeş Genelleme):**
- **Feedback Retrieval İsabeti:** **5/5 (%100)** top-2 içinde (**4/5** 1. sırada).
- **Execution Accuracy Sıçraması:** **0/5 (%0.0) → 3/5 (%60.0)** — sıfır birebir soru ezberi ile +60 puan artış.
- **Seed-Only Ingest Koruması (Canlı Doğrulama):** 5 feedback kaydı ChromaDB'deyken `load_examples.py` çalıştırıldı → `OK: examples seed=8 total=13` (hiçbir `origin="feedback"` kaydı silinmedi).

---

## 2. Canlı `POST /v1/feedback` Güvenlik, PII ve Dedupe Kapıları

| Test Durumu | HTTP | Yanıt (`stored` / `example_id` / hata) | Beklenen |
| --- | ---: | --- | --- |
| `verdict="rejected"` | 200 | `{"stored": false, "example_id": null}` | Chroma yazımı yok ✅ |
| `execution.row_count == 0` | 200 | `{"stored": false, "example_id": null}` | Chroma yazımı yok ✅ |
| `[REDACTED_EMAIL]` PII belirteci | 200 | `{"stored": false, "example_id": null}` | Chroma yazımı yok ✅ |
| `SELECT id FROM public.employees` | **422** | `INVALID_REQUEST: disallowed schema qualifier` | Zehirlenme engellendi ✅ |
| `ex_0001` seed yakın-kopyası | 200 | `{"stored": false, "example_id": null}` | Seed ezilmedi ✅ |
| Aynı kardeş sorunun 2. onayı (Seçenek A) | 200 | `{"stored": true, "example_id": "ex_fbb054cdfa6d27"}` | Yerinde güncellendi, kopya yok ✅ |

---

## 3. Hata → Retry (max 1) & `LLM_THINKING_ON_RETRY` Karşılaştırması

5 gerçek PostgreSQL retryable SQLSTATE senaryosunda (`42702`, `42703`, `42803`, `22008`, `22012`) `POST /v1/sql/generate` `previous_attempt` yolu iki kolda ölçüldü:

| Senaryo (SQLSTATE) | Kol A: `LLM_THINKING_ON_RETRY=false` (`retry_thinking=false`) | Kol B: `LLM_THINKING_ON_RETRY=true` (`budget=256`, `retry_thinking=true`) |
| --- | --- | --- |
| `r01` (`42702` ambiguous `id`) | DB OK · **EX PASS** · 1609 ms | DB OK · **EX PASS** · 4987 ms |
| `r02` (`42703` unknown `payment_method`) | DB OK · **EX PASS** · 1491 ms | DB OK · **EX FAIL** *(hatayı çözdü ama `p.status='success'` düşürdü)* · 4079 ms |
| `r03` (`42803` missing `GROUP BY`) | DB OK · **EX PASS** · 1644 ms | DB OK · **EX PASS** · 2922 ms |
| `r04` (`22008` `DATE '2025-09-31'`) | DB OK · **EX PASS** · 1595 ms | DB OK · **EX PASS** · 4041 ms |
| `r05` (`22012` division by zero) | DB OK · EX FAIL *(payda `oi.product_id`)* · 2635 ms | DB OK · EX FAIL *(payda `p.id` doğru, yalnız `ROUND` farkı)* · 5159 ms |
| **Toplam** | **DB Kurtarma: 5/5 (%100) · EX: 4/5 (%80) · p50: 1609 ms** | **DB Kurtarma: 5/5 (%100) · EX: 3/5 (%60) · p50: 4079 ms (2.5×)** |

### Bulgular ve Mühendislik Değerlendirmesi
1. **Her iki kolda da DB hata kurtarma %100 (5/5):** `previous_attempt` içindeki `PostgreSQL <code>: <mesaj>` sinyali tek denemede tüm sözdizimi, kolon, gruplama, geçersiz tarih ve sıfıra bölme hatalarını yürütülebilir SQL'e çevirdi.
2. **Thinking escalation trade-off'u:** Yerel sözdizimi/kolon hatalarında (`42702`, `42703`, `42803`, `22008`) `thinking=off` hem **2.5× daha hızlı** (`1.61 s` vs `4.08 s`) hem de Kural 9'a (*"fix only the reported error"*) daha sadık kaldı; `think=256` ise çok adımlı semantik düzeltmede (`r05` sıfıra bölme paydası) daha doğru mantık kurdu ancak `r02`'de gereksiz ek değişiklik yaptı. `LLM_THINKING_ON_RETRY` ortam değişkeni ile operatör/model bazlı açılıp kapatılabilmesi bu nedenle doğru tasarım kararıdır.
3. **Temizlik doğrulaması:** Deney sonunda ChromaDB `examples` koleksiyonundaki tüm 5 test `origin="feedback"` kaydı silindi ve `load_examples.py` ile `seed=8 total=8` temiz durum doğrulandı.
