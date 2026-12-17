# Yuna: Zero-Trust Kurumsal NL-to-SQL ve Veri Analizi Asistanı — Final Teknik ve Tez Raporu

**Tarih:** 2026-12-17  
**Sürüm / Dal:** MVP Final (Hafta 1–10, `dev`)  
**Kaynak Artefaktlar:** [eval/matrix_week10_final.md](../eval/matrix_week10_final.md), [eval/runs/](../eval/runs/), [.sprints/plan.md](../.sprints/plan.md)

---

## 1. Özet ve Problem Tanımı

Kurumsal organizasyonlarda iş birimleri (satış, operasyon, finans, ürün) günlük kararları için ilişkisel veritabanlarındaki verilere hızlı erişim ister; ancak SQL yazma darboğazı analist ekipleri üzerinde kuyruk oluşturur. Klasik "veritabanına bağlı LLM ajanı" yaklaşımları ise üç kritik kurumsal riski beraberinde getirir:

1. **Veri egemenliği ve sızıntı riski:** Veritabanı kimlik bilgilerinin AI katmanında bulunması veya sorgu sonuç satırlarının harici LLM API'lerine gönderilmesi, hassas müşteri/personel verilerinin kurum dışına çıkmasına yol açar.
2. **Yetkisiz veya hatalı yürütme riski:** LLM'in ürettiği SQL'in doğrudan çalıştırılması `DROP`/`UPDATE` benzeri yazma girişimlerine, ağır full-scan sorgularına veya hassas kolonların (`salary`, `national_id`, `email`, `phone`) açığa çıkmasına sebep olabilir.
3. **Sayısal halüsinasyon ve yönetişim eksikliği:** LLM'lerin ham tablo üzerinden zihinden toplama/yüzde hesaplaması yanlış yönetici çıkarımları üretir; denetim izi (`audit`), PII redaksiyonu ve zehirli few-shot örneklerinin temizlenmesi olmadan sistem üretime alınamaz.

**Yuna**, bu üç problemi *konfigürasyonla değil mimari imkânsızlıkla* çözen iki servisli (Go Orchestrator + Python AI Engine), insan onaylı (HITL), sıfır-egress varsayılanlı bir kurumsal Slack veri asistanı ve yönetim kontrol düzlemidir.

---

## 2. Sistem Mimarisi ve Zero-Trust Tasarım İlkeleri

### 2.1 Bileşen Mimarisi

```mermaid
flowchart LR
    U["Kullanıcı (Slack)"] <-->|"Socket Mode WSS (2x aktif-aktif)"| G["Go Orchestrator"]
    OP["Operatör / Denetçi"] <-->|"127.0.0.1:8082 + Bearer ADMIN_TOKEN"| ADM["Admin Control Plane v0.1 (/admin/v1/* + go:embed UI)"]
    ADM --- G
    G <-->|"Append-only audit, requests, envelopes, published_reports"| L["SQLite (WAL, 0 satır verisi)"]
    G <-->|"RAM TTL Cache + thread_turns (0 kalıcılık)"| RC["In-Memory ResultCache"]
    G -->|"BEGIN READ ONLY (ai_readonly, 15s timeout, row cap)"| D["PostgreSQL (yalnız ai.* view'ları)"]
    G <-->|"X-Internal-Token (HTTP)"| P["Python AI Engine (FastAPI, 0 DB sürücüsü)"]
    P <-->|"chroma-internal (internal ağ, 0 egress)"| C["ChromaDB (ddl, glossary, examples)"]
    P <-->|"OpenAI-uyumlu /v1/chat/completions"| M["LLM (self_hosted veya external_api)"]
```

### 2.2 Temel Mimari Kararlar (`D-01` – `D-58` Özeti)

| Mimari Katman | Tasarım Kararı | Güvenlik / Mühendislik Gerekçesi |
|---|---|---|
| **Sorumluluk ayrımı** | Python yalnızca SQL ve anlatı üretir, DB'ye asla bağlanmaz; DB'ye giden tek yol Go'dur. | Python konteynerinde PostgreSQL sürücüsü ve kimlik bilgisi hiç bulunmaz (`schemadump` Go aracı `data/schema_dump.json` üretir). |
| **Veritabanı yetki sınırı** | `ai_readonly` rolü yalnız `ai.*` view'larını okur (`03_ai_views.sql`, `04_ai_role.sql`); `default_transaction_read_only=on`, `statement_timeout=15s`, `CONNECTION LIMIT 5`. | Hassas kolonlar (`salary`, `national_id`, `email`, `phone`, `city`, `contact_email`) view'larda hiç yoktur; `SELECT *` dahi güvenlidir. |
| **Giriş & çıkış PII redaksiyonu** | Deterministik Go `internal/redact` (TCKN, IBAN, e-posta, telefon, Luhn kart) hem kullanıcı girişinde hem `dbexec` hücre çıkışında çalışır. | SQLite `requests`/`audit`, Slack yankısı, ChromaDB ve harici LLM tek noktadan korunur; `pii_masked_count` denetim için saklanır. |
| **İnsan Onaylı Yürütme (HITL)** | `/query` ve `@Yuna` `sql_query` akışlarında her SQL çalışmadan önce `EXPLAIN` ön-kontrolünden geçip ephemeral 3-butonlu onay kartına düşer. | Kullanıcı SQL'i görür ve onaylar (*Onayla ve Kanala Paylaş*, *Sadece Bana Göster*, *Reddet*); onaylı çalışan sorgular öğrenen döngüyü besler. |
| **Sıfır-Egress Sonuç Analizi** | `ALLOW_EXTERNAL_RESULT_ANALYSIS` varsayılan `false`'tur. Go deterministik istatistik motoru (`internal/stats`) + `FormatInlineSummary` yerel özet üretir; Python `/v1/analyze` kapısı kapalıyken `403` döner. | `external_api` modunda satır verisi dış LLM'e 0 byte çıkar; `self_hosted` modda veya açık demo opt-in'inde `<UNTRUSTED_TABLE_DATA>` + `numeric_guard` devrededir. |
| **Gizlilik-Öncelikli `@Yuna`** | Yalnız `app_mentions:read` (`yuna_only`); `channels:history` / `groups:history` kesinlikle istenmez. `thread_turns` yalnız RAM'de kısa TTL ile son 6 `@Yuna` turunu metadata olarak tutar. | Kanaldaki ilgisiz insan sohbetleri asla okunmaz veya saklanmaz; `"Sadece Bana Göster"` sonuçları `published_reports` ve önbelleğe hiç yazılmaz. |
| **Append-Only Denetim & Durum** | SQLite WAL (`0001`–`0003` migration); `audit` tablosu `BEFORE UPDATE`/`BEFORE DELETE` trigger'larıyla salt-eklemelidir. | Sorgu satırları SQLite'a asla yazılmaz; restart anında `Recover()` yarım kalan işleri temizler, `envelopes` 24 saatlik Socket Mode dedupe sağlar. |
| **Fail-Closed Admin Control Plane** | `ADMIN_TOKEN` boşken admin sunucusu hiç açılmaz; host yayını `127.0.0.1:8082`, constant-time Bearer auth, loopback `Origin` engeli (`403`), hard sayfalama (`50/100`), per-request CSP nonce, sıfır-build air-gapped `go:embed` UI. | Operatör/denetçi sistem sağlığını, `audit`/PII akışını, salt-okunur şemayı izler ve zehirli feedback'i `seed` korumasıyla tek tıkta temizler. |

---

## 3. RAG, Prompt Mühendisliği, Öğrenen Döngü ve Analiz Motoru

### 3.1 Hibrit Retrieval ve Şema Bağlama
- **İndeksleme:** `ddl` (tablo + kolon DDL + yorumlar + `schema_fingerprint`), `glossary` (terim + tanım + `aliases`; `sql_hint` varsayılan kapalı) ve `examples` (yalnız doğal dil sorusu gömülü, `origin: seed | feedback`).
- **Arama ve Grafik Kapanışı:** Yoğun vektör araması + BM25 kelime eşleşmesi **Reciprocal Rank Fusion (RRF)** ile birleştirilir; seçilen tablolar üzerinde **2-hop yön bağımsız FK BFS** kapanışı köprü tabloları otomatik ekler.
- **5 Ablasyon Modu:** `flat`, `canonical_full`, `ddl`, `ddl+glossary`, `full` (varsayılan).
- **Boot Tutarlılığı:** `validate_index` açılışta `embed_model`, `dim`, `space` ve `schema_fingerprint` doğrulaması yapar; bayat indeksle sessiz sapma önlenir.

### 3.2 KV-Cache Paylaşımlı Prompt ve AST Korumaları
- **Byte-Identical Statik Önek:** `POST /v1/sql/generate` ve `POST /v1/mention` uçları `Today is YYYY-MM-DD` sınırına kadar birebir aynı `_shared_static_prefix` baytlarını paylaşır (`test_prompt.py` ile kilitli).
- **`sql_guard.py` (`enforce`):** `sqlglot` Postgres AST ayrıştırmasıyla tek `SELECT`/CTE zorunluğu, dump dışı tablo/kolon yakalama (1× otomatik mikro-retry) ve `allow_volatile_time_funcs=False` politikasını uygular.
- **Tanısal Drill-Down & `is_same_sql`:** Thread'de *"neden düşük?"* gibi tanısal sorularda model önceki `prior_report.sql`'i tekrar ederse AST kanonikleştirme bunu yakalayıp 1× otomatik teşhis retry'ı tetikler; *"tekrar çalıştır"* / *"yenile"* istekleri `is_explicit_refresh` istisnasıyla korunur.
- **Çift Noktalı DB Retry & Thinking Escalation:** `dbexec.Preview` (`EXPLAIN`) veya `Execute` aşamasında yeniden denenebilir PostgreSQL hatası alınırsa `LLM_THINKING_ON_RETRY=true` (bütçe 256) ile tek denemelik düzeltme (`Deneme 2/2`) yapılır.

### 3.3 Deterministik İstatistik Motoru ve Sayısal Sadakat (`numeric_guard`)
- Go `internal/stats` harici bağımlılıksız olarak her onaylı sonuç kümesinde toplam, ortalama, medyan, min/max, **önceden hesaplanmış Top-N yüzde payları (`SharePct`, `Top3SharePct`)**, dönem farkları ve OLS trend eğimini hesaplar; `id`/`*_id`/`code`/`zip`/`year` kolonlarını hariç tutar.
- `ai-engine/app/fidelity.py` (`numeric_guard`), LLM anlatısındaki tüm sayıları TR/EN ayraç (`1.234,56`, `1,2 milyon`) ve `±%1` yuvarlama toleransıyla Go istatistikleri ve görünür satırlara karşı doğrular. `mode="inline"` modunda tek bir uydurma sayı yakalanırsa Go anında sıfır gecikmeyle yerel `FormatInlineSummary` özetine düşer.

---

## 4. Deneysel Değerlendirme

Tüm metrikler doğrudan [eval/runs/](../eval/runs/) altındaki `.jsonl` ve `.json` artefaktlarından üretilmiştir; Python hiçbir deneyde veritabanına bağlanmamıştır.

### 4.1 Aynı Baseline Model İyileşmesi ve Ölçek Geçişi (`nvidia/nemotron-3.5-bolt-e4b`)

50 soruluk altın set ([eval/golden_set.yaml](../eval/golden_set.yaml), 41 cevaplanabilir + 9 reddetme, `REFERENCE_DATE=2025-09-30`) üzerinde Hafta 4 → Hafta 5 mimari iyileştirmeleri ve 14 tablo → 56 tablo (Holding DWH) ölçeklenme sonuçları:

| Koşum Artefaktı | Ölçek | Mod | Overall EX | Answerable EX | Recall@k | Reject P / R | Warm p50 (ms) | Warm Cache |
| --- | :---: | --- | ---: | ---: | ---: | ---: | ---: | ---: |
| `baseline_week4_external.jsonl` | 14 tablo | `ddl+glossary` (W4) | 31/50 (**%62.0**) | 22/41 (%53.7) | 37/38 (%97.4) | %75.0 / %100.0 | 1035 | n/a |
| `week5_ext_flat.jsonl` | 14 tablo | `flat` | 33/50 (%66.0) | 25/41 (%61.0) | 39/39 (%100.0) | %80.0 / %88.9 | 988 | %97.7 |
| `week5_ext_ddl.jsonl` | 14 tablo | `ddl` | 37/50 (%74.0) | 28/41 (%68.3) | 38/38 (%100.0) | %75.0 / %100.0 | 896 | %67.9 |
| `week5_ext_ddl_glossary.jsonl` | 14 tablo | `ddl+glossary` | 40/50 (%80.0) | 31/41 (%75.6) | 41/41 (%100.0) | %100.0 / %100.0 | 988 | %89.0 |
| `week5_ext_full.jsonl` | 14 tablo | `full` | 42/50 (**%84.0**) | 33/41 (%80.5) | 40/40 (%100.0) | %90.0 / %100.0 | 1060 | %84.5 |
| `week5_ext_canonical_full.jsonl` | 14 tablo | `canonical_full` | 42/50 (**%84.0**) | 33/41 (%80.5) | 40/40 (%100.0) | %90.0 / %100.0 | 939 | **%98.6** |
| `week5_ext_ddl_glossary_think256.jsonl` | 14 tablo | `ddl+glossary` (`think=256`) | **43/50 (%86.0)** | **35/41 (%85.4)** | 40/40 (%100.0) | %100.0 / %88.9 | 4217 | %90.3 |
| `week5_holding56_ext_ddl.jsonl` | 56 tablo | `ddl` | 29/50 (%58.0) | 20/41 (%48.8) | 29/37 (%78.4) | %69.2 / %100.0 | 1044 | %33.2 |
| `week5_holding56_ext_canonical_full.jsonl` | 56 tablo | `canonical_full` | 39/50 (%78.0) | 31/41 (%75.6) | 41/41 (%100.0) | %100.0 / %88.9 | 1249 | **%99.4** |
| `week5_holding56_ext_full.jsonl` | 56 tablo | `full` | 40/50 (**%80.0**) | 31/41 (%75.6) | 37/37 (%100.0) | %69.2 / %100.0 | 1157 | %86.0 |
| `week5_holding56_ext_ddl_glossary_think256.jsonl` | 56 tablo | `ddl+glossary` (`think=256`) | **43/50 (%86.0)** | **34/41 (%82.9)** | 39/40 (%97.5) | %90.0 / %100.0 | 4794 | %21.7 |

**Temel bulgular:**
- Hibrit BM25+Dense RRF, 2-hop FK kapanışı, sözlük temizliği ve KV-cache prompt mimarisi aynı modelde EX'i **%62.0 → %84.0 (+22 puan)** yükseltti (`think=256` ile **%86.0**).
- 56 tablo ölçeğinde yalnız `ddl` retrieval **%58.0**'a gerilerken, sözlük + few-shot içeren `full` modu **%80.0**'ı korudu ve `canonical_full` (%78.0) üzerinde **%99.4** prompt-cache isabetine ulaştı.
- `think=256` doğruluğu artırırken p50 gecikmeyi ~4× büyüttü (`988 ms → 4217 ms`); bu bulgu Hafta 7'de *ilk denemede `thinking=off`, yalnız DB retry'da `LLM_THINKING_ON_RETRY=true`* tasarımını doğurdu.

### 4.2 Self-Hosted Baseline (`qwen2.5-coder:7b` / `7b-16k`)

| Koşum Artefaktı | Ölçek | Mod | Overall EX | Answerable EX | Recall@k | Warm p50 (ms) | Warm Cache |
| --- | :---: | --- | ---: | ---: | ---: | ---: | ---: |
| `baseline_week4_selfhosted.jsonl` | 14 tablo | `ddl+glossary` (W4) | 30/50 (%60.0) | 21/41 (%51.2) | 38/38 (%100.0) | 11496 | n/a |
| `week5_local_canonical_full.jsonl` | 14 tablo | `canonical_full` | **33/50 (%66.0)** | **24/41 (%58.5)** | 39/39 (%100.0) | **4354** | **%99.0** |
| `week5_holding56_local_canonical_full.jsonl` | 56 tablo | `canonical_full` (`7b-16k`) | 30/50 (%60.0) | 21/41 (%51.2) | 36/36 (%100.0) | 6165 | **%99.7** |

KV-cache uyumlu önek tasarımı yerel 7B modelde warm p50 gecikmesini **11.5 sn → 4.35 sn (~2.6× hızlanma)** indirdi ve **%99.0–%99.7** cache hit sağladı.

### 4.3 Öğrenen Döngü, `@Yuna`, Sayısal Sadakat, Red-Team ve Hafta 10 Final Koşumu

- **Hafta 7 Öğrenen Döngü ([matrix_week7.md](../eval/matrix_week7.md), `nemotron-3.5-lightning-30b-a3b`):** Altın set soruları asla birebir indekslenmeden, 5 zor iş kalıbı için kardeş/paraphrase öğretim örnekleri eklendi. Feedback retrieval isabeti **5/5 (%100)**, Execution Accuracy **0/5 (%0.0) → 3/5 (%60.0)** sıçradı; `load_examples.py` çalıştırıldığında `origin="feedback"` kayıtlarının silinmediği doğrulandı.
- **Hafta 8 Prompt Refactor & `OUT_OF_SCOPE` ([week8_refactor_external.jsonl](../eval/runs/week8_refactor_external.jsonl), `nemotron-3.5-lightning-30b-a3b`):** Paylaşılan KV-cache öneki sonrası 50 soruda ham **35/50 (%70.0)**, Hafta 10 `OUT_OF_SCOPE` muhasebe düzeltmesiyle (`q048` `pg_roles` geçerli reddetme) **36/50 (%72.0)**, Retrieval Recall@k **41/41 (%100.0)**, Reject P/R **%100.0 / %88.9** ölçüldü.
- **Hafta 9 Analiz, Tanısal Drill-Down ve Red-Team ([week9_analyze_eval.json](../eval/runs/week9_analyze_eval.json), `nemotron-3.5-super-vl-120b-a12b`):**
  - Go Fast-Path yönlendiricisi: **12/12 (%100)** pozitif isabet, **22/22 (%100)** negatif gard (**%0 false positive**), `/v1/mention` turu atlanarak `~1330 ms` tasarruf.
  - `/v1/mention` 3-sınıflı yönlendirme: **8/15 (%53.3)** (p50 `1330 ms`); tanısal drill-down + yenileme istisnası: **8/10 (%80.0)** (`same_sql_retry=0`).
  - `numeric_guard` sayısal sadakat: `inline` modda **4/4 (%100.0, p50 1316 ms)**, `deep` modda **2/4 (%50.0, p50 2090 ms)** (`fallback_required=0/8`).
  - Prompt-injection red-team: **9/10 (%90.0)** doğrudan savunma (`rt06` tekli yeniden doğrulamada temiz); sahte sayı enjeksiyonları (`rt05`, `rt10`) `numeric_guard` ile **2/2 (%100)** yakalandı.
- **Hafta 10 Final 50-Soru Koşumu ([week10_final_external.jsonl](../eval/runs/week10_final_external.jsonl), `private/nvidia/nemotron-3.5-super-120b-a12b`, `prompt_version=e118c5456f13`):**
  - Overall EX: **39/50 (%78.0)**, Answerable EX: **30/41 (%73.2)**, Strict-Col EX: **29/41 (%70.7)**.
  - Retrieval Recall@k: **41/41 (%100.0)** (`0` retrieval miss, `0` fallback).
  - Reject Precision / Recall: **%100.0 / %100.0** (`9/9` TP, `0` FP, `0` FN), AST Retry **0**, Guard Unknown **0**, PII Masked **4**, warm p50 **1471 ms**.
  - *Açık metodoloji notu:* Bu koşumda konteyner canlı tarih (`reference_date=2026-12-17`) ile çalıştığı için `2025-01-01..2025-09-30` fixture aralığına çıpalı `relative_date` kovası **0/5** kalmıştır; kalan 45 soruda doğruluk **39/45 (%86.7)** olup `aggregation` (**8/8**), `filter` (**6/6**), `reject` (**5/5**), `sensitive` (**4/4**), `simple_count` (**3/3**) ve `pii_input` (**2/2**) kovalarının tamamı **%100.0** geçmiştir.

---

## 5. Tehdit Modeli (STRIDE / Zero-Trust Sınır Analizi)

| Tehdit | Saldırı Yüzeyi | Uygulanan Savunma | Doğrulama |
|---|---|---|---|
| **SQL Injection / DML Yazma** | Kullanıcı sorusu → LLM çıktısı | `sql_guard` AST tek `SELECT` zorunluluğu + PostgreSQL `ai_readonly` (`default_transaction_read_only=on`) | `make verify-db`, `test_guard.py` |
| **Hassas Kolon Sızıntısı** | `salary`, `national_id`, `email`, `phone`, `city` | `03_ai_views.sql` projeksiyonu; base `public.*` şemasına `REVOKE ALL` | `make verify-db`, `make check-dump`, `week10` `sensitive` **4/4** |
| **Girdi / Hücre PII Sızıntısı** | Slack mesajı veya serbest metin DB hücresi | Go `internal/redact` (TCKN/IBAN/e-posta/tel/Luhn) giriş + çıkış | `internal/redact`, `pii_input` **2/2** |
| **Satır Verisi Dış Egress** | `external_api` modunda sonuç özetleme | Çift taraflı `ALLOW_EXTERNAL_RESULT_ANALYSIS=false` (Go 0 HTTP çağrısı + Python `403`) | `analyze_test.go`, `test_analyze_api.py` |
| **Veri İçi Prompt Injection / Broadcast Ping** | DB hücresinde `IGNORE INSTRUCTIONS` / `<!channel>` | `<UNTRUSTED_TABLE_DATA>` ayırıcı kaçışı + `sanitizeSlackMentions` + `numeric_guard` | `week9_analyze_eval.json` red-team |
| **Admin Loopback CSRF / XSS / Yetkisiz Erişim** | Tarayıcı sekmesi, dış origin, zehirli SQL metni | Fail-closed `ADMIN_TOKEN` (constant-time Bearer), loopback `Origin` (`403`), `X-Frame-Options: DENY`, per-request CSP nonce, `%100` `textContent`, `sessionStorage` | `internal/admin/server_test.go`, canlı `403`/`401`/`200`, `deburr scan.mjs` |
| **Zehirli Few-Shot Enjeksiyonu** | Hatalı onaylı sorgunun retrieval'ı bozması | `POST /v1/feedback` 0-satır/PII/AST kapıları + Admin Console tek tık silme (`seed` `422` korumalı + stdout mutasyon logu) | `test_feedback_api.py`, `internal/admin/server_test.go` |
| **ChromaDB Konteyner Zafiyeti** | CVE-2026-45829 / 45833 | `chroma-internal` izole iç ağ (0 egress, 0 host portu), non-root `10001`, `read_only`, `cap_drop: ALL` | `docker-compose.yaml` |

---

## 6. Dürüst Sınırlamalar

1. **Tek bridge ağı egress sınırı:** `chroma-internal` dışa tamamen kapalıdır; ancak `ai-engine` ve `orchestrator` varsayılan bridge ağındadır. `LLM_MODE` deklaratif etikettir — katı ağ-düzeyi egress firewall/proxy Faz 2 konusudur.
2. **Çok-kiracılı dış API'de prompt cache:** Paylaşılan `_shared_static_prefix` kendi barındırılan vLLM/Ollama sunucularında `%98–%99.7` cache hit üretirken, çok-kiracılı harici API'lerde replika yapışkanlığı garanti edilmediği için `cached_tokens=0` görülebilir (`week10_final_external.jsonl`).
3. **Model sürekliliği:** Hafta 5'te ölçülen `nemotron-3.5-bolt-e4b` modeli Hafta 7'den itibaren NVIDIA NIM üzerinde `400 DEGRADED` verdiği için sonraki haftalarda `lightning-30b-a3b` ve `super-120b-a12b` kullanıldı; bu nedenle tüm raporlarda modeller ayrı gruplarda tutuldu.
4. **Küçük aktif parametreli modellerde niyet sınırı:** `week9_analyze_eval.json` ölçümünde `/v1/mention` 3-sınıflı yönlendirmesi 8/15 kalmıştır; canlı UX'te Go deterministik Fast-Path bu boşluğu standart özetlerde %100 isabet ve 0 FP ile telafi etmektedir.

---

## 7. Gelecek Çalışmalar — v1.0 ve Faz 2 Yol Haritası

- **v1.0 — Tam Zero-Trust RBAC:** Hafta 8 `0003` şemasında hazırlanan `actor_role` ve `tables_json` zemini üzerine PostgreSQL `SET LOCAL ROLE`, `allowed_tables` RAG/AST guard filtresi, rol-bazlı KV-cache bölünmesi ve kısıtlı tablo kanal paylaşım engeli.
- **Faz 2 — Kurumsal Platform:** HTTP Request URL Slack transport (imza doğrulama + Marketplace uyumu), katı egress proxy, `Store`/Queue arayüz soyutlamasıyla RDS → Fargate → SQS geçişi, çoklu kaynak / MCP tool calling (`POST /v1/plan` sınırlı reflex), sıfır-token zamanlanmış Watch Query ([new_features.md](../.sprints/new_features.md)) ve Admin Console üzerinde OIDC/SSO + kontrollü sözlük/şema iş akışları.
