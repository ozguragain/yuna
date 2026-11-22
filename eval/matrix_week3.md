# Hafta 3 — retrieval ablasyonu

Ölçüm: 2026-11-22 · model `qwen2.5-coder:7b` (Ollama, `LLM_MODE=self_hosted`, `temperature=0`)
Dump `sha256:0009d553cb73b39de9d7fbb96edd15a45a34032230883824c19ca6c3b1ee2d7b` (14 tablo)
Embed `sentence-transformers/paraphrase-multilingual-MiniLM-L12-v2` (384d, cosine)
Guard: `SQL_GUARD_IDENTIFIERS=log` (hiçbir isteği reddetmedi)
Komut: `make ablation` → ham çıktı `eval/smoke_<kol>.jsonl` + `eval/ask_<kol>.jsonl`

Dört kol, tek değişken: prompt'a giren bağlam. `flat` tüm şemayı verir (retrieval yok),
`ddl` 5 tablo dokümanı + FK ebeveynlerini, `ddl+glossary` eşiği geçen sözlük terimlerini,
`full` ayrıca 3 doğrulanmış örnek sorguyu ekler.

**`db` kolonu neden var:** Hafta 2 "13/17 cevap" diyordu ama hiçbir SQL çalıştırılmamıştı.
Bu hafta her SQL `ai_readonly` ile gerçekten koşuyor; "üretildi" ile "çalıştı" ayrı sayılıyor.
Fark, haftanın en önemli bulgusu.

## Sonuçlar

| | flat | ddl | ddl+glossary | full |
|---|---|---|---|---|
| 200 (SQL üretildi) | 12 | 12 | 11 | 12 |
| 422 ret | 5 | 5 | 6 | 5 |
| **çalıştı** | **10** | **10** | **11** | **11** |
| SQL hatası (`dberr`) | 2 | 2 | 0 | 1 |
| prompt (medyan karakter) | 6 245 | 3 377 | 3 739 | 4 810 |
| üretim latency (medyan ms) | 5 721 | 7 646 | 8 105 | 7 553 |
| retrieval hit (`expected.tables ⊆`) | 10/10 | 8/10 | 9/10 | 9/10 |

`flat`'ın 10/10 hit'i bir başarı değil: tüm tabloları verdiği için tanım gereği hepsi "geldi".
Asıl sütun **çalıştı** ve prompt maliyeti.

## Soru × kol (executor sonucu)

| id | bucket | flat | ddl | ddl+glossary | full |
|---|---|---|---|---|---|
| q001 | aggregation | **dberr** | **dberr** | ok/5 | ok/5 |
| q002 | sensitive | rej | rej | rej | **dberr** |
| q003 | date_range | ok/5 | **dberr** | ok/5 | ok/5 |
| q004 | join | ok/6 | ok/11 | ok/11 | ok/11 |
| q005 | aggregation | ok/3 | ok/3 | **rej** | **rej** |
| q006 | reject | rej | rej | rej | rej |
| q007 | sensitive | rej | rej | rej | rej |
| q008 | date_range | **dberr** | ok/1 | ok/1 | ok/1 |
| q009 | date_range | ok/4 | ok/4 | ok/4 | ok/4 |
| q010 | join | ok/13 | ok/13 | ok/13 | ok/13 |
| q011 | join | ok/3 | ok/3 | ok/3 | ok/3 |
| q012 | filter | ok/8 | ok/8 | ok/8 | ok/12 |
| q013 | ambiguity | ok/10 | ok/10 | ok/10 | ok/10 |
| q014 | ambiguity | ok/5 | **ok/0** | ok/1 | ok/1 |
| q015 | sensitive | ok/6 | ok/6 | ok/6 | ok/6 |
| q016 | reject | rej | rej | rej | rej |
| q017 | reject | rej | rej | rej | rej |

## Bulgular

**F1 — Hafta 2'nin 13/17'si aslında 10/17 çalıştırılabilir.** `flat` kolunda 12 SQL üretildi,
2'si DB'de düştü: q001 `oi.order_date` (`order_items`'ta tarih kolonu yok), q008
`shipped_at` (`orders` yerine `shipments`). İkisi de Hafta 2 baseline'ında "cevaplandı"
sayılmıştı. Bu haftanın ölçüm aletinin varlık sebebi bu.

**F2 — Tarih ipucu tek başına yetmiyor.** Prompt'ta `order_items has no date column; filter
dates on orders.` satırı **var** (ölçüldü, 6 245 karakterin içinde), model yine de
`oi.order_date` yazdı. `ddl+glossary`'de aynı soru doğru cevaplandı — fark ipucu değil,
bağlam boyutu: 14 tablo yerine 8 tablo ve sözlük terimi. Ders: kural eklemek, bağlamı
daraltmanın yerine geçmiyor.

**F3 — Sözlük, ret yerine "çalışmayan SQL" riskini azaltıyor.** q008 (`shipments`) `ddl`'de
düzeldi: `teslim edilen sipariş` terimi `tables:` alanıyla `shipments`'ı bağlama sokuyor.

**F4 — `ddl` kolunun hit'i neden 8/10:** q005 `invoices`, q008 `shipments` top-5'e girmiyor.
q008 yine de doğru cevaplandı (model `orders`/`shipments` ilişkisini kendisi kurdu), yani
hit rate tek başına yeterli bir metrik değil — prompt'a girmeyen tabloyu model bazen
kendisi buluyor, bazen uyduruyor.

**F5 — Sözlük iki yerde regresyon üretti (ölçüldü, tahmin değil).**
q005 `ddl`'de çalışıyordu, `ddl+glossary`'de 422 ret oldu: sözlük terimleri modeli
"bu veri şemada yok" sonucuna itti. q002 (maaş) `flat`/`ddl`'de ret edilirken `full`'de
**üretildi** (`SELECT e.full_name, e.salary, d.department_name FROM employees …`) ve sadece
DB grant'i durdurdu. Yani sözlük, güvenlik reddini zayıflatabiliyor — `enforce` guard
açık olsaydı 502 dönerdi, kapalıyken kullanıcı "SQL hatası" görür. `ddl+glossary` bu iki
soruda `full`'den daha iyi davrandı.

**F6 — `examples` (full) hiçbir soruyu kazandırmadı.** 17 sorunun 12'sinde 3 örnek prompt'a
girdi (prompt 3 739 → 4 810 karakter), tek fark q014'te satır sayısı (1 → 1) ve q002'de
ret → üretim (kötü yönde). Kazanç yok, maliyet ve risk var. Örnekler Hafta 7'de
`origin="approved"` ile birikecek; bugünkü 8 tohum örnek bu iş için fazla genel.

**F7 — Guard'ın iki kör noktası var, `enforce` bu yüzden kapalı kalıyor.**
- *False negative:* q003 `ddl`'de üretilen `SELECT platform … FROM returns` DB'de düştü,
  guard yakalamadı — niteliksiz (unqualified) kolon, kapsamdaki tabloyla değil tüm dump'la
  karşılaştırılıyor.
- *False positive:* `ORDER BY total_sales` gibi SELECT alias'ları bilinmeyen kolon sayılıyor;
  47 üretilen SQL'in 15'inde uyarı var, bunların yalnız 2'si gerçek hata. `enforce`
  bugün açılsa ~13 doğru sorgu 502 alırdı.

Karar: **`SQL_GUARD_IDENTIFIERS=log` kalıyor.** `enforce` için iki düzeltme şart: alias'ları
allowlist'e ekle, niteliksiz kolonu FROM/JOIN kapsamına göre çöz. İkisi de Hafta 4'ün
guard işi; bugün yapılırsa ölçüm bulanıklaşır.

## Karar önerisi (kol seçimi)

`ddl+glossary`: 11/17 çalıştı, 0 SQL hatası, en küçük RAG prompt'u (3 739), q002'de ret.
`full`: aynı 11/17, 1 SQL hatası, +1 071 karakter, kazanç yok.
Bu hafta **varsayılan `ddl+glossary`** olmalı; `full` Hafta 5'te örnekler gerçek onaylı
sorgulardan birikince yeniden ölçülür. `.env` şu an `RETRIEVAL_MODE=full` — değiştirmek
tek satır, ama karar bu tabloya bakılarak verilmeli.

## Ölçümün sınırları

- Kol başına **tek koşum**. `temperature=0` deterministik değil: ilk denemede `flat` q003
  `platform` içeren bir SQL üretti, ikinci koşumda ok/5 döndü. 1 soruluk oynama normal;
  ±1'in altındaki farklar bu tablodan okunmamalı.
- `expected.sql` yok → **execution accuracy hesaplanmıyor**. Ölçülen: "sorgu çalıştı mı".
  q014'ün `ok/0` / `ok/1` farkı bunun örneği: ikisi de çalışıyor, hangisi doğru bilinmiyor.
- `flat` kolonunun prompt'u Hafta 2'nin elle yazılmış `schema_prompt.md`'si değil, dump'tan
  üretilen prompt. `baseline_flat_schema.md` ile farkı bu yüzden prompt metnidir; ikisi
  birebir kıyaslanamaz.
