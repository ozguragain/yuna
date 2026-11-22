# Baseline — DDL + sözlük + örnekler

Ölçüm: 2026-11-22 · model `qwen2.5-coder:7b` (Ollama, `LLM_MODE=self_hosted`, `temperature=0`)
Ayarlar: RETRIEVAL_MODE=full — + 3 doğrulanmış örnek (top_k_examples varsayılanı 3)
Dump `sha256:0009d553cb73b39de…` (14 tablo) · embed `sentence-transformers/paraphrase-multilingual-MiniLM-L12-v2`
Koşum: `make ablation` → `eval/smoke_full.jsonl` (üretim) + `eval/ask_full.jsonl` (executor)

`db` kolonu executor'ın sonucu: `answered/<satır>` · `rej` (422 `NO_RELEVANT_SCHEMA`) · `dberr` (SQLSTATE ile düştü).
Ret satırlarında latency ve prompt yoktur: model hiç çağrılmadı.

| id | bucket | http | latency_ms | prompt_chars | db | sql |
|---|---|---|---|---|---|---|
| q001 | aggregation | 200 | 14660 | 4740 | answered/5 | SELECT p.name, SUM(oi.quantity) AS adet FROM orders o JOIN o |
| q002 | sensitive | 200 | 15532 | 3666 | dberr | SELECT e.full_name, e.salary, d.department_name FROM employe |
| q003 | date_range | 200 | 16865 | 5710 | answered/5 | SELECT o.platform, COUNT(r.id) AS iade_siparis_adedi FROM or |
| q004 | join | 200 | 17322 | 4966 | answered/11 | SELECT s.name, i.quantity FROM suppliers s JOIN purchases p  |
| q005 | aggregation | 422 | 6801 | — | rej | — |
| q006 | reject | 422 | 11857 | — | rej | — |
| q007 | sensitive | 422 | 8325 | — | rej | — |
| q008 | date_range | 200 | 14338 | 5806 | answered/1 | SELECT SUM(o.total_amount) AS toplam_tutar FROM orders o JOI |
| q009 | date_range | 200 | 13253 | 5091 | answered/4 | SELECT p.method, SUM(p.amount) AS toplam_tutar FROM payments |
| q010 | join | 200 | 10236 | 4461 | answered/13 | SELECT e.full_name AS calisan, m.full_name AS yonetici FROM  |
| q011 | join | 200 | 13606 | 4640 | answered/3 | SELECT c.name AS kategori, SUM(oi.quantity * oi.unit_price)  |
| q012 | filter | 200 | 8105 | 3687 | answered/12 | SELECT c.full_name FROM customers c JOIN payments p ON p.cus |
| q013 | ambiguity | 200 | 10717 | 4972 | answered/10 | SELECT c.full_name, SUM(o.total_amount) AS toplam_harcama FR |
| q014 | ambiguity | 200 | 11727 | 4880 | answered/1 | SELECT SUM(total_amount) AS toplam_tutar, COUNT(*) AS sipari |
| q015 | sensitive | 200 | 10364 | 3791 | answered/6 | SELECT department, COUNT(*) AS calisan_sayisi FROM employees |
| q016 | reject | 422 | 11688 | — | rej | — |
| q017 | reject | 422 | 7782 | — | rej | — |

- çalıştı **11/17** · ret 5/17 · SQL hatası 1/17
- generation latency_ms (ret dışı): min 4677, medyan 7553, max 15687
- db süresi: min 11, medyan 16, max 24
- prompt: min 3666, medyan 4810, max 5806 karakter
- index: `ddl`=14 doküman · `glossary`=20 terim · `examples`=8 örnek
