# Schema: read-only analytics views

Use these table names unqualified (`orders`, not `public.orders`).
Every view is read-only and contains only the columns listed here.

## categories (3 columns)
- id (integer, PK)
- name (text) — category name, e.g. Electronics, Home, Sports
- description (text)

## products (5 columns)
- id (integer, PK)
- name (text) — product name
- category_id (integer, FK → categories.id)
- unit_price (numeric) — list price; the realized sale price is in order_items.unit_price
- is_active (boolean) — still on sale

## customers (2 columns)
- id (integer, PK)
- full_name (text) — customer full name

## suppliers (2 columns)
- id (integer, PK)
- name (text) — supplier company name

## employees (6 columns)
- id (integer, PK)
- full_name (text)
- department (text) — e.g. Sales, Logistics
- title (text) — e.g. CEO, Specialist
- hire_date (date)
- manager_id (integer, FK → employees.id) — NULL for the top manager

## orders (6 columns)
- id (integer, PK)
- customer_id (integer, FK → customers.id)
- platform (text) — web | mobile | trendyol | hepsiburada | n11
- order_date (date)
- status (text) — created | paid | shipped | delivered | cancelled
- total_amount (numeric) — tax included

## order_items (5 columns)
- id (integer, PK)
- order_id (integer, FK → orders.id)
- product_id (integer, FK → products.id)
- quantity (integer) — units bought
- unit_price (numeric) — price at sale time, discount included

## payments (7 columns)
- id (integer, PK)
- order_id (integer, FK → orders.id)
- customer_id (integer, FK → customers.id)
- amount (numeric)
- method (text) — credit_card | debit_card | bank_transfer | cash
- status (text) — success | failed | pending | refunded
- paid_at (timestamp) — payment attempt time

## invoices (8 columns)
- id (integer, PK)
- invoice_number (text, unique)
- order_id (integer, FK → orders.id)
- customer_id (integer, FK → customers.id)
- total_amount (numeric)
- issued_at (date)
- due_at (date)
- status (text) — issued | paid | overdue | cancelled

## shipments (6 columns)
- id (integer, PK)
- order_id (integer, FK → orders.id)
- carrier (text)
- shipped_at (timestamp)
- delivered_at (timestamp) — NULL when not delivered
- status (text) — preparing | in_transit | delivered | returned

## returns (6 columns)
- id (integer, PK)
- order_id (integer, FK → orders.id)
- returned_at (date)
- reason (text) — defective | wrong_item | not_needed | late_delivery
- quantity (integer)
- refund_amount (numeric)

## purchases (6 columns)
- id (integer, PK)
- supplier_id (integer, FK → suppliers.id)
- product_id (integer, FK → products.id)
- quantity (integer)
- unit_cost (numeric)
- purchased_at (date)

## inventory (5 columns)
- id (integer, PK)
- product_id (integer, FK → products.id)
- quantity (integer) — current stock on hand
- warehouse (text) — e.g. Merkez, Izmir
- last_counted_at (timestamp)

## audit_trail (7 columns)
- id (bigint, PK)
- actor (text)
- action (text)
- entity_table (text)
- entity_id (bigint)
- detail (text) — raw change payload (JSON text)
- created_at (timestamp)
