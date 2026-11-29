# Kalibrasyon / doğrulama ayrımı — kilitli (WEEK3, Gün 1)

Yazıldı: 2026-11-22 · **ilk ölçümden önce** yazıldı, sonuçlar görülmeden kilitlendi.
Kaynak: `eval/golden_set.yaml` (17 soru). Bu dosya değişirse gerekçesi commit mesajında olmalı.

## Ayrım

| Küme | Sorular | n |
|---|---|---|
| **Kalibrasyon** (ayar burada) | q002, q004, q006, q008, q010, q013, q014, q016 | 8 |
| **Doğrulama** (dokunulmaz) | q001, q003, q005, q007, q009, q011, q012, q015, q017 | 9 |

Kapsanan davranışlar (kalibrasyon): hassas kolon reddi (q002), 4 tablo join (q004), kapsam dışı ret (q006), tarih aralığı + uydurma kolon riski (q008), self-join (q010), belirsizlik varsayılanı ×2 (q013, q014), şemada olmayan veri reddi (q016).

Doğrulamaya saklananlar: 3 tablo aggregation (q001), date_range (q003), 2 tablo aggregation (q005), hassas kolon reddi (q007), payments (q009), 3 tablo join (q011), filter (q012), group-by (q015), ret (q017).

## Ne ayarlanabilir, nerede

- `GLOSSARY_MAX_DISTANCE`, `ddl` top-k, FK closure üst sınırı: **yalnız** kalibrasyon kümesinde.
- `SQL_GUARD_IDENTIFIERS` = `enforce` kararı: 0 false positive şartı **tüm** 17 soruda (kapı, ayar değil).
- Prompt metni (kural cümleleri): 17 sorunun tamamı serbest — bu bir retrieval ayarı değil, ürün metni.
- Doğrulama kümesi Hafta 5'e kadar **yalnız ölçüm** için koşulur; bir sonuç yüzünden eşik/k/prompt değiştirilirse bu dosyada not düşülür ve o soru kalibrasyona taşınır (dürüst kayıt).

## Bilinçli asimetri

Kalibrasyonda `aggregation` bucket'ı yok. Sebep: ayarlanan iki düğme (top-k, mesafe eşiği) **retrieval** düğmeleri; aggregation ise SQL ifadesi kalitesiyle ilgili ve prompt kuralları zaten 17 soruda serbestçe iyileştirilebiliyor. Tezde bu sınır yazılacak; sonradan "aggregation'da da kalibre ettim" denmeyecek.

## Notlar

- `golden_set.yaml`'da `expected.outcome: reject` 5 soruda var: q002, q006, q007, q016, q017. Hafta 2 baseline'ı "4/4 doğru red" diyor çünkü q002'yi cevapladı (`employees.salary` uydurdu) — yani **5 reddin 4'ü** doğruydu. Hafta 3'te payda 5.
- `expected.tables` q006/q013/q014/q016/q017'de boş: ilk ikisi ret, q013/q014 belirsizlik (varsayılanla cevaplanır), q017 kapsam dışı. Hit rate yalnız `expected.tables` dolu 12 soruda hesaplanır.
