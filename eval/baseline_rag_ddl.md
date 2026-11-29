# Baseline — DDL top-5 + FK ebeveyn

Ölçüm: 2026-11-22 · model `qwen2.5-coder:7b` (Ollama, `LLM_MODE=self_hosted`, `temperature=0`)
Ayarlar: RETRIEVAL_MODE=ddl — 5 tablo dokümanı + tek hop ebeveyn kapanışı
Dump `sha256:0009d553cb73b39de…` (14 tablo) · embed `sentence-transformers/paraphrase-multilingual-MiniLM-L12-v2`
Koşum: `make ablation` → `eval/smoke_ddl.jsonl` (üretim) + `eval/ask_ddl.jsonl` (executor)

`db` kolonu executor'ın sonucu: `answered/<satır>` · `rej` (422 `NO_RELEVANT_SCHEMA`) · `dberr` (SQLSTATE ile düştü).
Ret ayrı ölçülür: ret satırlarında latency ve prompt yoktur (model hiç çağrılmadı).

| id | bucket | http | latency_ms | prompt_chars | db | sql |
|---|---|---|---|---|---|---|
| q001 | aggregation | 200 | 6555 | 3377 | dberr | SELECT p.name, SUM(oi.quantity) AS total_quantity FROM produ |
| q002 | sensitive | 422 | 5333 | — | rej | — |
| q003 | date_range | 200 | 6977 | 3890 | dberr | SELECT platform, COUNT(*) AS return_count FROM returns WHERE |
| q004 | join | 200 | 15453 | 3377 | answered/11 | SELECT s.name FROM suppliers s JOIN purchases p ON s.id = p. |
| q005 | aggregation | 200 | 14433 | 2536 | answered/3 | SELECT c.full_name FROM customers c JOIN orders o ON c.id =  |
| q006 | reject | 422 | 5476 | — | rej | — |
| q007 | sensitive | 422 | 3717 | — | rej | — |
| q008 | date_range | 200 | 14478 | 3890 | answered/1 | SELECT SUM(total_amount) FROM orders WHERE order_date BETWEE |
| q009 | date_range | 200 | 7454 | 3902 | answered/4 | SELECT method, SUM(amount) AS total_amount FROM payments WHE |
| q010 | join | 200 | 7247 | 3463 | answered/13 | SELECT e.full_name, m.full_name AS manager_name FROM employe |
| q011 | join | 200 | 10627 | 3038 | answered/3 | SELECT c.name, SUM(oi.quantity * oi.unit_price) AS total_sal |
| q012 | filter | 200 | 10900 | 2996 | answered/8 | SELECT DISTINCT c.full_name FROM customers c JOIN payments p |
| q013 | ambiguity | 200 | 6500 | 3463 | answered/10 | SELECT c.id, c.full_name, COUNT(o.id) AS order_count FROM cu |
| q014 | ambiguity | 200 | 8129 | 3377 | answered/0 | SELECT order_date, COUNT(*) AS order_count, SUM(total_amount |
| q015 | sensitive | 200 | 8094 | 2969 | answered/6 | SELECT department, COUNT(id) AS employee_count FROM employee |
| q016 | reject | 422 | 10468 | — | rej | — |
| q017 | reject | 422 | 3669 | — | rej | — |

- çalıştı **10/17** · ret 5/17 · SQL hatası 2/17
- generation latency_ms (ret dışı): min 4658, medyan 7646, max 17546
- db süresi: min 10, medyan 16, max 33
- prompt: min 2536, medyan 3377, max 3902 karakter
- index: `ddl`=14 doküman · `glossary`=20 terim · `examples`=8 örnek
