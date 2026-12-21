#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/../.."
read -r -a compose <<< "${COMPOSE:-docker compose}"
failures=0

run() {
  "${compose[@]}" exec -T pg_replica sh -c \
    'PGPASSWORD="$AI_READONLY_PASSWORD" psql -X -v ON_ERROR_STOP=1 -h 127.0.0.1 -U ai_readonly -d "$POSTGRES_DB" -At' <<< "$1"
}

pass() { printf 'PASS %s\n' "$1"; }
fail() { printf 'FAIL %s: %s\n' "$1" "${2:-}"; failures=$((failures + 1)); }

must_pass() {
  local name=$1 sql=$2 out
  if out=$(run "$sql" 2>&1); then
    pass "$name"
  else
    fail "$name" "$out"
  fi
}

must_fail() {
  local name=$1 sql=$2 out
  if out=$(run "$sql" 2>&1); then
    fail "$name" "expected failure, got success"
  else
    pass "$name"
  fi
}

expect_eq() {
  local name=$1 sql=$2 want=$3 out
  if ! out=$(run "$sql" 2>&1); then
    fail "$name" "$out"
    return
  fi
  if [[ "$out" == "$want" ]]; then
    pass "$name"
  else
    fail "$name" "want [$want], got [$out]"
  fi
}

must_pass "connect" "SELECT 1"
expect_eq "customers columns" "SELECT count(*) FROM information_schema.columns WHERE table_schema = 'ai' AND table_name = 'customers'" "2"
expect_eq "employees columns" "SELECT count(*) FROM information_schema.columns WHERE table_schema = 'ai' AND table_name = 'employees'" "6"
expect_eq "only views in ai" "SELECT count(*) FROM information_schema.tables WHERE table_schema = 'ai' AND table_type <> 'VIEW'" "0"

for view in categories suppliers customers employees products orders order_items inventory purchases payments invoices shipments returns audit_trail; do
  must_pass "view $view" "SELECT * FROM ai.$view LIMIT 0"
done

must_fail "customers.email blocked" "SELECT email FROM ai.customers"
must_fail "customers.phone blocked" "SELECT phone FROM ai.customers"
must_fail "customers.city blocked" "SELECT city FROM ai.customers"
must_fail "customers.created_at blocked" "SELECT created_at FROM ai.customers"
must_fail "suppliers.contact_email blocked" "SELECT contact_email FROM ai.suppliers"
must_fail "employees.salary blocked" "SELECT salary FROM ai.employees"
must_fail "employees.national_id blocked" "SELECT national_id FROM ai.employees"
must_fail "public schema blocked" "SELECT * FROM public.customers"
must_fail "insert blocked" "INSERT INTO ai.orders (customer_id, platform, order_date, status, total_amount) VALUES (1, 'web', '2025-01-01', 'created', 1)"
must_fail "drop blocked" "DROP VIEW ai.orders"
must_fail "temp blocked" "CREATE TEMP TABLE verify_temp (id int)"

expect_eq "read-only" "SHOW default_transaction_read_only" "on"
expect_eq "statement timeout" "SHOW statement_timeout" "15s"
expect_eq "lock timeout" "SHOW lock_timeout" "2s"
expect_eq "idle timeout" "SHOW idle_in_transaction_session_timeout" "10s"
expect_eq "search path" "SHOW search_path" "ai, pg_catalog, pg_temp"

for _ in 1 2 3 4 5; do
  "${compose[@]}" exec -T pg_replica sh -c \
    'PGPASSWORD="$AI_READONLY_PASSWORD" psql -X -h 127.0.0.1 -U ai_readonly -d "$POSTGRES_DB" -Atc "SELECT pg_sleep(6)"' >/dev/null 2>&1 &
done
sleep 3
if out=$(run "SELECT 1" 2>&1); then
  fail "connection limit" "6th connection succeeded"
else
  pass "connection limit"
fi
wait || true

if (( failures > 0 )); then
  printf '%d check(s) failed\n' "$failures"
  exit 1
fi
printf 'all checks passed\n'
