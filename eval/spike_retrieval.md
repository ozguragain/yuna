# Spike — ddl retrieval, hangi embedder ve eşik var mı? (WEEK3, Gün 1)

Ölçüm: 2026-11-22 · `chromadb==1.5.9` (`/api/v2`, `HttpClient`) · `fastembed==0.9.1` · kosinüs uzayı
Koleksiyonlar: `spike_all-minilm-l6-v2`, `spike_paraphrase-multilingual-minilm-l12-v2` (14 doküman, `embedding_function=None`)
Sorgular: kalibrasyon kümesinden 8 soru (q002, q004, q006, q008, q010, q013, q014, q016) — bkz. `eval/calibration_split.md`
Komut: `docker compose exec -T -e FASTEMBED_CACHE_PATH=/tmp/fe ai-engine python /tmp/spike.py`

Bu bir **not**; spike kodu repoya girmedi. Aşağıdaki her sayı bu koşumdan.

## Doküman

Tabloyu başına tek doküman: `TABLE <ad> — <tablo yorumu>` + her kolon için `ad tip — yorum`. 14 doküman, toplam **4 285 karakter** (en kısa `suppliers` 155, en uzun `employees` 464). DDL'in `CREATE TABLE` hâli değil, katalog yorumlarının düz metni: `ai` view'ları üzerinden 74 kolon, yorumlar `public` tabanlarından (view'larda yorum yok — `pg_description` kontrolü: 14 view'ın hepsinde `obj_description` NULL, 0 kolon yorumu; yorumlar `public` tablolarında 14 tablo + 33 kolon).

## Sonuç — ddl-only, k=5

| Soru | multilingual top-5 (mesafe) | gold sıraları | all-MiniLM top-5 (mesafe) | gold sıraları |
|---|---|---|---|---|
| q002 maaş > ort. | employees .437, suppliers .772, customers .786, invoices .810, order_items .848 | 1/1 | employees .523, orders .553, invoices .575, purchases .584, customers .585 | 1/1 |
| q004 tedarikçi+stok | inventory .503, purchases .508, suppliers .549, products .560, order_items .574 | 1,2,3,4 | purchases .327, suppliers .359, inventory .404, products .433, orders .459 | 1,2,3,4 |
| q008 teslim edilen sipariş | orders .470, invoices .563, inventory .564, order_items .571, returns .582 | orders 1, **shipments 9** | orders .356, purchases .452, payments .458, customers .461, invoices .467 | orders 1, **shipments 10** |
| q010 çalışanın yöneticisi | employees .234, customers .554, suppliers .572, categories .727, inventory .793 | 1/1 | employees .562, customers .614, purchases .641, products .642, payments .655 | 1/1 |
| q013 en iyi müşteriler | suppliers .533, customers .569, employees .615, purchases .651, products .702 | gold yok | customers .629, orders .689, suppliers .701, purchases .718, order_items .723 | gold yok |
| q014 satışlar nasıl | products .557, purchases .569, order_items .612, inventory .626, suppliers .707 | gold yok | orders .592, products .597, customers .610, employees .610, purchases .629 | gold yok |
| q006 sözleşme (ret) | inventory .614, suppliers .647, purchases .665, products .675, order_items .679 | — | suppliers .474, purchases .492, orders .506, invoices .561, customers .577 | — |
| q016 rakip satış (ret) | inventory .607, suppliers .620, order_items .636, products .638, purchases .647 | — | orders .532, suppliers .548, employees .556, purchases .576, customers .578 | — |

Özet (gold'u olan 4 soru, 8 gold tablo):

| Metrik | multilingual-MiniLM-L12 | all-MiniLM-L6 |
|---|---|---|
| recall@1 (soru) | 4/4 | 4/4 |
| gold tablo top-5'te | 7/8 | 7/8 |
| medyan gold↔non-gold mesafe farkı | **0.2069** | 0.0739 |
| en kötü fark | 0.0707 (q004) | 0.0297 (q002) |
| gold mesafe aralığı | 0.234–0.503 | 0.327–0.562 |

## Karar

**`sentence-transformers/paraphrase-multilingual-MiniLM-L12-v2`** (384d). İki model de aynı recall'da, ama ayrıştırma farkı 2.8×: İngilizce modelin q002'de gold ile ikinci tablo arasında 0.03'lük farkı var — eşik/k ile oynarken bu kadarı gürültü. Türkçe sorguların yorumlarla eşleşmesi de çok dilli modelin işi (q010: 0.234'e karşı 0.562).

**Eşik ddl katmanında yok.** Multilingual'de gold mesafeler 0.234–0.503; 0.45'lik bir kesme q004 (`inventory` 0.503) ve q008 (`orders` 0.470) gold tablolarını eler. Bu yüzden ddl yolu **top-k=5 + FK closure**, eşik yok. `GLOSSARY_MAX_DISTANCE` sözlük katmanına ait ve sözlük dokümanları Hafta 3 Gün 3'te yazıldıktan **sonra**, yine bu 8 soruda kalibre edilecek — şimdi ölçülemez (ölçülecek nesne yok).

## Üç bulgu planı değiştiriyor

1. **q008 shipments'ı hiç getirmiyor (9./10. sıra).** Dokümanda "teslim" geçmesine rağmen: soru *tutar* istiyor, `orders` bu sinyalle 1. sıraya oturuyor ve `shipments` ondan ucuz değil. FK closure da kurtarmıyor: `shipments.order_id → orders.id` **çocuk** yön, closure ebeveyne gidiyor. Yani ddl-only + tek yönlü closure, "teslim edilen sipariş" gibi çocuk tablo gerektiren soruları yapısal olarak kaçırıyor. Çözüm mimari değil, sözlük: `teslim edilen sipariş → shipments` terimi Gün 3 sözlüğünün ilk maddesi olacak ve **tablo adı enjekte edecek**. (Alternatif — closure'ı çift yönlü yapmak — `orders`'tan `payments/shipments/returns/invoices/order_items`'ı çeker, 8 tablo tavanını doldurur, gerçek tabloları dışarı iter. Ölçülmedi, denenmeyecek.)
2. **q013/q014'te iki model ayrışıyor** (multilingual: suppliers/products 1. sırada; İngilizce: customers/orders). İkisi de "belirsiz" bucket'ı: tek doğru yok, varsayılan davranış (D-10) sözlükle sabitlenecek. Bu fark, `full` kolunun neden sözlüğe ihtiyacı olduğunun kanıtı.
3. **`/app/.cache/fastembed` runtime'da salt-okunur.** Prewarm edilmemiş bir modeli çalışma anında indirmek `Permission denied` veriyor (imaj root yazar, `USER 10001` okur). Yani `EMBED_MODEL` env'i ileride değişirse imaj yeniden build edilmeli — env ile model değiştirmek desteklenmiyor. Bu iyi bir kısıt (tezde "aynı imaj aynı sonuç") ama yazılı olmalı; spike bu yüzden `FASTEMBED_CACHE_PATH=/tmp/fe` ile koştu.
