-- 07_subscription.sql — pg_replica (Analytics Subscriber) subscription kurulumu
-- Idempotent: subscription zaten varsa yalnızca REFRESH PUBLICATION yapar.
-- DİKKAT: initdb içinde değil, her iki Postgres healthy olduktan sonra replica-init
-- one-shot servisi tarafından çalıştırılır.

\set ON_ERROR_STOP on
\getenv repl_pwd REPLICATION_PASSWORD
\if :{?repl_pwd}
\else
  \warn 'REPLICATION_PASSWORD is required'
  \quit 1
\endif

\getenv pub_host PUBLISHER_HOST
\if :{?pub_host}
\else
  \set pub_host 'postgres'
\endif

\getenv pub_db PUBLISHER_DB
\if :{?pub_db}
\else
  \set pub_db 'company'
\endif

SELECT format(
  'host=%s port=5432 dbname=%s user=yuna_replicator password=%s',
  :'pub_host',
  :'pub_db',
  :'repl_pwd'
) AS sub_conninfo \gset

SELECT EXISTS (
  SELECT 1 FROM pg_subscription WHERE subname = 'yuna_sub'
) AS sub_exists \gset

\if :sub_exists
  ALTER SUBSCRIPTION yuna_sub REFRESH PUBLICATION;
\else
  CREATE SUBSCRIPTION yuna_sub
    CONNECTION :'sub_conninfo'
    PUBLICATION yuna_pub
    WITH (copy_data = true, create_slot = true, enabled = true);
\endif
