#!/usr/bin/env bash
# verify_replica.sh — Logical Replication + PII kolonsuz şema + Ağ izolasyonu doğrulaması.
set -euo pipefail

COMPOSE="${COMPOSE:-docker compose -f docker-compose.yaml -f docker-compose.replica.yaml --profile replica}"

psql_pub() {
  $COMPOSE exec -T postgres sh -c 'psql -X -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB" -tAc "$1"' -- "$1"
}

psql_sub() {
  $COMPOSE exec -T pg_replica sh -c 'psql -X -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB" -tAc "$1"' -- "$1"
}

psql_ai_sub() {
  $COMPOSE exec -T pg_replica sh -c 'PGPASSWORD="$AI_READONLY_PASSWORD" psql -X -v ON_ERROR_STOP=1 -U ai_readonly -d "$POSTGRES_DB" -tAc "$1"' -- "$1"
}

echo "== 1. PII kolonları pg_replica şemasında HİÇ olmamalı =="
PII_COLS="$(psql_sub "
  SELECT count(*) FROM information_schema.columns
  WHERE table_schema = 'public'
    AND (
      (table_name = 'customers' AND column_name IN ('email', 'phone', 'city', 'created_at')) OR
      (table_name = 'suppliers' AND column_name = 'contact_email') OR
      (table_name = 'employees' AND column_name IN ('salary', 'national_id'))
    );
")"
if [ "${PII_COLS}" != "0" ]; then
  echo "FAIL: pg_replica still contains ${PII_COLS} PII column(s)!" >&2
  exit 1
fi
echo "OK: 0 PII columns in pg_replica public schema"

echo "== 2. Satır sayıları prod <-> pg_replica eşit olmalı =="
for tbl in categories customers orders order_items products; do
  PUB_N="$(psql_pub "SELECT count(*) FROM public.${tbl};")"
  SUB_N="$(psql_ai_sub "SELECT count(*) FROM ai.${tbl};")"
  if [ "${PUB_N}" != "${SUB_N}" ]; then
    echo "FAIL: ${tbl} count mismatch pub=${PUB_N} sub=${SUB_N}" >&2
    exit 1
  fi
  echo "OK: ${tbl} pub=${PUB_N} == sub(ai)=${SUB_N}"
done

echo "== 3. Canlı Logical Replication (INSERT -> replica ai.categories -> DELETE) =="
TEST_NAME="__yuna_repl_smoke_$$"
psql_pub "INSERT INTO public.categories (name, description) VALUES ('${TEST_NAME}', 'smoke');" >/dev/null
trap 'psql_pub "DELETE FROM public.categories WHERE name = '\''${TEST_NAME}'\'';" >/dev/null 2>&1 || true' EXIT

FOUND="0"
for _ in 1 2 3 4 5 6 7 8 9 10; do
  FOUND="$(psql_ai_sub "SELECT count(*) FROM ai.categories WHERE name = '${TEST_NAME}';")"
  if [ "${FOUND}" = "1" ]; then
    break
  fi
  sleep 0.5
done
if [ "${FOUND}" != "1" ]; then
  echo "FAIL: live INSERT did not replicate to pg_replica within 5s" >&2
  exit 1
fi
psql_pub "DELETE FROM public.categories WHERE name = '${TEST_NAME}';" >/dev/null
echo "OK: live INSERT replicated to pg_replica ai.categories"

echo "== 4. ai_readonly pg_replica'da public şemasını okuyamamalı =="
if psql_ai_sub "SELECT count(*) FROM public.orders;" >/dev/null 2>&1; then
  echo "FAIL: ai_readonly could read public.orders on pg_replica!" >&2
  exit 1
fi
echo "OK: ai_readonly denied on public.orders"

echo "== 5. Ağ izolasyonu: orchestrator pg_replica'ya erişmeli, prod postgres'e ERİŞEMEMELİ =="
if ! $COMPOSE exec -T orchestrator sh -c 'nc -z -w 2 pg_replica 5432' >/dev/null 2>&1; then
  echo "FAIL: orchestrator cannot reach pg_replica:5432" >&2
  exit 1
fi
if $COMPOSE exec -T orchestrator sh -c 'nc -z -w 2 postgres 5432' >/dev/null 2>&1; then
  echo "FAIL: orchestrator CAN reach prod postgres:5432 (network isolation broken!)" >&2
  exit 1
fi
echo "OK: orchestrator reaches pg_replica:5432 and CANNOT reach prod postgres:5432"
echo "ALL REPLICA CHECKS PASSED"
