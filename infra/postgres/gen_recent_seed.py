#!/usr/bin/env python3
"""gen_recent_seed.py — Idempotent recent demo data generator (last 120 days up to today).

Preserves the golden-set fixture (orders.id 1..118, 2025-01-01..2025-09-28) untouched.
Writes recent demo records starting at orders.id >= 1001 so live Slack demos with
real-time REFERENCE_DATE (empty -> Europe/Istanbul today) answer relative-date questions
("bu ay", "geçtiğimiz ay", "son 30 gün", "son 3 ay trend") with realistic, consistent data.

Usage:
    python3 infra/postgres/gen_recent_seed.py | docker compose exec -T postgres ...
    # or via Makefile:
    make seed-recent
"""

from __future__ import annotations

import argparse
import datetime as dt
import random
from decimal import Decimal

D = Decimal

# Product list prices matching 02_seed.sql (id 1..30)
PRODUCT_PRICES: dict[int, Decimal] = {
    1: D("1299.90"), 2: D("21999.00"), 3: D("24999.00"), 4: D("899.90"), 5: D("3499.00"),
    6: D("4499.00"), 7: D("7999.00"), 8: D("1299.00"), 9: D("649.90"), 10: D("3999.00"),
    11: D("2199.00"), 12: D("349.90"), 13: D("899.00"), 14: D("8499.00"), 15: D("279.90"),
    16: D("799.00"), 17: D("3499.00"), 18: D("549.00"), 19: D("1599.00"), 20: D("449.00"),
    21: D("899.00"), 22: D("1299.00"), 23: D("189.90"), 24: D("249.90"), 25: D("649.00"),
    26: D("349.00"), 27: D("199.90"), 28: D("289.00"), 29: D("459.00"), 30: D("149.90"),
}

PLATFORMS = [
    ("hepsiburada", 0.30),
    ("trendyol", 0.25),
    ("mobile", 0.22),
    ("web", 0.15),
    ("n11", 0.08),
]
STATUSES = [
    ("delivered", 0.72),
    ("shipped", 0.10),
    ("paid", 0.08),
    ("cancelled", 0.10),
]
PAY_METHODS = [
    ("credit_card", 0.58),
    ("debit_card", 0.22),
    ("bank_transfer", 0.15),
    ("cash", 0.05),
]
CARRIERS = ["Yurtiçi Kargo", "Aras Kargo", "MNG Kargo", "HepsiJet", "Trendyol Express"]
RETURN_REASONS = ["defective", "wrong_item", "not_needed", "late_delivery"]

DEMO_ORDER_ID_START = 1001
DEMO_ITEM_ID_START = 5001
DEMO_PAYMENT_ID_START = 5001
DEMO_INVOICE_ID_START = 5001
DEMO_SHIPMENT_ID_START = 5001
DEMO_RETURN_ID_START = 5001


def q2(v: Decimal) -> Decimal:
    return v.quantize(D("0.01"))


def weighted(rng: random.Random, options: list[tuple[str, float]]) -> str:
    r = rng.random() * sum(w for _, w in options)
    acc = 0.0
    for val, w in options:
        acc += w
        if r <= acc:
            return val
    return options[-1][0]


def generate_sql(as_of: dt.date, *, days: int = 365, num_orders: int = 240) -> str:
    rng = random.Random(20261221)
    start_date = as_of - dt.timedelta(days=days - 1)

    lines: list[str] = [
        "-- Auto-generated recent demo dataset (idempotent, orders.id >= 1001).",
        f"-- Window: {start_date.isoformat()} .. {as_of.isoformat()} ({num_orders} orders)",
        "BEGIN;",
        f"DELETE FROM public.returns     WHERE order_id >= {DEMO_ORDER_ID_START};",
        f"DELETE FROM public.shipments   WHERE order_id >= {DEMO_ORDER_ID_START};",
        f"DELETE FROM public.invoices    WHERE order_id >= {DEMO_ORDER_ID_START};",
        f"DELETE FROM public.payments    WHERE order_id >= {DEMO_ORDER_ID_START};",
        f"DELETE FROM public.order_items WHERE order_id >= {DEMO_ORDER_ID_START};",
        f"DELETE FROM public.orders      WHERE id       >= {DEMO_ORDER_ID_START};",
        "",
    ]

    item_id = DEMO_ITEM_ID_START
    pay_id = DEMO_PAYMENT_ID_START
    inv_id = DEMO_INVOICE_ID_START
    ship_id = DEMO_SHIPMENT_ID_START
    ret_id = DEMO_RETURN_ID_START

    order_rows: list[str] = []
    item_rows: list[str] = []
    pay_rows: list[str] = []
    inv_rows: list[str] = []
    ship_rows: list[str] = []
    ret_rows: list[str] = []

    # Distribute dates across the 120-day window with slight upward momentum in recent months.
    dates: list[dt.date] = []
    for i in range(num_orders):
        # Quadratic bias slightly favors more recent weeks while keeping every month populated.
        frac = (i / max(num_orders - 1, 1)) ** 0.85
        offset = int(round(frac * (days - 1)))
        dates.append(start_date + dt.timedelta(days=offset))
    rng.shuffle(dates)
    dates.sort()

    for idx, order_date in enumerate(dates):
        oid = DEMO_ORDER_ID_START + idx
        cust_id = rng.randint(1, 30)
        platform = weighted(rng, PLATFORMS)
        # Keep very recent orders realistic (last 2 days mostly paid/shipped/delivered)
        if (as_of - order_date).days <= 2:
            status = rng.choice(["paid", "shipped", "delivered"])
        else:
            status = weighted(rng, STATUSES)

        n_items = rng.choices([1, 2, 3], weights=[0.45, 0.38, 0.17])[0]
        chosen_products = rng.sample(list(PRODUCT_PRICES.keys()), k=n_items)

        total = D("0.00")
        first_item_qty = 1
        first_item_price = D("0.00")
        for j, pid in enumerate(chosen_products):
            qty = rng.choices([1, 2, 3, 4], weights=[0.50, 0.30, 0.14, 0.06])[0]
            discount = rng.choice([D("1.00"), D("0.95"), D("0.90")])
            unit_price = q2(PRODUCT_PRICES[pid] * discount)
            line_total = q2(unit_price * qty)
            total += line_total
            if j == 0:
                first_item_qty = qty
                first_item_price = unit_price
            item_rows.append(
                f"({item_id}, {oid}, {pid}, {qty}, {unit_price:.2f})"
            )
            item_id += 1

        order_rows.append(
            f"({oid}, {cust_id}, '{platform}', '{order_date.isoformat()}', '{status}', {total:.2f})"
        )

        # Payment
        method = weighted(rng, PAY_METHODS)
        pay_status = "refunded" if status == "cancelled" else ("failed" if rng.random() < 0.05 else "success")
        paid_ts = f"{order_date.isoformat()} {rng.randint(9, 21):02d}:{rng.randint(0, 59):02d}:00"
        pay_rows.append(
            f"({pay_id}, {oid}, {cust_id}, {total:.2f}, '{method}', '{pay_status}', '{paid_ts}')"
        )
        pay_id += 1

        # Invoice
        inv_status = "cancelled" if status == "cancelled" else ("paid" if pay_status == "success" else "overdue")
        due_date = order_date + dt.timedelta(days=14)
        inv_rows.append(
            f"({inv_id}, 'INV-DEMO-{oid}', {oid}, {cust_id}, {total:.2f}, "
            f"'{order_date.isoformat()}', '{due_date.isoformat()}', '{inv_status}')"
        )
        inv_id += 1

        # Shipment (for shipped/delivered)
        if status in ("shipped", "delivered"):
            carrier = rng.choice(CARRIERS)
            ship_day = min(order_date + dt.timedelta(days=1), as_of)
            shipped_ts = f"{ship_day.isoformat()} 11:30:00"
            if status == "delivered":
                deliv_day = min(ship_day + dt.timedelta(days=rng.randint(1, 3)), as_of)
                deliv_sql = f"'{deliv_day.isoformat()} 16:15:00'"
                ship_status = "delivered"
            else:
                deliv_sql = "NULL"
                ship_status = "in_transit"
            ship_rows.append(
                f"({ship_id}, {oid}, '{carrier}', '{shipped_ts}', {deliv_sql}, '{ship_status}')"
            )
            ship_id += 1

            # Realistic ~12% returns on delivered orders
            if status == "delivered" and (as_of - order_date).days >= 5 and rng.random() < 0.12:
                ret_day = min(order_date + dt.timedelta(days=rng.randint(4, 10)), as_of)
                reason = rng.choice(RETURN_REASONS)
                ret_qty = 1 if first_item_qty == 1 else rng.randint(1, first_item_qty)
                refund = q2(first_item_price * ret_qty)
                ret_rows.append(
                    f"({ret_id}, {oid}, '{ret_day.isoformat()}', '{reason}', {ret_qty}, {refund:.2f})"
                )
                ret_id += 1

    lines.append(
        "INSERT INTO public.orders (id, customer_id, platform, order_date, status, total_amount) VALUES\n  "
        + ",\n  ".join(order_rows)
        + ";"
    )
    lines.append(
        "INSERT INTO public.order_items (id, order_id, product_id, quantity, unit_price) VALUES\n  "
        + ",\n  ".join(item_rows)
        + ";"
    )
    lines.append(
        "INSERT INTO public.payments (id, order_id, customer_id, amount, method, status, paid_at) VALUES\n  "
        + ",\n  ".join(pay_rows)
        + ";"
    )
    lines.append(
        "INSERT INTO public.invoices (id, invoice_number, order_id, customer_id, total_amount, issued_at, due_at, status) VALUES\n  "
        + ",\n  ".join(inv_rows)
        + ";"
    )
    if ship_rows:
        lines.append(
            "INSERT INTO public.shipments (id, order_id, carrier, shipped_at, delivered_at, status) VALUES\n  "
            + ",\n  ".join(ship_rows)
            + ";"
        )
    if ret_rows:
        lines.append(
            "INSERT INTO public.returns (id, order_id, returned_at, reason, quantity, refund_amount) VALUES\n  "
            + ",\n  ".join(ret_rows)
            + ";"
        )

    lines.extend([
        "SELECT setval('public.orders_id_seq',      (SELECT GREATEST(COALESCE(MAX(id), 1), 1) FROM public.orders));",
        "SELECT setval('public.order_items_id_seq', (SELECT GREATEST(COALESCE(MAX(id), 1), 1) FROM public.order_items));",
        "SELECT setval('public.payments_id_seq',    (SELECT GREATEST(COALESCE(MAX(id), 1), 1) FROM public.payments));",
        "SELECT setval('public.invoices_id_seq',    (SELECT GREATEST(COALESCE(MAX(id), 1), 1) FROM public.invoices));",
        "SELECT setval('public.shipments_id_seq',   (SELECT GREATEST(COALESCE(MAX(id), 1), 1) FROM public.shipments));",
        "SELECT setval('public.returns_id_seq',     (SELECT GREATEST(COALESCE(MAX(id), 1), 1) FROM public.returns));",
        "COMMIT;",
        "",
    ])
    return "\n".join(lines)


def main() -> None:
    parser = argparse.ArgumentParser(description="Generate idempotent recent demo SQL seed.")
    parser.add_argument("--as-of", default="", help="Reference end date YYYY-MM-DD (default: today)")
    parser.add_argument("--days", type=int, default=365, help="Lookback window in days (default: 365)")
    parser.add_argument("--orders", type=int, default=240, help="Number of recent orders (default: 240)")
    args = parser.parse_args()
    as_of = dt.date.fromisoformat(args.as_of) if args.as_of else dt.date.today()
    print(generate_sql(as_of, days=args.days, num_orders=args.orders))


if __name__ == "__main__":
    main()
