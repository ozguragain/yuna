#!/bin/sh
# replica_init.sh — One-shot idempotent Logical Replication bootstrapper.
# Runs after both `postgres` (publisher) and `pg_replica` (subscriber) are healthy.
set -eu

PUB_HOST="${PUBLISHER_HOST:-postgres}"
SUB_HOST="${SUBSCRIBER_HOST:-pg_replica}"
DB_NAME="${POSTGRES_DB:-company}"
PG_USER="${POSTGRES_USER:-postgres}"

psql_pub() {
  PGPASSWORD="${POSTGRES_PASSWORD}" psql -X -v ON_ERROR_STOP=1 -h "${PUB_HOST}" -U "${PG_USER}" -d "${DB_NAME}" "$@"
}

psql_sub() {
  PGPASSWORD="${POSTGRES_PASSWORD}" psql -X -v ON_ERROR_STOP=1 -h "${SUB_HOST}" -U "${PG_USER}" -d "${DB_NAME}" "$@"
}

echo "[replica-init] checking publisher (${PUB_HOST}) schema..."
HAS_ORDERS="$(psql_pub -tAc "SELECT to_regclass('public.orders') IS NOT NULL;")"
if [ "${HAS_ORDERS}" != "t" ]; then
  echo "[replica-init] publisher has no schema yet; applying 01_schema.sql and 02_seed.sql..."
  psql_pub -f /sql/01_schema.sql
  psql_pub -f /sql/02_seed.sql
fi

echo "[replica-init] configuring publisher publication (06_publication.sql)..."
psql_pub -f /sql/06_publication.sql

echo "[replica-init] applying lean subscriber schema (01_replica_schema.sql), views (03_ai_views.sql), role (04_ai_role.sql)..."
psql_sub -f /sql/01_replica_schema.sql
psql_sub -f /sql/03_ai_views.sql
psql_sub -f /sql/04_ai_role.sql

echo "[replica-init] configuring subscription (07_subscription.sql)..."
psql_sub -f /sql/07_subscription.sql

echo "[replica-init] waiting for initial table sync (srsubstate = 'r')..."
i=0
while [ "${i}" -lt 60 ]; do
  PENDING="$(psql_sub -tAc "SELECT count(*) FROM pg_subscription_rel WHERE srsubstate <> 'r';")"
  TOTAL="$(psql_sub -tAc "SELECT count(*) FROM pg_subscription_rel;")"
  if [ "${TOTAL}" -gt 0 ] && [ "${PENDING}" -eq 0 ]; then
    echo "[replica-init] initial logical replication sync complete (${TOTAL} tables ready)."
    exit 0
  fi
  i=$((i + 1))
  sleep 1
done

echo "[replica-init] ERROR: timed out waiting for subscription table sync" >&2
psql_sub -c "SELECT srrelid::regclass, srsubstate FROM pg_subscription_rel;" >&2 || true
exit 1
