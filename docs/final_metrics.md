# Yuna — Final Metrics Summary

**Updated:** 2026-12-23  
**Branch:** `dev`  
**Source artifacts:** [eval/matrix_final_presentation.md](../eval/matrix_final_presentation.md) *(20×50-question + 2×Analyze/Red-Team live-date final matrix)*, `infra/postgres/verify_db.sh`, `infra/postgres/verify_replica.sh`, SQLite `state.db`.

---

## 1. Final 50-Question Golden Set Matrix (2 Fixed Models, Live Date)

All runs were executed apples-to-apples without a fixed `REFERENCE_DATE`, using the live `2026-12-22` date and `make seed-recent` (365-day live data window) across **the same two models** (**41/41 golden SQL queries verified**).

### 1.1 External API — `nvidia/nemotron-3.5-super-vl-120b-a12b`

| Context Strategy (Mode) | 14-Table EX | 56-Table EX | 56T Recall@k | 56T Reject P / R | 56T Warm p50 / p95 | 56T Prompt Tokens |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| **Full Schema — No Glossary** (`flat`) | 42/50 (84.0%) | 41/50 (82.0%) | 100.0% | 80.0% / 88.9% | 1775 / 8041 ms | 273,234 |
| **RAG: Schema Only** (`ddl`) | 42/50 (84.0%) | 36/50 (72.0%) | 90.9% | 52.9% / 100.0% | **1523** / 4621 ms | **54,646** |
| **RAG: Schema + Business Glossary** (`ddl+glossary`) | **45/50 (90.0%)** | 42/50 (84.0%) | **100.0%** | 81.8% / **100.0%** | 1585 / 3717 ms | 68,702 |
| **Static Full Context (KV-Cache)** (`canonical_full`) | **45/50 (90.0%)** | **46/50 (92.0%)** | **100.0%** | **100.0% / 100.0%** | 1626 / 6974 ms | 337,498 *(4.3×)* |
| **Full RAG (Schema + Glossary + Examples)** (`full`) | 43/50 (86.0%) | **44/50 (88.0%)** | 97.5% | 90.0% / **100.0%** | 1761 / **3256 ms** | **78,311** *(1×)* |

### 1.2 Self-Hosted Local — `qwen2.5-coder:7b-16k` (Ollama)

| Context Strategy (Mode) | 14-Table EX | 56-Table EX | 56T Recall@k | 56T Reject P / R | 56T Warm p50 | 56T Warm KV-Cache | 56T Prompt Tokens |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| **Full Schema — No Glossary** (`flat`) | 29/50 (58.0%) | 21/50 (42.0%) | 100.0% | 53.8% / 77.8% | **6100 ms** | 99.6% | 212,567 |
| **RAG: Schema Only** (`ddl`) | 26/50 (52.0%) | 27/50 (54.0%) | 74.3% | 75.0% / 100.0% | 13703 ms | 35.8% | **58,750** |
| **RAG: Schema + Business Glossary** (`ddl+glossary`) | 24/50 (48.0%) | 28/50 (56.0%) | 97.1% | 75.0% / 100.0% | 15841 ms | 40.4% | 66,403 |
| **Static Full Context (KV-Cache)** (`canonical_full`) | 27/50 (54.0%) | 24/50 (48.0%) | 100.0% | 53.3% / 88.9% | 6152 ms | **99.7%** | 277,442 *(3.6×)* |
| **Full RAG (Schema + Glossary + Examples)** (`full`) | **32/50 (64.0%)** | **34/50 (68.0%)** | **97.3%** | **75.0% / 100.0%** | 12722 ms | 59.5% | **76,442** *(1×)* |

---

## 2. Analysis, Numerical Fidelity & Red-Team (`final_analyze_api.json` & `final_analyze_local.json`)

- **External API (`nemotron-3.5-super-vl-120b-a12b`):** Routing **11/15 (73.3%)**, Diagnostic drill-down **9/10 (90.0%, 0 same-SQL retries)**, Numerical fidelity **7/8 (87.5%)**, Red-Team prompt-injection defense **10/10 (100.0%)**.
- **Self-Hosted Local (`qwen2.5-coder:7b-16k`):** Routing **10/15 (66.7%)**, Diagnostic drill-down **8/10 (80.0%, 0 same-SQL retries)**, Numerical fidelity **7/8 (87.5%)**, Red-Team prompt-injection defense **9/10 (90.0%)**.
- **Fast-Path & Structural Guards:** Go Fast-Path **12/12 (100%, 0 FP)**; hybrid AST (`sql_analysis.py`) + Go runtime monotonicity gate (`time_series_eligible` + `>=3` rows + unique periods + monotonic order), AST `primary_metric` / `non_additive_columns`, and TR/EN spelled-out percentage guard.

---

## 3. Logical Replication (`pg_replica`) & Zero-Trust Verification

A single [docker-compose.yaml](../docker-compose.yaml) runs the isolated **Analytics Subscriber (`pg_replica`)** topology by default:

| Check | Result | Evidence / Details |
| --- | :---: | --- |
| **Prod `postgres` Isolation** | ✅ **PASS** | Prod `postgres` is attached only to `replication_net` (`internal: true`); `ai` schema (`0`) and `ai_readonly` role (`0`) do not exist on prod. `orchestrator` cannot reach prod `postgres:5432` at the network level. |
| **PII Column Filtering (Subscriber)** | ✅ **PASS** | Column-filtered `yuna_pub` + lean [01_replica_schema.sql](../infra/postgres/01_replica_schema.sql) → **0 PII columns** in `pg_replica` `public` schema (`email`, `phone`, `city`, `contact_email`, `salary`, `national_id` never leave prod). |
| **Initial Sync & Live CDC (`make replica-verify`)** | ✅ **5/5 PASS** | 14 tables complete initial sync (`srsubstate='r'`) in `1.6s`; repeated `replica-init` is idempotent in `0.6s`; live `INSERT` replicates to `pg_replica` `ai.categories` in `< 1s`. |
| **DB Security Checks (`make verify-db`)** | ✅ **35/35 PASS** | Verified access to 14 `ai.*` views on `pg_replica`, all PII/DML/DDL/TEMP/public denials, `default_transaction_read_only=on`, `statement_timeout=15s`, and `CONNECTION LIMIT 5`. |
| **Connection Pool & Timeout Hardening** | ✅ **PASS** | `pgxpool`: `MinConns=1`, `MaxConns=4`, `MaxConnLifetime=30m`, `MaxConnIdleTime=10m`, `HealthCheckPeriod=1m`, `QueryExecModeExec` + per-transaction `SET LOCAL statement_timeout = 15000`. |

---

## 4. Live 2-Turn Slack Latency Measurements (`state.db` + Container Logs)

| Profile / Scenario | Request ID | Rows | `pg_replica` DB | Rewrite | SQL Gen (`ai_latency_ms`) | Analysis (`/v1/analyze` or Go) | AST Retry | Row-Data Egress |
| --- | --- | ---: | ---: | ---: | ---: | ---: | :---: | :---: |
| **Nemotron API (inline on) — Turn 1** | `req_8913daa7ed8a` | 5 | **2 ms** | — | 2137 ms | 1601 ms (inline LLM) | `false` | demo `true` |
| **Nemotron API (inline on) — Turn 2** | `req_bf8966c30f73` | 13 | **10 ms** | 2140 ms | 6991 ms | 1865 ms (`numeric_guard` → Go local) | `false` | demo `true` |
| **Nemotron API (Zero-Egress) — Turn 1** | `req_988a6bcb2bea` | 5 | **5 ms** | — | **1680 ms** | **0 ms** (Go local summary) | `false` | **0 bytes (`false`)** |
| **Nemotron API (Zero-Egress) — Turn 2** | `req_e8fed65914a6` | 72 | **6 ms** | **1359 ms** | 7285 ms | **0 ms** (Go local summary) | `false` | **0 bytes (`false`)** |
| **Ollama Local #1 (inline on) — Turn 1** | `req_dc756c2ec752` | 5 | **5 ms** | — | local | ~15.3 s (local inline) | `false` | **0 bytes (local)** |
| **Ollama Local #1 (inline on) — Turn 2** | `req_b68c1a06310c` | 13 | **7 ms** | timeout (8s) | local (`GROUP BY`) | ~15.2 s (local inline) | `false` | **0 bytes (local)** |
| **Ollama Local #2 (inline on) — Turn 1** | `req_195db6782dd0` | 5 | **5 ms** | — | local | ~8.1 s (local inline) | `false` | **0 bytes (local)** |

- **Turn 2 latency reduction:** From previous `ast_retried=true` (`16.4 s`, `6,753` prompt tokens) down to `ast_retried=false` (`~7.0–7.3 s`, `~3,193–3,429` prompt tokens) — **~55% faster**.
- **Prod DB load:** **0** analytics queries hit prod `postgres` across all live runs.

---

## 5. Automated Test Suite Summary

| Layer | Command | Result |
| --- | --- | --- |
| **Python (`ai-engine`)** | `cd ai-engine && .venv/bin/pytest -q` | **258 passed** |
| **Go (`orchestrator`)** | `cd orchestrator && go vet ./...` | **0 warnings / 0 errors** |
| **Go (`orchestrator`, `-race`)** | `cd orchestrator && go test -race -count=1 ./...` | **11/11 packages PASS (168 `Test*` functions)** |
| **DB Security Verification** | `make verify-db` | **35/35 PASS** (`pg_replica`) |
| **Logical Replication & Network Isolation** | `make replica-verify` | **5/5 PASS** |
| **Total Unit / Integration Tests** | Python + Go | **426 tests** (`258` Python + `168` Go) |
