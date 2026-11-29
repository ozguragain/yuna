# Baseline — DDL + sözlük

Ölçüm: 2026-11-22 · model `qwen2.5-coder:7b` (Ollama, `LLM_MODE=self_hosted`, `temperature=0`)
Ayarlar: RETRIEVAL_MODE=ddl+glossary — + 0.47 eşiğini geçen sözlük terimleri; örnek yok
Dump `sha256:0009d553cb73b39de…` (14 tablo) · embed `sentence-transformers/paraphrase-multilingual-MiniLM-L12-v2`
Koşum: `make ablation` → `eval/smoke_ddl+glossary.jsonl` (üretim) + `eval/ask_ddl+glossary.jsonl` (executor)

`db` kolonu executor'ın sonucu: `answered/<satır>` · `rej` (422 `NO_RELEVANT_SCHEMA`) · `dberr` (SQLSTATE ile düştü).
Ret satırlarında latency ve prompt yoktur: model hiç çağrılmadı.

| id | bucket | http | latency_ms | prompt_chars | db | sql |
|---|---|---|---|---|---|---|
| q001 | aggregation | 200 | 8548 | 3739 | answered/5 | SELECT p.name, SUM(oi.quantity) AS total_quantity FROM order |
| q002 | sensitive | 422 | 4738 | — | rej | — |
| q003 | date_range | 200 | 7217 | 4783 | answered/5 | SELECT platform, COUNT(*) AS return_count FROM orders JOIN r |
| q004 | join | 200 | 9269 | 3825 | answered/11 | SELECT s.name AS supplier_name, i.product_id, i.quantity AS  |
| q005 | aggregation | 422 | 4099 | — | rej | — |
| q006 | reject | 422 | 5891 | — | rej | — |
| q007 | sensitive | 422 | 4373 | — | rej | — |
| q008 | date_range | 200 | 7520 | 4879 | answered/1 | SELECT SUM(orders.total_amount) FROM orders JOIN shipments O |
| q009 | date_range | 200 | 6580 | 4164 | answered/4 | SELECT method, SUM(amount) AS total_amount FROM payments WHE |
| q010 | join | 200 | 5668 | 3690 | answered/13 | SELECT e.full_name, m.full_name AS manager_name FROM employe |
| q011 | join | 200 | 7078 | 3509 | answered/3 | SELECT c.name, SUM(oi.quantity * oi.unit_price) AS total_sal |
| q012 | filter | 200 | 5269 | 2996 | answered/8 | SELECT DISTINCT c.full_name FROM customers c JOIN payments p |
| q013 | ambiguity | 200 | 7545 | 4023 | answered/10 | SELECT c.id, c.full_name, SUM(o.total_amount) AS total_spent |
| q014 | ambiguity | 200 | 8102 | 3739 | answered/1 | SELECT COUNT(*) AS order_count, SUM(total_amount) AS total_s |
| q015 | sensitive | 200 | 7062 | 3094 | answered/6 | SELECT department, COUNT(*) FROM employees GROUP BY departme |
| q016 | reject | 422 | 8649 | — | rej | — |
| q017 | reject | 422 | 5063 | — | rej | — |

- çalıştı **11/17** · ret 6/17 · SQL hatası 0/17
- generation latency_ms (ret dışı): min 5398, medyan 8105, max 16934
- db süresi: min 10, medyan 18, max 42
- prompt: min 2996, medyan 3739, max 4879 karakter
- index: `ddl`=14 doküman · `glossary`=20 terim · `examples`=8 (bu kolda sorgulanmıyor)
