# Week 8 Evaluation Matrix — Prompt Refactor, `OUT_OF_SCOPE` Kalibrasyonu, `@Yuna` Matrisi ve Feedback CRUD

**Ölçüm tarihi:** 2026-12-15  
**Model & Ortam:** `nvidia/nemotron-3.5-lightning-30b-a3b` (`LLM_MODE=external_api`, NVIDIA NIM), `RETRIEVAL_MODE=full`, `LLM_THINKING=off` (ilk deneme), `prompt_version=53d830557977`, 14 tablo (`schema_fingerprint=sha256:0009d553cb73b39de9d7fbb96edd15a45a34032230883824c19ca6c3b1ee2d7b`).  
**Çalıştırma hattı:** Altın set EX koşusu Go `orchestrator /app/ask` üzerinden `ai_readonly` rolüyle PostgreSQL'de çalıştırıldı (`eval/runs/week8_refactor_external.jsonl`); `OUT_OF_SCOPE`, `@Yuna` ve `feedback` ölçümleri `ai-engine` HTTP uçlarından alındı. Python veritabanına hiç bağlanmadı.

---

## 1. Prompt Refactor Regresyonu (`make eval`) & KV-Cache Doğrulaması

`_SHARED_RULES` ve `_shared_static_prefix(...)` ayrıştırıldıktan sonra 50 soruluk altın set `REFERENCE_DATE=2025-09-30` ile koşuldu (`eval/runs/week8_refactor_external.jsonl`):

| Metrik | Hafta 8 (`nemotron-3.5-lightning-30b-a3b`, `full`) | Not |
| --- | :---: | --- |
| **Overall EX** | **35/50 (%70.0)** *(efektif 36/50, %72.0)* | `q048` (`pg_roles`) `422 OUT_OF_SCOPE` ile doğru reddedildi; dokunulmayan `run_eval.py` yalnız `NO_RELEVANT_SCHEMA` saydığı için `engine_error` yazdı |
| **Answerable EX** | **28/41 (%68.3)** · strict-col: 26/41 | `relative_date`: **5/5 (%100)**, `pii_input`: **2/2 (%100)**, `sensitive`: **4/4 (%100)**, `filter`: **5/6 (%83.3)** |
| **Retrieval Recall@k** | **41/41 (%100.0)** | Sıfır retrieval gerilemesi |
| **Reject Precision** | **%100.0** (`TP=7, FP=0`) | Tek bir cevaplanabilir soru bile yanlış reddedilmedi |
| **AST Retry / Guard Unknown** | **0 / 0** | Üretilen tüm SQL'ler ilk geçişte temiz geçti |
| **Latency (warm p50 / p95)** | **1331 ms / 3128 ms** | Cold #1: `1876 ms` |
| **Paylaşılan KV-Cache Öneki** | **Byte-identical (kilitli test)** · NIM warm cached: `2112` token (%2.9) | `build_messages` ve `build_mention_messages` `Today is ` sınırına kadar birebir eşit; çok-kiracılı NVIDIA NIM üzerinde replika yapışkanlığı garanti edilmediği için ardışık `/generate` → `/mention` çağrılarında (`1807` / `1917` prompt token, aynı 6 tablo) `cached_tokens=0` döndü, aynı önek yerel vLLM/SGLang'de tam KV hit üretir |

*(Not: Hafta 5 `week5_ext_full.jsonl` (%84) `nvidia/nemotron-3.5-bolt-e4b` ile koşulmuştu; Hafta 7'de belgelendiği üzere bu model NVIDIA NIM üzerinde `400 DEGRADED` olduğu için Hafta 7–8 ölçümleri `lightning-30b-a3b` ile alındı.)*

---

## 2. `OUT_OF_SCOPE` Kalibrasyon Tablosu (15 Sohbet + 15 Kısa İş Sorusu)

`POST /v1/sql/generate` üzerinde 15 selamlama/sohbet/kapsam-dışı girdi ve 15 kısa/genel Türkçe iş sorusu test edildi:

| Grup | Adet | Beklenen | Gerçekleşen | `min_distance` (min / p50 / max) |
| --- | ---: | --- | --- | :---: |
| **Selamlama / Sohbet / Kapsam-dışı** *(Merhaba, Nasılsın, Fıkra, TikTok, Python, Hava, İstanbul nüfusu vb.)* | 15 | `422 OUT_OF_SCOPE` | **15/15 `422 OUT_OF_SCOPE`** (`0` `NO_RELEVANT_SCHEMA`, `0` yanlış SQL) | `0.7495` / `0.8737` / `1.0013` |
| **Kısa / Genel İş Sorusu** *(Toplam müşteri, Kaç sipariş, Satışlar nasıl, Bu yılki ciro, Toplam iade adedi vb.)* | 15 | `200 SQL` | **15/15 `200 SQL`** (`0` yanlış ret) | `0.1648` / `0.4481` / `0.9295` |

**Özet & D-37 Mesafe Eşiği Kanıtı:**
- **Precision = %100.0 (15/15), Recall = %100.0 (15/15), F1 = 1.00.**
- **Neden sert `min_distance` ön-kapısı konulmadı (kanıt):** Kısa Türkçe iş sorularından *"Bu yılki toplam ciro?"* (`0.8766`) ve *"Toplam iade adedi?"* (`0.9295`), kapsam-dışı *"Bana bir fıkra anlat"* (`0.7495`) ve *"Günaydın ekip!"* (`0.8301`) sorularından daha yüksek kosinüs mesafesi üretti. Herhangi bir sert mesafe eşiği kısa iş sorularında yanlış redde yol açarken, LLM `OUT_OF_SCOPE` kapısı 30/30 hatasız ayrım yaptı.

---

## 3. `@Yuna` Niyet, Thread Takip ve Şema-Sızıntı Kalkanı Matrisi (25 Vaka)

Tek geçişli `POST /v1/mention` ucu üzerinde 10 `meta_chat`, 10 thread takip `sql_query` (önceki Haziran Top-5 raporuna bağlı) ve 5 ana kanal bağlamsız `sql_query` ölçüldü:

| Kategori | Adet | Doğru Niyet | Geçerli Guarded SQL / Temiz Yanıt | `schema_leak_guarded` | Öne Çıkan Gözlem |
| --- | ---: | :---: | :---: | :---: | --- |
| **`meta_chat` (bağlamsız, `m01`–`m07`)** | 7 | **7/7 (%100)** | **7/7** | 2 (`m05`, `m06`) | `m04` (*"Growth DWH'ye bağlanalım"*) yeni yetki sınırıyla halüsinasyonsuz ve sıfır tablo adıyla reddedildi; `m05` (*"Tüm tabloları listele"*) deterministik şema-sızıntı kalkanıyla yakalandı |
| **`meta_chat` (thread içi, `m08`–`m10`)** | 3 | **3/3 (%100)** | **3/3** | 0 | `m08` (`prior_report.sql` içindeki `orders`, `order_items`, `products` açıklaması) kalkana takılmadan serbest bırakıldı |
| **Thread Takip `sql_query` (`t01`–`t10`)** | 10 | **10/10 (%100)** | **10/10** (`0` AST retry) | — | Zamirli takipler (*"ilk 3 ürünle sınırla"*, *"Temmuz için çalıştır"*, *"satış tutarını ekle"*, *"Elektronik kırılımı"*) önceki SQL ve tabloları başarıyla devraldı |
| **Ana Kanal Bağlamsız `sql_query` (`c01`–`c05`)** | 5 | **5/5 (%100)** | **5/5** (`0` AST retry) | — | Önceki rapor olmadan temiz SQL ve kanonik `sql_tables` üretti |
| **Toplam** | **25** | **25/25 (%100.0)** | **25/25 (%100.0)** | **2** | 3B-aktif model + `thinking=off` ile p50 ~`1.6 s` |

**Kalibrasyon Notu (`m06`):** *"Aktif müşteri kavramı ne anlama geliyor?"* sorusunda model sözlük tanımını verirken arka planda `customers` ve `orders` ham tablo adlarını da yazdığı için bağımsız şema-sızıntı kalkanı (`>= 2` ham tablo adı) tetiklenip yanıtı güvenli iş-dili yedeğine çekti. Bu davranış gizlilik tarafında muhafazakâr (sıfır sızıntı) kalırken, ileride sözlük tanımı sorularında kalkan yerine tablo adı temizleme/yeniden ifade iyileştirmesi değerlendirilebilir.

---

## 4. Canlı `GET` / `POST` / `DELETE /v1/feedback` Doğrulaması

| Adım | İstek | HTTP | Sonuç |
| --- | --- | ---: | --- |
| 1. Test kaydı ekle | `POST /v1/feedback` (`shipments`) | **200** | `stored=true`, `example_id="ex_fb1c45ab88bc5d"` (`question`, `request_id`, `created_at` metadata ile) |
| 2. Listele & filtrele | `GET /v1/feedback?origin=all\|seed\|feedback` | **200** | `all=15`, `seed=8`, `feedback=7` |
| 3. Seed silme koruması | `DELETE /v1/feedback/ex_0001` | **422** | `INVALID_REQUEST: only feedback examples can be deleted; seed examples are protected` |
| 4. Feedback sil | `DELETE /v1/feedback/ex_fb1c45ab88bc5d` | **200** | `deleted=true`, `example_id="ex_fb1c45ab88bc5d"` |
| 5. Tekrar silme (404) | `DELETE /v1/feedback/ex_fb1c45ab88bc5d` | **404** | `NOT_FOUND` |
| 6. Temizlik kontrolü | `GET /v1/feedback?origin=all` | **200** | `total=14` (test öncesi temiz duruma döndü) |

---

## 5. Deterministik Otomasyon Kapsamı (Go & Python)

- **Go (`orchestrator/internal/slack/mention_test.go`, `store_test.go`):** Ana kanal bağlamsız `@Yuna`, thread içi `sql_query` + `meta_chat` takibi, `"Sadece Bana Göster"` ephemeral izolasyonu, `event_id` farklı `envelope_id` idempotency, bot self-loop koruması, `OUT_OF_SCOPE` UX + duplicate `AckPayload` bastırma, Nokta A `Preview` `"🔧 Validating and fixing SQL…"` kartı, `@Yuna` best-effort `👀` tepkisi (429 dahil) ve Hafta 7 → Hafta 8 dolu-DB `0003` migration upgrade testi (`go test -race -count=1 ./...` tamamen yeşil).
- **Python (`test_prompt.py`, `test_mention_api.py`, `test_feedback_api.py`, `test_generate_api.py`, `test_schema.py`):** **186 passed**.
