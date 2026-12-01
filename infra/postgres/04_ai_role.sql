\set ON_ERROR_STOP on
\getenv pwd AI_READONLY_PASSWORD
\if :{?pwd}
\else
  \warn 'AI_READONLY_PASSWORD is required'
  \quit 1
\endif

SELECT current_database() AS dbname \gset

DO $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'ai_readonly') THEN
    CREATE ROLE ai_readonly LOGIN CONNECTION LIMIT 5;
  END IF;
END
$$;

ALTER ROLE ai_readonly LOGIN CONNECTION LIMIT 5;
ALTER ROLE ai_readonly PASSWORD :'pwd';
ALTER ROLE ai_readonly SET default_transaction_read_only = on;
ALTER ROLE ai_readonly SET statement_timeout = '15s';
ALTER ROLE ai_readonly SET lock_timeout = '2s';
ALTER ROLE ai_readonly SET idle_in_transaction_session_timeout = '10s';
ALTER ROLE ai_readonly SET search_path = ai, pg_catalog, pg_temp;

-- Revoking TEMP also prevents temp-table shadowing.
REVOKE ALL ON DATABASE :"dbname" FROM PUBLIC;
GRANT CONNECT ON DATABASE :"dbname" TO ai_readonly;

REVOKE ALL ON SCHEMA public FROM PUBLIC;
REVOKE ALL ON SCHEMA public FROM ai_readonly;
REVOKE ALL ON ALL TABLES IN SCHEMA public FROM ai_readonly;
REVOKE ALL ON ALL SEQUENCES IN SCHEMA public FROM ai_readonly;
REVOKE EXECUTE ON ALL FUNCTIONS IN SCHEMA public FROM PUBLIC;

REVOKE ALL ON SCHEMA ai FROM PUBLIC;
REVOKE ALL ON SCHEMA ai FROM ai_readonly;
GRANT USAGE ON SCHEMA ai TO ai_readonly;
REVOKE ALL ON ALL TABLES IN SCHEMA ai FROM PUBLIC;
REVOKE ALL ON ALL TABLES IN SCHEMA ai FROM ai_readonly;
-- ai contains only views, so ALL TABLES is fail-closed here.
GRANT SELECT ON ALL TABLES IN SCHEMA ai TO ai_readonly;
