\set ON_ERROR_STOP on

CREATE SCHEMA IF NOT EXISTS ai;
COMMENT ON SCHEMA ai IS 'AI-facing read-only views; column policy lives here.';

-- SELECT * expands at view creation, so later base columns stay hidden.
CREATE OR REPLACE VIEW ai.categories  AS SELECT * FROM public.categories;
CREATE OR REPLACE VIEW ai.products    AS SELECT * FROM public.products;
CREATE OR REPLACE VIEW ai.orders      AS SELECT * FROM public.orders;
CREATE OR REPLACE VIEW ai.order_items AS SELECT * FROM public.order_items;
CREATE OR REPLACE VIEW ai.inventory   AS SELECT * FROM public.inventory;
CREATE OR REPLACE VIEW ai.purchases   AS SELECT * FROM public.purchases;
CREATE OR REPLACE VIEW ai.payments    AS SELECT * FROM public.payments;
CREATE OR REPLACE VIEW ai.invoices    AS SELECT * FROM public.invoices;
CREATE OR REPLACE VIEW ai.shipments   AS SELECT * FROM public.shipments;
CREATE OR REPLACE VIEW ai.returns     AS SELECT * FROM public.returns;
CREATE OR REPLACE VIEW ai.audit_trail AS SELECT * FROM public.audit_trail;

-- Sensitive tables expose only the approved columns.
CREATE OR REPLACE VIEW ai.customers AS
SELECT id, full_name
FROM public.customers;

CREATE OR REPLACE VIEW ai.suppliers AS
SELECT id, name
FROM public.suppliers;

CREATE OR REPLACE VIEW ai.employees AS
SELECT id, full_name, department, title, hire_date, manager_id
FROM public.employees;
