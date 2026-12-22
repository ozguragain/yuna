-- 06_publication.sql — Prod Publisher (Logical Replication) kurulumu
-- Idempotent: tekrar çalıştırıldığında mevcut rol/publication'ı güvenle günceller.
-- Kolon-filtreli PUBLICATION: [STRICT] PII kolonları prod'dan hiç çıkmaz.

\set ON_ERROR_STOP on
\getenv repl_pwd REPLICATION_PASSWORD
\if :{?repl_pwd}
\else
  \warn 'REPLICATION_PASSWORD is required'
  \quit 1
\endif

SELECT current_database() AS dbname \gset

DO $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'yuna_replicator') THEN
    CREATE ROLE yuna_replicator LOGIN REPLICATION CONNECTION LIMIT 4;
  END IF;
END
$$;

ALTER ROLE yuna_replicator LOGIN REPLICATION CONNECTION LIMIT 4;
ALTER ROLE yuna_replicator PASSWORD :'repl_pwd';

GRANT CONNECT ON DATABASE :"dbname" TO yuna_replicator;
GRANT USAGE ON SCHEMA public TO yuna_replicator;

-- Yalnızca yayınlanan tablo ve PII'siz kolonlarda en az yetkili SELECT.
GRANT SELECT ON TABLE
  public.categories,
  public.products,
  public.orders,
  public.order_items,
  public.inventory,
  public.purchases,
  public.payments,
  public.invoices,
  public.shipments,
  public.returns,
  public.audit_trail
TO yuna_replicator;

GRANT SELECT (id, name) ON public.suppliers TO yuna_replicator;
GRANT SELECT (id, full_name) ON public.customers TO yuna_replicator;
GRANT SELECT (id, full_name, department, title, hire_date, manager_id) ON public.employees TO yuna_replicator;

DO $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_publication WHERE pubname = 'yuna_pub') THEN
    CREATE PUBLICATION yuna_pub FOR TABLE
      public.categories,
      public.suppliers (id, name),
      public.customers (id, full_name),
      public.employees (id, full_name, department, title, hire_date, manager_id),
      public.products,
      public.orders,
      public.order_items,
      public.inventory,
      public.purchases,
      public.payments,
      public.invoices,
      public.shipments,
      public.returns,
      public.audit_trail;
  END IF;
END
$$;
