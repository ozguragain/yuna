COMPOSE ?= docker compose
PSQL = $(COMPOSE) exec -T postgres sh -c 'psql -X -v ON_ERROR_STOP=1 -U "$$POSTGRES_USER" -d "$$POSTGRES_DB" -f -'
PSQL_REPLICA = $(COMPOSE) exec -T pg_replica sh -c 'psql -X -v ON_ERROR_STOP=1 -U "$$POSTGRES_USER" -d "$$POSTGRES_DB" -f -'

.PHONY: up down db-rebuild replica-verify seed seed-recent psql psql-replica verify-db test test-go test-ai check-dump dump-schema ingest holding-up holding-down reset smoke eval ask ask-sql slack-check slack-smoke rebuild-ai fmt

up:
	$(COMPOSE) up -d

down:
	$(COMPOSE) down

db-rebuild:
	$(COMPOSE) rm -sfv postgres pg_replica replica-init
	docker volume rm -f yuna_pgdata yuna_pg_replica_data
	$(COMPOSE) up -d

seed:
	$(PSQL) < infra/postgres/02_seed.sql

seed-recent:
	python3 infra/postgres/gen_recent_seed.py | $(PSQL)

psql:
	$(COMPOSE) exec postgres sh -c 'exec psql -U "$$POSTGRES_USER" -d "$$POSTGRES_DB"'

psql-replica:
	$(COMPOSE) exec pg_replica sh -c 'exec psql -U "$$POSTGRES_USER" -d "$$POSTGRES_DB"'

verify-db:
	COMPOSE="$(COMPOSE)" bash infra/postgres/verify_db.sh

replica-verify:
	COMPOSE="$(COMPOSE)" bash infra/postgres/verify_replica.sh

test: test-go test-ai

test-go:
	cd orchestrator && go test ./...

test-ai:
	cd ai-engine && .venv/bin/pytest

# One-shot write, not a service: the running orchestrator has no /data write access.
# --no-deps breaks the chicken-and-egg cycle when ai-engine refuses to boot before ingest.
dump-schema:
	$(COMPOSE) run --rm --no-deps -v "$(CURDIR)/data:/data" --entrypoint /app/schemadump orchestrator

check-dump:
	ai-engine/.venv/bin/python ai-engine/scripts/check_dump.py

# Chroma writes are the loaders' job; the service itself only reads.
ingest: dump-schema
	$(COMPOSE) run --rm -T ai-engine python scripts/index_schema.py
	$(COMPOSE) run --rm -T ai-engine python scripts/load_glossary.py
	$(COMPOSE) run --rm -T ai-engine python scripts/load_examples.py

# Holding DWH overlay (+42 tables -> 56 tables total) on pg_replica for scale/RAG crossover benchmarks.
holding-up:
	$(PSQL_REPLICA) < infra/postgres/05_holding_overlay.sql
	$(MAKE) ingest

holding-down:
	$(PSQL_REPLICA) < infra/postgres/05_holding_overlay_drop.sql
	$(MAKE) ingest

# Full clean slate: drops every volume (including chroma and orchestrator-state).
reset:
	$(COMPOSE) down -v
	$(MAKE) db-rebuild
	$(MAKE) ingest

# Golden set against the running service; the container has no published port.
smoke:
	$(COMPOSE) run --rm -T ai-engine python scripts/smoke.py --base-url http://ai-engine:8000

# Execution Accuracy + Retrieval Recall@k via Go cmd/ask (Python never touches Postgres).
eval:
	ai-engine/.venv/bin/python eval/run_eval.py $(EXTRA)

ask:
	@$(COMPOSE) run --rm -T --entrypoint /app/ask orchestrator -q "$(Q)" $(EXTRA)

slack-check:
	@$(COMPOSE) run --rm -T --entrypoint /app/slackprobe orchestrator $(EXTRA)

slack-smoke:
	@ch=$$(grep -E '^SLACK_TEST_CHANNEL=' .env 2>/dev/null | head -n1 | cut -d= -f2-); \
	ch=$${SLACK_TEST_CHANNEL:-$$ch}; \
	if [ -z "$$ch" ]; then \
	  echo "skip: SLACK_TEST_CHANNEL is not set"; \
	  exit 0; \
	fi; \
	$(COMPOSE) run --rm -T --entrypoint /app/slackprobe orchestrator -channel "$$ch" -post "yuna: smoke"

ask-sql:
	@$(COMPOSE) exec -T ai-engine python scripts/ask.py $(EXTRA) "$(Q)"

rebuild-ai:
	$(COMPOSE) build ai-engine
	$(COMPOSE) up -d ai-engine

fmt:
	cd orchestrator && gofmt -w .
