COMPOSE ?= docker compose
PSQL = $(COMPOSE) exec -T postgres sh -c 'psql -X -v ON_ERROR_STOP=1 -U "$$POSTGRES_USER" -d "$$POSTGRES_DB" -f -'

.PHONY: up down db-rebuild replica-up replica-down replica-verify seed psql verify-db test test-go test-ai check-dump dump-schema ingest holding-up holding-down reset smoke eval ablation ask ask-sql slack-check slack-smoke rebuild-ai fmt

up:
	$(COMPOSE) up -d

down:
	$(COMPOSE) down

db-rebuild:
	$(COMPOSE) rm -sfv postgres
	docker volume rm -f yuna_pgdata
	$(COMPOSE) up -d postgres
	@until $(COMPOSE) exec -T postgres sh -c 'pg_isready -U "$$POSTGRES_USER" -d "$$POSTGRES_DB"' >/dev/null 2>&1; do sleep 1; done
	$(PSQL) < infra/postgres/01_schema.sql
	$(PSQL) < infra/postgres/02_seed.sql
	$(PSQL) < infra/postgres/03_ai_views.sql
	$(PSQL) < infra/postgres/04_ai_role.sql
	$(COMPOSE) up -d

seed:
	$(PSQL) < infra/postgres/02_seed.sql

psql:
	$(COMPOSE) exec postgres sh -c 'exec psql -U "$$POSTGRES_USER" -d "$$POSTGRES_DB"'

verify-db:
	COMPOSE="$(COMPOSE)" bash infra/postgres/verify_db.sh

REPLICA_COMPOSE = $(COMPOSE) -f docker-compose.yaml -f docker-compose.replica.yaml --profile replica

replica-up:
	$(REPLICA_COMPOSE) up -d

replica-down:
	$(REPLICA_COMPOSE) down

replica-verify:
	COMPOSE="$(REPLICA_COMPOSE)" bash infra/postgres/verify_replica.sh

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

# Holding DWH overlay (+42 tables -> 56 tables total) for scale/RAG crossover benchmarks.
holding-up:
	$(PSQL) < infra/postgres/05_holding_overlay.sql
	$(MAKE) ingest

holding-down:
	$(PSQL) < infra/postgres/05_holding_overlay_drop.sql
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

# Q is quoted so Turkish apostrophes survive the shell; pass flags via EXTRA.
# Retrieval mode is server env, so each arm restarts the service; smoke.py asserts the
# label it reads back matches, which is the only way to notice a stale container.
ablation:
	@mkdir -p eval
	@for m in flat ddl ddl+glossary full; do \
	  echo "== $$m"; \
	  RETRIEVAL_MODE=$$m $(COMPOSE) up -d --wait ai-engine >/dev/null || exit 1; \
	  $(COMPOSE) run --rm -T ai-engine python scripts/smoke.py \
	    --base-url http://ai-engine:8000 --label $$m --json > eval/smoke_$$m.jsonl || exit 1; \
	  ai-engine/.venv/bin/python -c "import yaml; [print(q['id']+'\t'+q['question']) for q in yaml.safe_load(open('eval/golden_set.yaml'))]" > /tmp/yuna_questions.tsv; \
	  test -s /tmp/yuna_questions.tsv || { echo "no questions"; exit 1; }; \
	  while IFS=$$'\t' read -r id question; do \
	    $(COMPOSE) exec -T orchestrator /app/ask -q "$$question" -id "$$id" -json < /dev/null || true; \
	  done < /tmp/yuna_questions.tsv > eval/ask_$$m.jsonl; \
	done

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
