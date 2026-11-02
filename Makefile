COMPOSE ?= docker compose
PSQL = $(COMPOSE) exec -T postgres sh -c 'psql -X -v ON_ERROR_STOP=1 -U "$$POSTGRES_USER" -d "$$POSTGRES_DB" -f -'

.PHONY: up down db-rebuild seed psql verify-db test fmt

up:
	$(COMPOSE) up -d

down:
	$(COMPOSE) down

db-rebuild:
	$(COMPOSE) down -v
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

test:
	cd orchestrator && go test ./...

fmt:
	cd orchestrator && gofmt -w .
