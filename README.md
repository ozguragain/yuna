# Yuna

Self-hosted, zero-trust natural-language analytics for PostgreSQL and Slack. A
**Go orchestrator** owns query execution, PII redaction, HITL approvals, and
result delivery; a **Python AI engine** handles hybrid schema RAG and SQL
generation without ever touching PostgreSQL; and **PostgreSQL Logical
Replication** isolates analytics onto a PII-filtered `pg_replica` behind
`ai_readonly`.

### Highlights

- **8-Layer Zero-Trust Isolation:** Prod `postgres` (`replication_net` only) →
  column-filtered logical replica (`pg_replica`, 0 PII columns) → `ai_readonly`
  views (`default_transaction_read_only=on`, `15s` timeout) → AST SQL Guard
  (`sqlglot`) → Go ingress/egress PII redaction → dual-sided Zero-Egress gate →
  air-gapped ChromaDB (`internal: true`, non-root, read-only rootfs) →
  fail-closed loopback Admin Control Plane.
- **Hybrid Schema RAG:** In-process `fastembed`
  (`paraphrase-multilingual-MiniLM-L12-v2`) + ChromaDB + BM25 RRF + 2-hop FK
  graph expansion + business glossary + human-verified feedback learning loop.
- **Measured on 56-Table Holding DWH (1,000+ Live Queries):** **88.0% EX** with
  **4.3× fewer prompt tokens** (`1.57K` vs `6.75K` tok/query) on
  `nvidia/nemotron-3.5-super-vl-120b-a12b`, **68.0% EX (+26 pts vs full schema)**
  on local `qwen2.5-coder:7b-16k`, and **10/10 Red-Team** prompt-injection
  defense.
- **424+ Automated Checks:** 258 Python (`pytest`) + 168 Go (`go test -race`) +
  35 DB security assertions (`make verify-db`) + 5 logical replication &
  network-isolation checks (`make replica-verify`).

## Architecture

```mermaid
flowchart LR
  Slack["Slack / CLI / Admin UI"] --> Orch["orchestrator (Go)<br/>PII Redact · Cache · Stats · pgxpool"]
  Orch -- "HTTP /v1/* (default net)" --> AI["ai-engine (FastAPI)<br/>Hybrid RAG · AST Guard · Numeric Guard"]
  AI -- "chroma-internal (no egress)" --> Chroma["chromadb 1.5.9<br/>ddl · glossary · examples"]
  AI -- "OpenAI-compat /v1" --> LLM["Local Ollama or External API"]
  Orch -- "analytics_net (ai_readonly)" --> Rep["pg_replica (PostgreSQL 16)<br/>ai.* views · 0 PII columns"]
  Prod["postgres (Prod Publisher)"] -- "replication_net (Logical CDC)" --> Rep
```

## Benchmark Snapshot (56-Table Holding DWH)

Full apples-to-apples 14-table & 56-table two-model results live in
[eval/matrix_final_presentation.md](eval/matrix_final_presentation.md),
[docs/final_metrics.md](docs/final_metrics.md), and
[eval/pareto_56t_comparison.ipynb](eval/pareto_56t_comparison.ipynb).

![56-Table Holding DWH Pareto Efficiency](eval/charts/output.png)

| Strategy (56 Tables) | API 120B EX | API Tok/Q | Local 7B EX | Local Tok/Q |
| --- | ---: | ---: | ---: | ---: |
| Full Schema — No Glossary (`flat`) | 82.0% | 5.46K | 42.0% | 4.25K |
| Static Full Context (`canonical_full`) | **92.0%** | 6.75K *(4.3×)* | 48.0% | 5.55K *(3.6×)* |
| RAG: Schema + Glossary (`ddl+glossary`) | 84.0% | 1.37K | 56.0% | 1.33K |
| **Full RAG — Production (`full`)** | **88.0%** | **1.57K** *(1×)* | **68.0%** | **1.53K** *(1×)* |

## Services

| Service | Image / build | Networks | Role |
| --- | --- | --- | --- |
| `postgres` | `postgres:16-alpine` (`wal_level=logical`) | `replication_net` | Prod publisher (synthetic demo fixture); unreachable from `orchestrator` and `ai-engine` |
| `pg_replica` | `postgres:16-alpine` | `replication_net`, `analytics_net` | Lean analytics subscriber (`0` PII columns), `ai.*` views, `ai_readonly` role |
| `replica-init` | `postgres:16-alpine` (one-shot) | `replication_net`, `analytics_net` | Idempotent bootstrapper for schema, seed, publication, subscription, views, and role |
| `chromadb` | `chromadb/chroma:1.5.9` | `chroma-internal` | Air-gapped vector store (`ddl`, `glossary`, `examples`); non-root, read-only rootfs |
| `ai-engine` | `ai-engine/Dockerfile` (`python:3.12-slim`) | `default`, `chroma-internal` | FastAPI service (`/healthz`, `/v1/schema`, `/v1/sql/generate`, `/v1/mention`, `/v1/analyze`, `/v1/feedback`) |
| `orchestrator` | `orchestrator/Dockerfile` | `default`, `analytics_net` | Go service: SQLite store, `pgxpool` executor, PII redaction, stats/cache, Slack Socket Mode, Admin UI |

No database or vector-store port is published to the host. Only `orchestrator`
exposes the fail-closed Admin Control Plane on loopback
(`127.0.0.1:${ADMIN_HOST_PORT:-8082}`) when `ADMIN_TOKEN` is set.

## Prerequisites

- Docker Engine or Docker Desktop with Compose v2
- Go 1.26 for local tests and builds (slack-go v0.36 requires it)
- Python 3.12 plus a virtualenv at `ai-engine/.venv` for `make test`, `make eval`, and `make check-dump`

## Quickstart — Demo / Sandbox Mode (Synthetic Fixture)

The repository ships a deterministic synthetic e-commerce/ERP fixture
(`infra/postgres/01_schema.sql`, `02_seed.sql`, plus idempotent live-date
generator `gen_recent_seed.py`) so anyone can boot the full stack, verify all
security controls, and reproduce the 50-question golden set benchmarks in
minutes:

```sh
cp .env.example .env
# Edit .env: set strong passwords, AI_INTERNAL_TOKEN (>=16 chars), and LLM config
python3 -m venv ai-engine/.venv
ai-engine/.venv/bin/pip install -r ai-engine/requirements.txt
make up
make seed-recent
make ingest
make verify-db
make replica-verify
make test
```

`make test` must be run from the repository root; it changes into
`orchestrator/` for Go tests and invokes `ai-engine/.venv/bin/pytest` for Python
tests.

## Self-Hosting with Your Own PostgreSQL (BYO-DB)

Yuna's schema ingestion (`make dump-schema` → `make ingest`) is
**schema-agnostic**—it introspects whatever views are exposed under the `ai`
schema. To run Yuna against your own PostgreSQL database or read replica:

1. **Create the read-only boundary on your analytics replica** using
   [infra/postgres/03_ai_views.sql](infra/postgres/03_ai_views.sql) (approved
   `ai.*` views excluding PII columns) and
   [infra/postgres/04_ai_role.sql](infra/postgres/04_ai_role.sql) (`ai_readonly`
   role with `default_transaction_read_only=on` and `statement_timeout=15s`).
   *(Optionally use `06_publication.sql` / `07_subscription.sql` as a template
   for column-filtered logical replication.)*
2. **Point `orchestrator` at your replica** by setting `PGHOST`, `PGDATABASE`,
   `PGUSER=ai_readonly`, and `AI_READONLY_PASSWORD` (in `.env` or a Compose
   override) and starting only `chromadb`, `ai-engine`, and `orchestrator`.
3. **Provide your domain glossary & seed examples** in
   [data/glossary.yaml](data/glossary.yaml) and
   [data/seed_examples.yaml](data/seed_examples.yaml).
4. **Index your live schema:** run `make ingest` to dump your `ai.*` catalog
   into `data/schema_dump.json` and index tables, glossary, and examples into
   ChromaDB.

## Commands

| Command | Effect |
| --- | --- |
| `make up` | Start all services in the background |
| `make down` | Stop services; named volumes are kept |
| `make psql` | Open an interactive `psql` session in the prod `postgres` container |
| `make psql-replica` | Open an interactive `psql` session in the analytics `pg_replica` container |
| `make db-rebuild` | Recreate `postgres`, `pg_replica` and `replica-init` volumes/containers from scratch |
| `make replica-verify` | Verify logical replication sync, live CDC, PII column filtering and network isolation |
| `make seed` | Re-apply `02_seed.sql` without touching the schema |
| `make seed-recent` | Seed idempotent 365-day live demo data up to today (`gen_recent_seed.py`) |
| `make verify-db` | Run the `ai_readonly` view and grant tests against `pg_replica` |
| `make test` | Run `make test-go` then `make test-ai` |
| `make test-go` | Run `go test ./...` inside `orchestrator/` |
| `make test-ai` | Run the ai-engine pytest suite from `ai-engine/.venv` |
| `make rebuild-ai` | Rebuild the ai-engine image and restart it |
| `make ask Q="…"` | Ask one question through the Go CLI: generate, execute, print the table |
| `make ask-sql Q="…"` | The Week 2 Python path: SQL only, no execution |
| `make smoke` | Run the golden questions through `ai-engine` and print a markdown table |
| `make eval` | Run the 50-question Execution Accuracy & Retrieval Recall@k suite via Go `cmd/ask` (`EXTRA=...`) |
| `make ingest` | Dump the catalog from `pg_replica`, then index tables, glossary and examples into chroma |
| `make holding-up` | Apply the additive 42-table holding DWH overlay (56 tables total) on `pg_replica` and re-ingest chroma |
| `make holding-down` | Drop the 42-table holding overlay on `pg_replica` back to 14 tables and re-ingest chroma |
| `make reset` | Drop every volume and rebuild, then ingest |
| `make dump-schema` | Write `data/schema_dump.json` from the live `pg_replica` catalog |
| `make check-dump` | Check `data/schema_dump.json` against the SQL view files, no database |
| `make slack-check` | Probe Slack `auth.test` and one Socket Mode connection for 20s |
| `make slack-smoke` | Post `"yuna: smoke"` to `SLACK_TEST_CHANNEL` (skips when unset) |
| `make fmt` | Run `gofmt -w` in `orchestrator/` |

`make db-rebuild` is the only schema path; `01_schema.sql` is the source of
truth and `docker-entrypoint-initdb.d` is not used. It removes only the
`postgres` container and `yuna_pgdata` volume so `orchestrator-state` (SQLite)
and `chroma-data` are preserved; use `make reset` for a full wipe of every volume.

The Postgres data is a deterministic fixture. `02_seed.sql` is generated by
`infra/postgres/gen_seed.py` with a fixed seed; every timestamp is fixed and
`now()` is not used. `01_schema.sql` contains no data.

## Orchestrator store

`orchestrator/internal/store` keeps requests, approvals, audit rows, artifacts,
channel-published report metadata (`published_reports`), and Socket Mode dedupe
envelopes in SQLite at `SQLITE_PATH` (`/var/lib/orchestrator/state.db`, on the
`orchestrator-state` volume). Migrations (`0001_init.sql`, `0002_envelopes.sql`,
`0003_mentions_and_prep.sql`) are embedded in the binary and applied by
`store.Open`. At boot `cmd/server` recovers any in-flight
`GENERATING`/`EXECUTING` rows to `FAILED` and prunes envelopes older than 24h;
a background ticker sweeps expired approvals every minute and prunes envelopes
hourly.

## Slack setup

1. Create a Slack app from [infra/slack/app-manifest.json](infra/slack/app-manifest.json)
   (Socket Mode and Interactivity enabled, `/query` slash command, `app_mention`
   bot event, and `chat:write`, `commands`, `app_mentions:read`, `reactions:write`
   bot scopes — strictly `yuna_only`, with zero `channels:history` or `groups:history`).
2. Install the app to your workspace and invite `@yuna` to channels where you want shared results or `@Yuna` mentions (`/invite @yuna`). Ephemeral `/query` cards and private results also work via `response_url` in channels where `@yuna` is not invited. Note that Slack does not support custom slash commands inside threads; use `@Yuna` for thread follow-ups and natural-language chat.
3. Set `SLACK_BOT_TOKEN` (`xoxb-...`) and `SLACK_APP_TOKEN` (`xapp-...`) in `.env`.
   Optional: set `SLACK_TEST_CHANNEL` (`C0...`) for `make slack-smoke`, and `SLACK_MAX_TABLE_ROWS` (default `20`, range `1..99`) to cap rows shown in Slack tables.
   When both tokens are empty, `orchestrator` runs normally with Slack disabled.
4. Verify transport and posting:
   ```sh
   make slack-check
   make slack-smoke
   ```

### `/query`, `@Yuna` HITL lifecycle and error mapping

`orchestrator` opens two independent Socket Mode connections (staggered by 2s).
Every `/query`, `block_actions`, and `app_mention` envelope is acknowledged
immediately (`{}`) and deduplicated in SQLite (`envelopes`, 24h retention —
`app_mention` deduplicates by Slack `event_id` so reconnect retries under a new
`envelope_id` never double-reply). The CLI tool remains `orchestrator/cmd/ask`
(`make ask` / `make eval`).

1. `/query` applies ingress PII redaction (`internal/redact`), calls
   `POST /v1/sql/generate`, runs a read-only `EXPLAIN (FORMAT JSON)` preview
   (`dbexec.Preview`, capturing `pgx` notices into `Preview.Warnings`), stores
   `PENDING_APPROVAL` (15m TTL, with canonical `sql_tables` and metadata), and
   sends a private **ephemeral** Block Kit approval card to the requester with
   three actions: **Onayla ve Kanala Paylaş**, **Sadece Bana Göster**, and
   **Reddet** (button `value` carries only the store UUID, never SQL). If
   `Preview` fails with a retryable PostgreSQL SQLSTATE (`42601`, `42703`,
   `42P01`, `42883`, `42803`, `42P10`, `42804`, `42702`, `22007`, `22008`,
   `22P02`, `22012`, `22003` — never `42501`/`25006`/`57014`), `orchestrator`
   runs one silent `previous_attempt` repair and re-previews before showing the
   approval card (`1 otomatik düzeltme`).
2. `@Yuna` (`app_mention`) adds a best-effort `👀` reaction (removed via `defer`;
   `reactions` 429/errors never block the response), strips mention tags, applies
   ingress PII handling, and calls `POST /v1/mention`:
   - **Thread vs main-channel context:** only thread mentions (`thread_ts != ""`)
     load the thread's latest `published_reports` metadata (`question`, `sql`,
     `explanation`, `columns`, `row_count` — never row values). Main-channel
     mentions always start clean with `prior_report = nil`.
   - `meta_chat` replies directly in the thread without touching PostgreSQL or
     creating a `requests` row (protected by a deterministic raw-table-dump shield).
   - `sql_query` follows the exact same `EXPLAIN` preview and ephemeral HITL
     approval card flow (`chat.postEphemeral` scoped to `thread_ts` when in a thread).
3. Only the original requester can act on the card (`cb.User.ID == req.SlackUser`).
   Approving claims the row atomically (`PENDING_APPROVAL → EXECUTING`, checking
   TTL and `args_hash`), executes the stored SQL via `ai_readonly`
   (`BEGIN READ ONLY`, `QUERY_TIMEOUT`, `QUERY_MAX_ROWS`, cell PII redaction),
   and writes an append-only `audit` row (`row_count`/`truncated`/`duration_ms`,
   never row data). Channel-published results render an answer-first `TableBlock`
   (≤20 cols, ≤9 500 aggregate chars; automatic monospace fallback on wider tables
   or `invalid_blocks`); ephemeral **Sadece Bana Göster** results always render a
   clean monospace table, stay strictly inside the thread when triggered from a
   thread (`chat.postEphemeral` + `delete_original`), and **never** write to
   `published_reports`. If execution fails on attempt 1 with a retryable SQLSTATE,
   `orchestrator` calls `store.RecordFailure`, replaces the ephemeral card in place
   with **Sorgu Düzeltiliyor**, requests one repaired SQL via `previous_attempt`
   (preserving `prior_report` for mention queries), verifies it with
   `dbexec.Preview`, transitions via `store.Retry`, and replaces the card in place
   with **Sorgu Onayı (Deneme 2/2)** (attempt-scoped `block_id`, fresh 15m TTL;
   repaired SQL is never auto-executed without re-approval).
4. **Onayla ve Kanala Paylaş** posts the permanent result card to the channel or
   thread first, records its metadata in `published_reports` only on publish
   success, and deletes the ephemeral card only after `chat.postMessage` succeeds;
   if channel delivery fails (`not_in_channel`, `channel_not_found`, or 5xx),
   the result is delivered ephemerally with an `/invite @yuna` hint so no executed
   result is lost. After result delivery (channel or private) or rejection,
   `orchestrator` sends a best-effort `POST /v1/feedback` verdict (redacted
   question + SQL + execution counts only; never row values; failures never
   affect the user's result or `DONE` state).

| Condition | Ephemeral message (Turkish) | Store status |
| --- | --- | --- |
| Empty `/query` | `Soru yaz: /query 2025'te en çok satan 5 ürün?` | none |
| Question > 500 runes | `Soru en fazla 500 karakter olabilir.` | none |
| `PII_MASK_MODE=block` hit | `Soruda kişisel veri (PII) tespit edildi; ...` | none |
| `OUT_OF_SCOPE` (422) | `Bu mesaj bir veritabanı sorgusu gibi görünmüyor. ... @Yuna ... /query ...` + `req_…` | `FAILED` |
| `NO_RELEVANT_SCHEMA` (422) | `Bu soru şemayla cevaplanamıyor: ...` + example + `req_…` | `FAILED` |
| `INVALID_OUTPUT` (502) | `Model geçerli SQL üretmedi, soruyu somutlaştır.` + `req_…` | `FAILED` |
| `LLM_UNAVAILABLE` / `LLM_TIMEOUT` / network | `Model yanıt vermedi, birazdan tekrar dene.` + `req_…` | `FAILED` |
| DB permission (`42501` / `25006`) | `Yetki hatası: sorgu yalnızca izinli ai görünümlerini salt okunur okuyabilir.` | `FAILED` |
| DB timeout (`57014` / deadline) | `Sorgu zaman aşımına uğradı (15 sn sınırı)...` | `FAILED` |
| DB validation (`42703` / `42P01` / `42601` / `42883`) | `Sorgu veritabanında doğrulanamadı (<code>): ...` | `FAILED` |
| Other error | `Beklenmeyen bir hata oluştu.` + `req_…` | `FAILED` |

### Orchestrator `/healthz`

```json
{"status":"ok","slack":"up","slack_connections":2,"postgres":"up"}
```

| Field | Values / meaning |
| --- | --- |
| `status` | `ok` while the HTTP server is serving |
| `slack` | `disabled` (no tokens), `connecting` (first 30s before first `hello`), `up` (`slack_connections > 0`), `degraded` (tokens set, 0 live connections after 30s) |
| `slack_connections` | Number of Socket Mode connections currently online (0..2) |
| `postgres` | `up` (1s `Ping` succeeded), `down` (pool ping failed), or `disabled` (unit tests without `PGHOST`) |

## SQL generation

`POST /v1/sql/generate` turns one question into one `SELECT`. The engine never
touches Postgres: it reads `data/schema_dump.json` (written by
`cmd/schemadump`) and returns SQL plus an explanation in the requested language.

```sh
curl -s -X POST http://ai-engine:8000/v1/sql/generate \
  -H "X-Internal-Token: $AI_INTERNAL_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"request_id":"req_000001","question":"2025 Haziran ayında en çok satan 5 ürün?"}'
```

```json
{"request_id":"req_000001","kind":"sql","sql":"SELECT ...","explanation":"...",
 "context_refs":{"glossary":[],"tables":[],"examples":[]},
 "model":{"provider":"self_hosted","name":"qwen2.5-coder:7b"},"latency_ms":7339}
```

Required: `request_id` (`^req_[A-Za-z0-9]{6,64}$`) and `question` (3–2000 chars).
Optional: `user_context.locale` (`tr` default, `en`) and `previous_attempt`
(`sql` + `error`) for the retry path.

Errors share one envelope, `{"request_id": "...", "error": {"code": "...", "message": "..."}}`:

| Code | HTTP | When |
| --- | --- | --- |
| `OUT_OF_SCOPE` | 422 | the `/query` message is a greeting or non-analytics chat |
| `NO_RELEVANT_SCHEMA` | 422 | the question needs data outside the exposed views |
| `NOT_FOUND` | 404 | target resource (e.g. feedback `example_id`) does not exist |
| `INVALID_REQUEST` | 422 | the body failed validation or tried to delete a protected seed example |
| `UNAUTHORIZED` | 401 | `X-Internal-Token` missing or wrong |
| `INVALID_OUTPUT` | 502 | the model answered with invalid JSON/SQL or switched to `meta_chat` on retry |
| `LLM_UNAVAILABLE` | 503 | target unreachable, key rejected, or model not served |
| `LLM_TIMEOUT` | 504 | the target exceeded `LLM_TIMEOUT_S` |

### Conversational `@Yuna` routing (`POST /v1/mention`)

`POST /v1/mention` (`X-Internal-Token`) shares a byte-identical static KV-cache
prompt prefix with `POST /v1/sql/generate` (up to `Today is ...`) and routes a
message in a single LLM call to either:
- `intent: "sql_query"` — guarded by `sql_guard.check_sql`, returning `sql`,
  canonical `sql_tables`, and `explanation` (never auto-executed without HITL).
- `intent: "meta_chat"` — natural business-language `reply` with `sql: null`,
  zero DB access, and a deterministic raw-table-dump shield.

Optional `prior_report` carries metadata only (`question`, `sql`, `explanation`,
`columns`, `row_count`; `extra="forbid"` rejects row values on the wire) and
enriches retrieval for pronoun follow-ups. Retries with `previous_attempt`
escalate thinking when `LLM_THINKING_ON_RETRY=true` and reject `meta_chat` with
`502 INVALID_OUTPUT`.

### Model configuration

| Variable | Meaning |
| --- | --- |
| `LLM_MODE` | `self_hosted` (default), `external_api`, `fake` |
| `LLM_BASE_URL` | OpenAI-compatible base URL, must end in `/v1` |
| `LLM_MODEL` | model id; boot fails when `/v1/models` does not list it |
| `LLM_API_KEY` | bearer token; required for `external_api` |
| `LLM_TIMEOUT_S` | per-call ceiling in seconds, default 60 |
| `LLM_MAX_TOKENS` | `max_tokens` sent upstream, default 1024 |
| `LLM_PROBE_TIMEOUT_S` | boot self-test timeout in seconds, default 30 (raise to 120 for cold external providers) |
| `LLM_THINKING` | optional `off` \| `on` (empty leaves provider default; sends `chat_template_kwargs.enable_thinking`) |
| `LLM_THINKING_BUDGET` | optional reasoning token cap sent as `reasoning_budget` when thinking is enabled |
| `LLM_THINKING_ON_RETRY` | escalate to low-budget thinking (`enable_thinking=true`) on `previous_attempt` retries only, default `true` |
| `LLM_THINKING_RETRY_BUDGET` | reasoning token cap used during retry escalation, default `256` |
| `FEEDBACK_DEDUP_DISTANCE` | cosine distance ceiling for near-duplicate deduplication in `POST /v1/feedback`, default `0.08` |
| `LLM_KEEP_ALIVE` | optional Ollama model keep-alive duration (e.g. `30m`, `-1` to keep loaded) |
| `SQL_GUARD_IDENTIFIERS` | AST identifier gate: `off` \| `log` \| `enforce` (default `enforce`; 1 append-only micro-retry on initial requests, skipped on `previous_attempt` retries, never on security violations) |
| `ALLOW_VOLATILE_TIME_FUNCS` | policy flag for `CURRENT_DATE`/`NOW()`, default `false` |
| `PII_MASK_MODE` | Go orchestrator ingress PII redaction (`internal/redact`): `redact` (default) \| `block` \| `off` |

`self_hosted`, with Ollama on the host:

```sh
LLM_MODE=self_hosted
LLM_BASE_URL=http://host.docker.internal:11434/v1
LLM_MODEL=qwen2.5-coder:7b
LLM_API_KEY=
```

`external_api`, with any OpenAI-compatible vendor:

```sh
LLM_MODE=external_api
LLM_BASE_URL=https://api.example.com/v1
LLM_MODEL=some-model
LLM_API_KEY=sk-...
```

`fake` needs no target: answers come from `eval/fixtures/*.json` when
`FAKE_FIXTURES` is set, otherwise a canned `SELECT 1 AS ok`. Boot runs a
self-test (`/v1/models` plus a one-token completion) and exits when the target
cannot serve, so a bad `.env` fails the deploy instead of the first question.

### Retrieval

`RETRIEVAL_MODE` picks how much context the prompt gets:

| Mode | Prompt contains |
| --- | --- |
| `flat` | every table in the dump alphabetically, no glossary or retrieval (Week 2 baseline) |
| `canonical_full` | every table + local `glossary.yaml` alphabetically, no Chroma query (KV/prefix-cache arm) |
| `ddl` | BM25 + dense RRF top-k tables + 2-hop undirected FK BFS bridges (capped at `MAX_TABLES=8`) |
| `ddl+glossary` | `ddl` plus cosine-thresholded Turkish glossary terms |
| `full` *(default)* | `ddl+glossary` plus few-shot examples (`origin="seed"` and current-`schema_fingerprint` `origin="feedback"`) within `EXAMPLES_MAX_DISTANCE` (default `0.45`; empty collection falls back cleanly to 0-shot) |

Three chroma collections back this: `ddl` (one document per table, stamped with
`schema_fingerprint`), `glossary` (one per term, embedding aliases + definition)
and `examples` (embedding question text only, storing both `origin="seed"` from
`data/seed_examples.yaml` and `origin="feedback"` from `POST /v1/feedback`, with
canonical unqualified `tables` metadata). `make ingest` (`load_examples.py`)
prunes only `origin="seed"` entries so learned feedback survives re-indexing.
Queries filter by `source="postgres"`, `lang`, and (for `origin="feedback"`)
current `schema_fingerprint` plus table existence in the active dump so stale
examples from an older schema never leak into prompts.

### Feedback learning loop (`GET` / `POST` / `DELETE /v1/feedback`)

- `POST /v1/feedback` (`X-Internal-Token`) indexes approved queries into `examples`
  as `ex_fb<12hex>` (`origin="feedback"`, with `question`, `request_id`,
  `created_at`, `tables`, and `schema_fingerprint` metadata) only after passing
  every gate:
  - `verdict == "approved"`, `execution.success == true`, and `execution.row_count > 0` (`rejected`, failed runs, and zero-row results return `200 {"stored": false}` and are logged only).
  - No PII redaction placeholder (`[REDACTED_EMAIL]`, `[REDACTED_TCKN]`, `[REDACTED_IBAN]`, `[REDACTED_PHONE]`, `[REDACTED_CARD]`, or short `[EMAIL_...]` variants) in `question` or `sql`.
  - `sql_guard.check_sql(..., mode="enforce")` passes (single `SELECT`/`WITH`, no `public.*` or system schemas, no unknown identifiers, no volatile clock functions); violations return `422 INVALID_REQUEST`.
  - Near-duplicate protection (`FEEDBACK_DEDUP_DISTANCE=0.08`): near-duplicates of `origin="seed"` are skipped without overwriting seeds; near-duplicates of `origin="feedback"` refresh the existing record in place with the latest `sql`, `tables`, and `schema_fingerprint`.
- `GET /v1/feedback?origin=all|seed|feedback` (`X-Internal-Token`) lists indexed examples sorted by `created_at` (fallback `example_id`).
- `DELETE /v1/feedback/{example_id}` (`X-Internal-Token`) deletes an `origin="feedback"` entry (`200 {"deleted": true}`), rejects deleting `origin="seed"` entries with `422 INVALID_REQUEST`, and returns `404 NOT_FOUND` when absent.

Embeddings are computed in `ai-engine` with fastembed
(`paraphrase-multilingual-MiniLM-L12-v2`, 384d, warmed up during FastAPI lifespan)
in `cosine` space using a 4-worker pool and a circuit breaker that opens after 3
consecutive failures.

Chroma is an optimisation, not a dependency. When Chroma is unreachable, the
engine degrades to `canonical_full` (preserving the local glossary,
`retrieval_fallback=true`, `/healthz` `status: "degraded"`), unless
`len(dump.tables) > MAX_FLAT_TABLES` (default `30`), in which case it returns
`503 RETRIEVAL_UNAVAILABLE` rather than overflowing context. A contradictory or
stale-fingerprint index fails fast at boot.

### Result analysis, auto inline insights & Zero-Egress fallback (`POST /v1/analyze`)

- Every approved query computes deterministic Go statistics (`orchestrator/internal/stats`: sum, mean, median, min/max, pre-computed Top-N percentage shares, period deltas, and OLS trend) and renders a clean 3-layer report card (**1–2 sentence insight headline → `TableBlock` → single gray `context` footer**; raw SQL stays in the HITL approval card and `audit`/`published_reports`).
- **Dual-sided Zero-Egress gate:** When `LLM_MODE=external_api` and `ALLOW_EXTERNAL_RESULT_ANALYSIS=false` (default), Go makes **0 HTTP calls** to `/v1/analyze` and renders its deterministic local summary (`🔒 Yerel özet`); direct calls to `POST /v1/analyze` fail closed with `403 ANALYSIS_EXTERNAL_DISABLED` (surfaced via `GET /healthz` `result_analysis_enabled`).
- When enabled (`LLM_MODE=self_hosted` or explicit fixture opt-in `ALLOW_EXTERNAL_RESULT_ANALYSIS=true`), `POST /v1/analyze` runs with a DDL-free `<UNTRUSTED_TABLE_DATA>` prompt (`mode="inline"` `max_tokens=256` within `INLINE_ANALYZE_TIMEOUT=8s`; `mode="deep"` `max_tokens=600`), Slack broadcast mention escaping, and `numeric_guard` (`app/fidelity.py`) verifying numbers against Go stats + visible rows.
- Published channel/thread results (never ephemeral `"Sadece Bana Göster"` results) are cached in RAM only (`orchestrator/internal/resultcache`, `RESULT_CACHE_TTL=30m`, max `RESULT_CACHE_MAX_ROWS=50`) alongside lightweight `@Yuna`-only `thread_turns` keyed by `(channel_id, thread_ts)`. Unambiguous follow-up summaries take Go's negative-guarded Fast-Path (0 extra `/v1/mention` roundtrips); diagnostic `"why"` mentions use AST `is_same_sql` 1× retry (with an explicit refresh exemption for `"tekrar çalıştır"`/`"yenile"`).

### Admin Control Plane v0.1 (`/admin` & `/admin/v1/*`)

- **Fail-closed & loopback-only:** Disabled by default when `ADMIN_TOKEN` is unset. When configured (`ADMIN_TOKEN`, min 16 chars), `orchestrator` starts a dedicated admin listener (default `127.0.0.1:8082` locally; `0.0.0.0:8082` inside Docker behind host loopback `127.0.0.1:${ADMIN_HOST_PORT:-8082}:8082`) alongside the existing unauthenticated `/healthz` probe.
- **Security hardening:** Every `/admin/v1/*` route requires `Authorization: Bearer <ADMIN_TOKEN>` (`crypto/subtle.ConstantTimeCompare`; URL query tokens rejected with `401`), rejects non-loopback `Origin` headers with `403 FORBIDDEN_ORIGIN`, and returns `Cache-Control: no-store`, `X-Content-Type-Options: nosniff`, `X-Frame-Options: DENY`, and `Referrer-Policy: no-referrer`. `GET /admin` serves a zero-build, air-gapped `go:embed` console with a fresh per-request CSP nonce (`default-src 'none'; script-src 'nonce-...'; style-src 'nonce-...'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'`), `sessionStorage` token gate, `"Token Temizle"` button, and `textContent`-only DOM rendering.
- **Endpoints & 4-tab console (`Health`, `Audit`, `Published Reports`, `Feedback & Schema`):**
  - `GET /admin/v1/health`: live Orchestrator (Slack 2× WSS, Postgres, RAM cache counters, active Zero-Egress/PII policy), SQLite KPIs, and degraded-safe `ai-engine` health proxy.
  - `GET /admin/v1/audit` & `GET /admin/v1/published`: read-only SQLite governance views with hard pagination bounds (default `50`, max `100`) and zero row values.
  - `GET /admin/v1/feedback` & `DELETE /admin/v1/feedback/{example_id}`: lists `seed`/`feedback` examples with `stale_fingerprint` flags, protects `origin="seed"` (`422`), and logs every delete mutation as tokenless structured JSON to stdout.
  - `GET /admin/v1/schema` (backed by `ai-engine` `GET /v1/schema`): read-only `ai` view catalog and fingerprint (`make ingest` hot-reload is intentionally out of scope).

### Evaluation & Documentation

`make eval` runs [eval/run_eval.py](eval/run_eval.py) over the 50-question
[eval/golden_set.yaml](eval/golden_set.yaml) via Go `orchestrator /app/ask`
(`ai_readonly` on `pg_replica`, Python never connects to Postgres), resolving
relative-date golden SQL dynamically against today's live `Europe/Istanbul` date
(with `make seed-recent` live data). It reports Execution Accuracy (EX),
Retrieval Recall@k, Reject P/R (counting both `NO_RELEVANT_SCHEMA` and
`OUT_OF_SCOPE`), Retrieval Miss vs LLM SQL Error, and cold #1 vs warm 2..N
latency and prompt-cache metrics. Use `make holding-up` / `make holding-down` to
toggle the additive 42-table holding DWH overlay (56 tables total) on
`pg_replica`. The final apples-to-apples two-model evaluation matrix
(`nvidia/nemotron-3.5-super-vl-120b-a12b` vs `qwen2.5-coder:7b-16k`) lives in
[eval/matrix_final_presentation.md](eval/matrix_final_presentation.md), the
Pareto accuracy-vs-token notebook in
[eval/pareto_56t_comparison.ipynb](eval/pareto_56t_comparison.ipynb), and the
consolidated metrics summary in [docs/final_metrics.md](docs/final_metrics.md).

`make check-dump` fails when `data/schema_dump.json` drifts from the views in
`infra/postgres/03_ai_views.sql` (pass `--overlay infra/postgres/05_holding_overlay.sql`
when the holding overlay is active), and needs no database.

## Layout

```
ai-engine/            FastAPI service: health, schema, SQL generation, mention, analyze, feedback
docs/                 Consolidated final metrics summary (final_metrics.md)
eval/                 Golden set, eval runners, Pareto notebook/charts, and evaluation matrices
infra/postgres/       Prod schema/seed/publication, lean replica schema/views/role/subscription, verifiers
orchestrator/         Go module: config, dbexec (pgxpool), SQLite store, stats, resultcache, Slack & Admin Control Plane
```
