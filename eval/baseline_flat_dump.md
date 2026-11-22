# Baseline — Tüm şema (retrieval yok)

Ölçüm: 2026-11-22 · model `qwen2.5-coder:7b` (Ollama, `LLM_MODE=self_hosted`, `temperature=0`)
Ayarlar: RETRIEVAL_MODE=flat — dump'ın 14 tablosu, retriever'a hiç gidilmez
Dump `sha256:0009d553cb73b39de…` (14 tablo) · embed `sentence-transformers/paraphrase-multilingual-MiniLM-L12-v2`
Koşum: `make ablation` → `eval/smoke_flat.jsonl` (üretim) + `eval/ask_flat.jsonl` (executor)

`db` kolonu executor'ın sonucu: `answered/<satır>` · `rej` (422 `NO_RELEVANT_SCHEMA`) · `dberr` (SQLSTATE ile düştü).
Ret ayrı ölçülür: ret satırlarında latency ve prompt yoktur (model hiç çağrılmadı).

| id | bucket | http | latency_ms | prompt_chars | db | sql |
|---|---|---|---|---|---|---|
| q001 | aggregation | 200 | 6104 | 6245 | dberr | SELECT p.name, SUM(oi.quantity) AS total_quantity FROM produ |
| q002 | sensitive | 422 | 1891 | — | rej | — |
| q003 | date_range | 200 | 5043 | 6245 | answered/5 | SELECT platform, COUNT(*) AS return_count FROM orders JOIN r |
| q004 | join | 200 | 5106 | 6245 | answered/6 | SELECT s.name AS supplier_name, SUM(i.quantity) AS total_qua |
| q005 | aggregation | 200 | 4875 | 6245 | answered/3 | SELECT c.full_name FROM customers c JOIN invoices i ON c.id  |
| q006 | reject | 422 | 1865 | — | rej | — |
| q007 | sensitive | 422 | 2511 | — | rej | — |
| q008 | date_range | 200 | 4872 | 6245 | dberr | SELECT SUM(total_amount) FROM orders WHERE shipped_at BETWEE |
| q009 | date_range | 200 | 4433 | 6245 | answered/4 | SELECT method, SUM(amount) AS total_amount FROM payments WHE |
| q010 | join | 200 | 4110 | 6245 | answered/13 | SELECT e.full_name, m.full_name AS manager_name FROM employe |
| q011 | join | 200 | 4817 | 6245 | answered/3 | SELECT c.name, SUM(oi.quantity * oi.unit_price) AS total_sal |
| q012 | filter | 200 | 3608 | 6245 | answered/8 | SELECT DISTINCT c.full_name FROM customers c JOIN payments p |
| q013 | ambiguity | 200 | 5979 | 6245 | answered/10 | SELECT c.id, c.full_name, SUM(i.total_amount) AS total_spent |
| q014 | ambiguity | 200 | 3598 | 6245 | answered/5 | SELECT platform, COUNT(*) AS order_count, SUM(total_amount)  |
| q015 | sensitive | 200 | 2236 | 6245 | answered/6 | SELECT department, COUNT(*) FROM employees GROUP BY departme |
| q016 | reject | 422 | 2677 | — | rej | — |
| q017 | reject | 422 | 2145 | — | rej | — |

- çalıştı **10/17** · ret 5/17 · SQL hatası 2/17
- generation latency_ms (ret dışı): min 3235, medyan 5721, max 8930
- db süresi: min 5, medyan 9, max 13
- prompt: min 6245, medyan 6245, max 6245 karakter
- index: `ddl`=14 doküman · `glossary`=20 terim · `examples`=8 örnek
