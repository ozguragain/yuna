# External API smokeu — NVIDIA NIM (WEEK4, §0.2)

Ölçüm: 2026-11-29 · sağlayıcı **NVIDIA NIM** (`https://integrate.api.nvidia.com/v1`) · `ai-engine` imajı `docker compose build` sonrası
Amaç: harici model yolunu haftanın ilk saatinde kanıtlamak — sonra `self_hosted`'a dönmek.

`.env` (yalnız bu dört satır değişti):

```env
LLM_MODE=external_api
LLM_BASE_URL=https://integrate.api.nvidia.com/v1
LLM_MODEL=nvidia/nemotron-3.5-bolt-e4b
LLM_API_KEY=nvapi-...
```

## Model seçimi — ölçülen

Aynı istek (kısa JSON talimatı, `max_tokens=256`, `temperature=0`), host'tan doğrudan API'ye:

| Model | Süre | `completion_tokens` | reasoning | Sonuç |
|---|---|---|---|---|
| `z-ai/glm-5.3-flash` | **109.8 s** (soğuk) / 134.9 s (sıcak) | 33 | 33 | content `ok`, ama saniyede 0.25 token |
| `nvidia/nemotron-3.5-bolt-e4b` | **1.1 s** | 24 | 0 | temiz JSON |
| `nvidia/nemotron-3.5-super-vl-120b-a12b` | 1.4 s | 122 | 97 | temiz JSON |
| `nvidia/nemotron-3.5-lightning-30b-a3b` | 3.0 s | 256 | 256 | `finish=length`, **content `null`** |
| `minimaxai/minimax-m3.1-flash` | 26.0 s | 38 | 18 | temiz JSON |
| `google/gemma-3-12b-it` | 0.3 s | — | — | **HTTP 404** (listede var, serviste yok) |

Hesap 30 model görüyor (`/models`); bunların 6'sı embed/guard modeli, `qwen`/`deepseek`/`llama-3.3` id'leri bu hesapta yok.

Seçim: **`nvidia/nemotron-3.5-bolt-e4b`** — reasoning üretmiyor, 1 s'de cevaplıyor, JSON'u bozmuyor.

## İlk deneme neden düştü

`LLM_MODEL=z-ai/glm-5.3-flash` ile `docker compose up -d --force-recreate --wait ai-engine` → container **exit 3**:

```
app/main.py:40   client.probe(PROBE_TIMEOUT_S)
app/llm/openai_compat.py:111  LLMError("LLM_TIMEOUT","timeout","LLM timed out: The read operation timed out")
RuntimeError: LLM self-test failed (timeout)
```

`PROBE_TIMEOUT_S` `app/main.py` içinde **sabit 30 s**. glm-5.3-flash'in soğuk cevabı 109.8 s → boot hiç şansı yok. Model değişince aynı komut healthy döndü.

## 17 golden soru — yerel vs harici (`RETRIEVAL_MODE=full`)

| Koşum | Üretim | DB hatası | Ret | Latency medyan | En yavaş |
|---|---|---|---|---|---|
| `eval/ask_full.jsonl` (qwen2.5-coder:7b) | 11 answered | **1** (q002) | 5 (4 doğru + q005) | 7 554 ms | 15 687 ms |
| `eval/ask_external_full.jsonl` (nemotron-3.5-bolt-e4b) | 11 answered | **0** | 6 (5 doğru + q005) | **1 229 ms** | **2 482 ms** |

- **q002** (maaş sorusu, şema dışı): yerel model SQL üretip grant'a takıldı (`db_error`), harici model **reddetti**. Hafta 2'den beri "grant yakalıyor" denen hata sınıfı, model değişince kayboldu — guard'ın yedeği değil, modelin davranışıydı.
- **q005** iki modelde de yanlış reddedildi → sözlük/prompt sorunu, model sorunu değil.
- `make ask Q="2025 Haziran ayında en çok satan 5 ürün?"` → `o.order_date`, `DATE '2025-06-01' … '2025-07-01'`, 5 satır, 42 ms DB, **1 828 ms** üretim. Hafta 3'te aynı soru flat kolda `oi.order_date` yazmıştı; bu model tarih ipucunu doğru uyguladı.

## Bulgular (kapının çıkardığı işler)

1. **`PROBE_TIMEOUT_S` yapılandırılamıyor.** Harici sağlayıcıların soğuk başlangıcı 30 s'yi aşabiliyor; boot hatası "model bozuk" gibi görünüyor. `LLM_PROBE_TIMEOUT_S` env'i gerekli (varsayılan 30 s, harici için 120 s).
2. **`max_tokens` tek düğme.** Reasoning modeli bütçeyi düşünmeye harcarsa cevap `content: null` + `finish_reason: length` geliyor; `_completion` bunu genel "malformed" sayıyor. "Bütçe düşünmeye gitti, `LLM_MAX_TOKENS`'ı yükselt" diyen ayrı bir tanı gerekli.
3. **`/models` servis edilebilirliği kanıtlamıyor.** `gemma-3-12b-it` listede, chat'te 404. `check_models()` tek başına yetmez; asıl kapı ping probe'u — doğru tasarlanmış.

## Geri alma

```env
LLM_MODE=self_hosted
LLM_BASE_URL=http://host.docker.internal:11434/v1
LLM_MODEL=qwen2.5-coder:7b
LLM_API_KEY=
```

`docker compose up -d --force-recreate --wait ai-engine` sonrası `/healthz` → `llm_mode: self_hosted`.

Not: `-json` çıktısında hangi tabloların seçildiği **yok** (`columns`/`rows` var). `expected.tables` kontrolü bu araçla yapılamaz; Hafta 5'in `run_eval.py`'si `context_refs.tables`'ı yazacak.
