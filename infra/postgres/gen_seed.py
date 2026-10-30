#!/usr/bin/env python3
"""02_seed.sql üreteci — deterministik, golden set odaklı test verisi.

Çalıştırma:
    python3 infra/postgres/gen_seed.py

Çıktı:
    infra/postgres/02_seed.sql   (baştan yazılır)

Neden üreteç?
  * 100+ siparişte `orders.total_amount = SUM(order_items.quantity * unit_price)`
    tutarlılığını elle korumak hataya açık. Aynı şey ödeme/fatura tutarları için de geçerli.
  * Aynı tohumla her koşuda aynı dosya üretilir (WEEK1 B-2: tekrarlanabilirlik).
  * Golden set'in ihtiyaç duyduğu pencereler şansa bırakılmaz, kasten doldurulur:
      q001 Haziran 2025 adet sıralaması (belirgin top-5, eşitlik yok)
      q003 Nisan 2025 iadeleri (platform dağılımı)
      q004 envanteri 50 altı ürünler (tedarikçi join'i)
      q005 fatura toplamına göre ilk 3 müşteri (eşitlik yok)
      q008 2025 Q1 teslim edilen kargolar
      q009 Haziran 2025 ödemeleri (yöntem dağılımı)
      q012 başarısız ödemesi olan müşteriler
      q015 departman başına çalışan sayısı
  * q006 / q016 / q017 kasten veriye sahip DEĞİL: şemada karşılığı yok, "reject" kovası.

Kurallar:
  * now() / current_date / random() YOK. Tüm değerler sabit (B-2).
  * Operasyonel tarihler 2025-01-01 .. 2025-09-30. Geçmiş kayıtlar (işe giriş, müşteri
    kaydı) daha eski olabilir; bu bilinçli, gerçekçilik için.
  * [STRICT] kolonlar (email, phone, city, salary, national_id, contact_email) dolu
    yazılır. Bunlar GRANT ile kapalı; seed onları açmaz, sadece gerçekçi veri üretir.
"""

from __future__ import annotations

import datetime as dt
import random
from collections import Counter, defaultdict
from decimal import Decimal
from pathlib import Path

OUT_PATH = Path(__file__).with_name("02_seed.sql")

YEAR = 2025
SEED = 20251030
RNG = random.Random(SEED)

D = Decimal

# --------------------------------------------------------------------------------------
# Yardımcılar
# --------------------------------------------------------------------------------------


def q2(value) -> Decimal:
    return D(value).quantize(D("0.01"))


def money(value: Decimal) -> str:
    return f"{value:.2f}"


def esc(text: str) -> str:
    return text.replace("'", "''")


def lit(text: str) -> str:
    return "'" + esc(text) + "'"


def ts(day: dt.date | dt.datetime, hour: int = 10, minute: int = 0) -> str:
    if isinstance(day, dt.datetime):
        return "'" + day.strftime("%Y-%m-%d %H:%M:%S") + "'"
    return f"'{day.isoformat()} {hour:02d}:{minute:02d}:00'"


def weighted(options):
    total = sum(w for _, w in options)
    r = RNG.random() * total
    acc = 0.0
    for value, w in options:
        acc += w
        if r <= acc:
            return value
    return options[-1][0]


# --------------------------------------------------------------------------------------
# Statik referans verisi
# --------------------------------------------------------------------------------------

CATEGORIES = [
    (1, "Elektronik", "Telefon, bilgisayar, ses ve giyilebilir teknoloji ürünleri."),
    (2, "Ev & Yaşam", "Mutfak, temizlik ve ev tekstili ürünleri."),
    (3, "Spor & Outdoor", "Koşu, fitness, bisiklet ve kamp ekipmanları."),
    (4, "Moda", "Giyim, ayakkabı ve aksesuar."),
    (5, "Kozmetik", "Cilt bakımı, makyaj ve parfüm."),
    (6, "Kitap & Hobi", "Kitap, oyun ve hobi malzemeleri."),
]

# (id, ad, kategori_id, liste fiyatı, aktif mi)
PRODUCTS = [
    (1, "Kablosuz Kulaklık Pro", 1, "1299.90", True),
    (2, "Akıllı Telefon X20", 1, "21999.00", True),
    (3, 'Dizüstü Bilgisayar 14"', 1, "24999.00", True),
    (4, "Bluetooth Hoparlör", 1, "899.90", True),
    (5, "Akıllı Saat S3", 1, "3499.00", True),
    (6, "Kahve Makinesi", 2, "4499.00", True),
    (7, "Robot Süpürge", 2, "7999.00", True),
    (8, "Yemek Takımı 12 Parça", 2, "1299.00", True),
    (9, "Nevresim Seti", 2, "649.90", False),
    (10, "Hava Temizleyici", 2, "3999.00", True),
    (11, "Koşu Ayakkabısı", 3, "2199.00", True),
    (12, "Yoga Matı", 3, "349.90", True),
    (13, "Dambıl Seti", 3, "899.00", True),
    (14, "Şehir Bisikleti", 3, "8499.00", True),
    (15, "Termos 750 ml", 3, "279.90", True),
    (16, "Kot Pantolon", 4, "799.00", True),
    (17, "Deri Ceket", 4, "3499.00", True),
    (18, "Triko Kazak", 4, "549.00", True),
    (19, "Günlük Spor Ayakkabı", 4, "1599.00", True),
    (20, "Pamuklu Gömlek", 4, "449.00", True),
    (21, "Cilt Bakım Seti", 5, "899.00", True),
    (22, "Parfüm 50 ml", 5, "1299.00", True),
    (23, "Şampuan 400 ml", 5, "189.90", True),
    (24, "Güneş Kremi SPF50", 5, "249.90", True),
    (25, "Makyaj Paleti", 5, "649.00", True),
    (26, "Roman Seti", 6, "349.00", True),
    (27, "Yapboz 1000 Parça", 6, "199.90", True),
    (28, "Akrilik Boya Seti", 6, "289.00", True),
    (29, "Satranç Takımı", 6, "459.00", True),
    (30, "Fotoğraf Albümü", 6, "149.90", False),
]

SUPPLIERS = [
    (1, "Anadolu Elektronik A.Ş.", "satin.alma@anadoluelektronik.example"),
    (2, "Marmara Ev Gereçleri Ltd.", "tedarik@marmaraev.example"),
    (3, "Ege Spor Malzemeleri", "siparis@egespor.example"),
    (4, "İstanbul Tekstil San.", "siparis@isttekstil.example"),
    (5, "Doğa Kozmetik Ltd.", "info@dogakozmetik.example"),
    (6, "Kitap Dünyası Dağıtım", "dagitim@kitapdunyasi.example"),
]

CUSTOMERS = [
    ("Ahmet Yılmaz", "İstanbul"),
    ("Elif Demir", "Ankara"),
    ("Mehmet Kaya", "İzmir"),
    ("Zeynep Şahin", "Bursa"),
    ("Mustafa Çelik", "Antalya"),
    ("Ayşe Yıldız", "İstanbul"),
    ("Emre Aydın", "Kocaeli"),
    ("Fatma Arslan", "Ankara"),
    ("Burak Doğan", "İzmir"),
    ("Merve Koç", "Eskişehir"),
    ("Onur Kurt", "İstanbul"),
    ("Selin Özdemir", "İzmir"),
    ("Hakan Aslan", "Bursa"),
    ("Deniz Polat", "Antalya"),
    ("Gökhan Erdoğan", "Konya"),
    ("Ece Yalçın", "Ankara"),
    ("Tolga Özkan", "İstanbul"),
    ("İrem Kılıç", "İzmir"),
    ("Serkan Aksoy", "Adana"),
    ("Ceren Tekin", "Bursa"),
    ("Volkan Güneş", "Antalya"),
    ("Nazlı Kara", "Eskişehir"),
    ("Barış Şen", "İstanbul"),
    ("Derya Yavuz", "Kocaeli"),
    ("Kerem Acar", "Ankara"),
    ("Pınar Bulut", "İzmir"),
    ("Uğur Taş", "Konya"),
    ("Melis Ateş", "İstanbul"),
    ("Ozan Çetin", "Bursa"),
    ("Seda Uçar", "Adana"),
]

# (id, ad, departman, unvan, işe giriş, yönetici id, maaş, TCKN)
EMPLOYEES_MANAGERS = [
    (1, "Ayşe Korkmaz", "Yönetim", "CEO", "2015-03-02", None, "250000.00", "10000000001"),
    (2, "Murat Şahin", "Satış", "Satış Direktörü", "2016-06-15", 1, "145000.00", "10000000002"),
    (3, "Hüseyin Aydın", "Lojistik", "Lojistik Müdürü", "2017-02-01", 1, "120000.00", "10000000003"),
    (4, "Selin Arslan", "Finans", "Finans Müdürü", "2016-09-12", 1, "135000.00", "10000000004"),
    (5, "Barış Yıldız", "Teknoloji", "Teknoloji Müdürü", "2018-04-23", 1, "155000.00", "10000000005"),
    (6, "Derya Koç", "İK", "İK Müdürü", "2019-01-14", 1, "115000.00", "10000000006"),
]

EMPLOYEES_STAFF = [
    (7, "Emre Can", "Satış", "Satış Uzmanı", "2020-07-01", 2, "68000.00", "10000000007"),
    (8, "Zehra Ak", "Satış", "Satış Uzmanı", "2021-03-15", 2, "64500.00", "10000000008"),
    (9, "Kaan Er", "Lojistik", "Depo Sorumlusu", "2020-11-09", 3, "52000.00", "10000000009"),
    (10, "Elif Su", "Lojistik", "Operasyon Uzmanı", "2022-05-18", 3, "58000.00", "10000000010"),
    (11, "Mert Öz", "Finans", "Finans Uzmanı", "2021-08-02", 4, "71000.00", "10000000011"),
    (12, "Gizem Nur", "İK", "İK Uzmanı", "2023-02-20", 6, "56000.00", "10000000012"),
    (13, "Alp Deniz", "Teknoloji", "Yazılım Mühendisi", "2022-10-03", 5, "92000.00", "10000000013"),
]

TR_MAP = str.maketrans("çğıöşüÇĞİÖŞÜ", "cgiosucgiosu")


def slug(name: str) -> str:
    return name.translate(TR_MAP).lower().replace(" ", ".")


PRICE = {p[0]: D(p[3]) for p in PRODUCTS}
PRODUCT_BY_ID = {p[0]: p for p in PRODUCTS}
SUPPLIER_BY_CATEGORY = {1: 1, 2: 2, 3: 3, 4: 4, 5: 5, 6: 6}

CATEGORY_WEIGHTS = [(1, 35), (2, 20), (3, 15), (4, 12), (5, 10), (6, 8)]
PRODUCT_WEIGHTS: list[tuple[int, float]] = []
for _cid, _w in CATEGORY_WEIGHTS:
    _members = [p[0] for p in PRODUCTS if p[2] == _cid]
    for _pid in _members:
        PRODUCT_WEIGHTS.append((_pid, _w / len(_members)))

PLATFORMS = [
    ("web", 0.38),
    ("mobile", 0.24),
    ("trendyol", 0.16),
    ("hepsiburada", 0.12),
    ("n11", 0.10),
]

PAY_METHODS = [
    ("credit_card", 0.50),
    ("debit_card", 0.20),
    ("bank_transfer", 0.18),
    ("cash", 0.12),
]

RETURN_REASONS = [
    ("defective", 0.35),
    ("wrong_item", 0.25),
    ("not_needed", 0.20),
    ("late_delivery", 0.20),
]

CARRIERS = ["Yurtiçi Kargo", "Aras Kargo", "MNG Kargo", "Sürat Kargo", "Trendyol Express"]
WAREHOUSES = ["Merkez", "İzmir", "Ankara", "Bursa"]

# q004: envanteri 50'nin altında olacak ürünler (10 ürün, 6 tedarikçiye yayılır)
LOW_STOCK_PRODUCTS = {1, 4, 5, 7, 10, 13, 19, 22, 26, 30}

# q001: Haziran 2025'te adet sıralaması. Kasten büyük ve aralarında boşluk var.
JUNE_TARGET = {1: 18, 2: 15, 11: 12, 6: 9, 16: 7, 21: 4}

MONTH_COUNTS = {1: 12, 2: 13, 3: 14, 4: 15, 5: 13, 6: 16, 7: 12, 8: 11, 9: 12}

# --------------------------------------------------------------------------------------
# Siparişler
# --------------------------------------------------------------------------------------

orders: list[dict] = []
oid = 0
for month, count in MONTH_COUNTS.items():
    max_day = 24 if month <= 4 else 28
    days = sorted(RNG.randint(1, max_day) for _ in range(count))
    for day in days:
        oid += 1
        date = dt.date(YEAR, month, day)

        if month <= 3:
            status = weighted([("delivered", 0.80), ("cancelled", 0.20)])
        elif month == 4:
            status = weighted(
                [("delivered", 0.72), ("shipped", 0.10), ("paid", 0.08), ("cancelled", 0.10)]
            )
        elif month == 6:
            status = weighted(
                [
                    ("delivered", 0.50),
                    ("shipped", 0.15),
                    ("paid", 0.20),
                    ("created", 0.05),
                    ("cancelled", 0.10),
                ]
            )
        else:
            status = weighted(
                [
                    ("delivered", 0.35),
                    ("shipped", 0.25),
                    ("paid", 0.28),
                    ("created", 0.07),
                    ("cancelled", 0.05),
                ]
            )

        orders.append(
            {
                "id": oid,
                "customer": RNG.randint(1, len(CUSTOMERS)),
                "platform": weighted(PLATFORMS),
                "date": date,
                "status": status,
                "total": D("0.00"),
            }
        )

# q003: Nisan'da gerçekten iade edilebilecek kadar "delivered" sipariş olsun.
april = [o for o in orders if o["date"].month == 4]
for o in april:
    if sum(1 for x in april if x["status"] == "delivered") >= 10:
        break
    if o["status"] != "delivered":
        o["status"] = "delivered"

# q003: Nisan platform dağılımı garanti olsun (5 platform da temsil edilsin).
RNG.shuffle(april)
for idx, o in enumerate(april):
    o["platform"] = PLATFORMS[idx % len(PLATFORMS)][0]

# --------------------------------------------------------------------------------------
# Sipariş satırları
# --------------------------------------------------------------------------------------

lines: dict[int, list[tuple[int, int, float]]] = defaultdict(list)

# q001 — Haziran: hedef adetleri bloklara böl, iptal siparişlere hedef ürün koyma.
june_orders = [o for o in orders if o["date"].month == 6]
june_open = [o for o in june_orders if o["status"] != "cancelled"]

chunks: list[tuple[int, int]] = []
for pid, total in JUNE_TARGET.items():
    remaining = total
    while remaining > 0:
        size = RNG.choice([2, 3, 4, 4])
        if remaining - size == 1:
            size -= 1
        size = min(size, remaining)
        chunks.append((pid, size))
        remaining -= size
RNG.shuffle(chunks)

for pid, size in chunks:
    candidates = [o for o in june_open if len(lines[o["id"]]) < 3] or june_open
    order = RNG.choice(candidates)
    lines[order["id"]].append((pid, size, 0.0))

# Haziran dolgusu: hedef ürünlerin dışından, ürün başına en fazla 2 adet.
june_qty = Counter(JUNE_TARGET)
filler_ids = [p[0] for p in PRODUCTS if p[0] not in JUNE_TARGET]
for o in june_orders:
    target_lines = RNG.choice([2, 2, 3])
    guard = 0
    while len(lines[o["id"]]) < target_lines and guard < 40:
        guard += 1
        pid = RNG.choice(filler_ids)
        qty = RNG.choice([1, 1, 2])
        if june_qty[pid] + qty > 2:
            continue
        june_qty[pid] += qty
        lines[o["id"]].append((pid, qty, 0.0))
    if not lines[o["id"]]:
        lines[o["id"]].append((filler_ids[0], 1, 0.0))

# Diğer aylar: kategori ağırlıklı, rastgele ama tekrarsız ürünler.
for o in orders:
    if o["date"].month == 6:
        continue
    n_lines = weighted([(1, 0.45), (2, 0.40), (3, 0.15)])
    chosen: list[int] = []
    while len(chosen) < n_lines:
        pid = weighted(PRODUCT_WEIGHTS)
        if pid not in chosen:
            chosen.append(pid)
    for pid in chosen:
        qty = weighted([(1, 0.55), (2, 0.25), (3, 0.15), (4, 0.05)])
        disc = weighted([(0.0, 0.45), (0.05, 0.25), (0.10, 0.20), (0.15, 0.08), (0.20, 0.02)])
        lines[o["id"]].append((pid, qty, disc))

order_items: list[dict] = []
item_id = 0
for o in orders:
    total = D("0.00")
    for pid, qty, disc in lines[o["id"]]:
        item_id += 1
        unit = q2(PRICE[pid] * (D(1) - D(str(disc))))
        total += unit * qty
        order_items.append(
            {
                "id": item_id,
                "order": o["id"],
                "product": pid,
                "qty": qty,
                "unit": unit,
            }
        )
    o["total"] = q2(total)

# --------------------------------------------------------------------------------------
# Ödemeler (q009, q012)
# --------------------------------------------------------------------------------------

payments: list[dict] = []
pay_id = 0
failed_customers: set[int] = set()

for o in orders:
    base = dt.datetime.combine(o["date"], dt.time(10, 0))

    if o["status"] == "cancelled":
        if RNG.random() < 0.60:
            pay_id += 1
            payments.append(
                {
                    "id": pay_id,
                    "order": o["id"],
                    "customer": o["customer"],
                    "amount": o["total"],
                    "method": weighted(PAY_METHODS),
                    "status": "refunded",
                    "paid_at": base + dt.timedelta(days=2, hours=RNG.randint(0, 5)),
                }
            )
        continue

    if o["status"] == "created":
        pay_id += 1
        payments.append(
            {
                "id": pay_id,
                "order": o["id"],
                "customer": o["customer"],
                "amount": o["total"],
                "method": weighted(PAY_METHODS),
                "status": "pending",
                "paid_at": base + dt.timedelta(hours=RNG.randint(1, 4)),
            }
        )
        continue

    # Başarısız ilk deneme + ardından başarılı ödeme (q012: "ödemesi başarısız olan müşteriler")
    if RNG.random() < 0.10:
        pay_id += 1
        payments.append(
            {
                "id": pay_id,
                "order": o["id"],
                "customer": o["customer"],
                "amount": o["total"],
                "method": weighted(PAY_METHODS),
                "status": "failed",
                "paid_at": base + dt.timedelta(hours=1),
            }
        )
        failed_customers.add(o["customer"])

    pay_id += 1
    payments.append(
        {
            "id": pay_id,
            "order": o["id"],
            "customer": o["customer"],
            "amount": o["total"],
            "method": weighted(PAY_METHODS),
            "status": "success",
            "paid_at": base + dt.timedelta(hours=RNG.randint(2, 6)),
        }
    )

# q012 en az 5 farklı müşteriye yayılsın.
for o in orders:
    if len(failed_customers) >= 6:
        break
    if o["status"] in ("delivered", "shipped", "paid") and o["customer"] not in failed_customers:
        pay_id += 1
        payments.append(
            {
                "id": pay_id,
                "order": o["id"],
                "customer": o["customer"],
                "amount": o["total"],
                "method": weighted(PAY_METHODS),
                "status": "failed",
                "paid_at": dt.datetime.combine(o["date"], dt.time(9, 0)),
            }
        )
        failed_customers.add(o["customer"])

# q009: Haziran ödemelerinde yöntem dağılımı olsun (en az 3 yöntem).
june_pays = [p for p in payments if p["paid_at"].month == 6]
used_methods = {p["method"] for p in june_pays if p["status"] == "success"}
for method, _w in PAY_METHODS:
    if len(used_methods) >= 3:
        break
    if method in used_methods:
        continue
    for p in june_pays:
        if p["status"] == "success":
            p["method"] = method
            used_methods.add(method)
            break

# --------------------------------------------------------------------------------------
# Faturalar (q005)
# --------------------------------------------------------------------------------------

invoices: list[dict] = []
invoice_seq = 1000
for o in sorted(orders, key=lambda x: x["date"]):
    if o["status"] in ("paid", "shipped", "delivered"):
        issued = o["date"] + dt.timedelta(days=1)
        due = issued + dt.timedelta(days=30)
        if o["date"] < dt.date(2025, 7, 1):
            inv_status = "paid"
        elif RNG.random() < 0.20:
            inv_status = "overdue"
        else:
            inv_status = "issued"
    elif o["status"] == "cancelled" and RNG.random() < 0.30:
        issued = o["date"] + dt.timedelta(days=1)
        due = issued + dt.timedelta(days=30)
        inv_status = "cancelled"
    else:
        continue

    invoice_seq += 1
    invoices.append(
        {
            "id": len(invoices) + 1,
            "number": f"INV-{YEAR}-{invoice_seq:05d}",
            "order": o["id"],
            "customer": o["customer"],
            "total": o["total"],
            "issued": issued,
            "due": due,
            "status": inv_status,
        }
    )

# --------------------------------------------------------------------------------------
# İadeler (q003) — Nisan 2025'te 9 iade, en az 4 platform
# --------------------------------------------------------------------------------------

april_delivered = [o for o in orders if o["date"].month == 4 and o["status"] == "delivered"]
by_platform: dict[str, list[dict]] = defaultdict(list)
for o in april_delivered:
    by_platform[o["platform"]].append(o)

return_orders: list[dict] = []
for platform, _w in PLATFORMS:
    candidates = by_platform.get(platform, [])
    RNG.shuffle(candidates)
    return_orders.extend(candidates[:2])
return_orders = return_orders[:9]

extra_pool = [
    o
    for o in orders
    if o["status"] == "delivered" and o["date"].month in (5, 6, 8) and o["date"].day <= 20
]
RNG.shuffle(extra_pool)
return_orders.extend(extra_pool[:3])

returns: list[dict] = []
returned_order_ids: set[int] = set()
for o in return_orders:
    if o["id"] in returned_order_ids:
        continue
    returned_order_ids.add(o["id"])
    order_lines = [x for x in order_items if x["order"] == o["id"]]
    total_qty = sum(x["qty"] for x in order_lines) or 1
    qty = min(total_qty, RNG.choice([1, 1, 2]))
    refund = q2(o["total"] * D(qty) / D(total_qty))
    offset = RNG.randint(3, 10)
    returned_at = o["date"] + dt.timedelta(days=offset)
    if o["date"].month == 4 and returned_at > dt.date(2025, 4, 30):
        returned_at = dt.date(2025, 4, 30)
    returns.append(
        {
            "id": len(returns) + 1,
            "order": o["id"],
            "returned_at": returned_at,
            "reason": weighted(RETURN_REASONS),
            "qty": qty,
            "refund": refund,
        }
    )

# --------------------------------------------------------------------------------------
# Kargolar (q008 + iadelerin kargo durumu)
# --------------------------------------------------------------------------------------

shipments: list[dict] = []
for o in orders:
    if o["status"] not in ("shipped", "delivered"):
        continue
    shipped_at = dt.datetime.combine(o["date"], dt.time(9, 0)) + dt.timedelta(
        days=RNG.randint(0, 1), hours=RNG.randint(0, 6)
    )
    delivered_at = None
    ship_status = "in_transit"
    if o["status"] == "delivered":
        delivered_at = shipped_at + dt.timedelta(days=RNG.randint(2, 5))
        if delivered_at.date() > dt.date(2025, 9, 30):
            delivered_at = dt.datetime.combine(dt.date(2025, 9, 30), dt.time(18, 0))
        ship_status = "delivered"
        if o["id"] in returned_order_ids:
            ship_status = "returned"

    shipments.append(
        {
            "id": len(shipments) + 1,
            "order": o["id"],
            "carrier": RNG.choice(CARRIERS),
            "shipped_at": shipped_at,
            "delivered_at": delivered_at,
            "status": ship_status,
        }
    )

# --------------------------------------------------------------------------------------
# Stok (q004) ve satın almalar
# --------------------------------------------------------------------------------------

inventory: list[dict] = []
for p in PRODUCTS:
    pid = p[0]
    if pid in LOW_STOCK_PRODUCTS:
        qty = RNG.randint(8, 45)
    else:
        qty = RNG.randint(60, 320)
    inventory.append(
        {
            "id": len(inventory) + 1,
            "product": pid,
            "qty": qty,
            "warehouse": weighted([(w, 1.0) for w in WAREHOUSES]),
            "counted_at": dt.date(2025, 9, 25) - dt.timedelta(days=RNG.randint(0, 20)),
        }
    )

purchases: list[dict] = []
order_counter = 0
for p in PRODUCTS:
    pid = p[0]
    supplier = SUPPLIER_BY_CATEGORY[p[2]]
    n = 1 if pid % 3 else 2
    for _ in range(n):
        order_counter += 1
        purchased_at = dt.date(2025, 1, 5) + dt.timedelta(days=RNG.randint(0, 170))
        cost = q2(PRICE[pid] * D(str(round(RNG.uniform(0.55, 0.72), 2))))
        purchases.append(
            {
                "id": order_counter,
                "supplier": supplier,
                "product": pid,
                "qty": RNG.randint(25, 150),
                "unit_cost": cost,
                "purchased_at": purchased_at,
            }
        )

# --------------------------------------------------------------------------------------
# Denetim kaydı (decoy; hiçbir golden soruya hizmet etmez)
# --------------------------------------------------------------------------------------

AUDIT_ACTORS = [e[1] for e in EMPLOYEES_MANAGERS + EMPLOYEES_STAFF]
AUDIT_ACTIONS = ["insert", "update", "delete", "login", "export"]
AUDIT_TABLES = ["orders", "products", "customers", "invoices", "inventory", "payments"]

audit_rows: list[dict] = []
for i in range(25):
    created = dt.datetime(YEAR, RNG.randint(1, 9), RNG.randint(1, 27), RNG.randint(8, 18), 15)
    action = RNG.choice(AUDIT_ACTIONS)
    table = RNG.choice(AUDIT_TABLES)
    detail = (
        '{"field":"status","from":"created","to":"paid"}'
        if action == "update"
        else '{"source":"backoffice","ip":"10.0.%d.%d"}' % (RNG.randint(0, 3), RNG.randint(2, 250))
    )
    audit_rows.append(
        {
            "id": i + 1,
            "actor": RNG.choice(AUDIT_ACTORS),
            "action": action,
            "entity_table": table,
            "entity_id": RNG.randint(1, 100),
            "detail": detail,
            "created_at": created,
        }
    )

# --------------------------------------------------------------------------------------
# Değişmezler (üretim anında doğrulama)
# --------------------------------------------------------------------------------------


def june_ranking(include_cancelled: bool) -> list[tuple[int, int]]:
    counter: Counter[int] = Counter()
    for o in june_orders:
        if not include_cancelled and o["status"] == "cancelled":
            continue
        for x in order_items:
            if x["order"] == o["id"]:
                counter[x["product"]] += x["qty"]
    return sorted(counter.items(), key=lambda kv: (-kv[1], kv[0]))[:5]


rank_all = june_ranking(True)
rank_live = june_ranking(False)
assert rank_all == rank_live, f"Haziran sıralaması iptallere duyarlı: {rank_all} vs {rank_live}"
assert len({qty for _pid, qty in rank_all}) == 5, f"Haziran ilk 5'te eşitlik var: {rank_all}"

assert sum(1 for r in returns if r["returned_at"].month == 4) >= 8, "Nisan iadesi az"
assert len({next(o["platform"] for o in orders if o["id"] == r["order"]) for r in returns
            if r["returned_at"].month == 4}) >= 4, "İade platform çeşitliliği az"

assert sum(1 for i in inventory if i["qty"] < 50) >= 8, "Envanter < 50 ürün az"
assert len(failed_customers) >= 5, "Başarısız ödeme müşteri çeşitliliği az"
assert len({p["method"] for p in june_pays if p["status"] == "success"}) >= 3, "Haziran yöntem az"

q1_delivered = [s for s in shipments if s["delivered_at"] and s["delivered_at"].date() <= dt.date(2025, 3, 31)]
assert len(q1_delivered) >= 8, "Q1 teslimatı az"

inv_total: Counter[int] = Counter()
for inv in invoices:
    inv_total[inv["customer"]] += inv["total"]
top3_inv = sorted(inv_total.items(), key=lambda kv: -kv[1])[:3]
assert len({v for _c, v in top3_inv}) == 3, f"Fatura ilk 3'te eşitlik var: {top3_inv}"

cat_total: Counter[int] = Counter()
for x in order_items:
    cat_total[PRODUCT_BY_ID[x["product"]][2]] += x["unit"] * x["qty"]
top3_cat = sorted(cat_total.items(), key=lambda kv: -kv[1])[:3]
assert len({v for _c, v in top3_cat}) == 3, "Kategori ilk 3'te eşitlik var"

for o in orders:
    line_total = sum(x["unit"] * x["qty"] for x in order_items if x["order"] == o["id"])
    assert q2(line_total) == o["total"], f"Sipariş {o['id']} tutarı tutarsız"

# --------------------------------------------------------------------------------------
# SQL üretimi
# --------------------------------------------------------------------------------------


def rows_sql(table: str, columns: list[str], rows: list[str], chunk: int = 50) -> str:
    out = [f"-- {len(rows)} satır"]
    if not rows:
        return "\n".join(out) + "\n"
    for start in range(0, len(rows), chunk):
        piece = rows[start : start + chunk]
        out.append(f"INSERT INTO {table} ({', '.join(columns)}) VALUES")
        out.append(",\n".join(f"  ({row})" for row in piece) + ";")
        out.append("")
    return "\n".join(out)


parts: list[str] = []
parts.append(
    f"""-- 02_seed.sql — deterministik test verisi (e-ticaret/ERP)
--
-- ÜRETİLMİŞ DOSYA — ELLE DÜZENLEMEYİN.
--   Kaynak : infra/postgres/gen_seed.py
--   Tohum  : {SEED}
--   Kapsam : sipariş/ödeme/fatura/kargo 2025-01-01 .. 2025-09-30 (sabit tarihler, now() yok)
--   Tekrar : baştaki TRUNCATE sayesinde defalarca çalıştırılabilir.
--
-- Tasarım değişmezleri (üreteç bunlara göre üretir; yükleme sonrası DB'de doğrulandı):
--   orders.total_amount = SUM(order_items.quantity * order_items.unit_price)
--   payments.amount     = orders.total_amount
--   invoices.total_amount = orders.total_amount
--   Haziran 2025 adet sıralaması iptal siparişlerden bağımsız (q001)
--   Nisan 2025 iadeleri >= 4 platforma yayılır (q003)
--   Envanteri < 50 olan >= 8 ürün, hepsi purchases ile tedarikçiye bağlı (q004)
--   Fatura toplamlarında ilk 3 müşteri eşitliksiz (q005)
--   Q1 2025'te teslim edilmiş >= 8 kargo (q008)
--   Haziran 2025 ödemelerinde >= 3 yöntem (q009)
--   Başarısız ödemesi olan >= 5 müşteri (q012)
--
-- TCKN ve e-posta değerleri kurgusaldır; gerçek kişi verisi değildir.
--   national_id checksum taşımaz (yalnızca test amaçlı).
--
-- Kasıtlı boşluklar: q006 (tedarikçi sözleşmeleri), q016 (rakip satışları),
--   q017 (performans puanı) için şemada karşılık yok; bu sorular reddedilmeli.
--
-- Çalıştırma: 01_schema.sql sonrası. docker-entrypoint-initdb.d alfabetik sıralar.
"""
)

parts.append("SET TIME ZONE 'Europe/Istanbul';")
parts.append("")
parts.append("BEGIN;")
parts.append("")
parts.append("-- Tekrar çalıştırma için temiz başlangıç (initdb'de tablolar zaten boş).")
parts.append(
    "TRUNCATE TABLE audit_trail, returns, shipments, invoices, payments, order_items,\n"
    "               orders, purchases, inventory, products, employees, customers,\n"
    "               suppliers, categories\n"
    "  RESTART IDENTITY CASCADE;"
)
parts.append("")

parts.append("-- =====================================================================")
parts.append("-- Referans verisi (kategori, tedarikçi, müşteri, çalışan)")
parts.append("-- =====================================================================")
parts.append("")

parts.append(rows_sql("categories", ["id", "name", "description"], [f"{c[0]}, {lit(c[1])}, {lit(c[2])}" for c in CATEGORIES]))
parts.append(rows_sql("suppliers", ["id", "name", "contact_email"], [f"{s[0]}, {lit(s[1])}, {lit(s[2])}" for s in SUPPLIERS]))

customer_rows = []
for idx, (name, city) in enumerate(CUSTOMERS, start=1):
    email = f"{slug(name)}@example.com"
    prefix = 530 + (idx - 1) % 10  # 530-539: geçerli mobil önek aralığı
    phone = f"+90 {prefix} {100 + idx * 7 % 900:03d} {10 + idx * 13 % 90:02d} {10 + idx * 17 % 90:02d}"
    created = dt.datetime(2024, 1, 5, 10, 0) + dt.timedelta(days=idx * 11, hours=idx % 7)
    customer_rows.append(f"{idx}, {lit(name)}, {lit(email)}, {lit(phone)}, {lit(city)}, {ts(created)}")
parts.append(rows_sql("customers", ["id", "full_name", "email", "phone", "city", "created_at"], customer_rows))

manager_rows = [
    f"{e[0]}, {lit(e[1])}, {lit(e[2])}, {lit(e[3])}, '{e[4]}', "
    + ("NULL" if e[5] is None else str(e[5]))
    + f", {e[6]}, {lit(e[7])}"
    for e in EMPLOYEES_MANAGERS
]
staff_rows = [
    f"{e[0]}, {lit(e[1])}, {lit(e[2])}, {lit(e[3])}, '{e[4]}', {e[5]}, {e[6]}, {lit(e[7])}"
    for e in EMPLOYEES_STAFF
]
parts.append("-- Yöneticiler önce (self-FK), sonra ekip.")
parts.append(rows_sql("employees", ["id", "full_name", "department", "title", "hire_date", "manager_id", "salary", "national_id"], manager_rows + staff_rows))

parts.append("")
parts.append("-- =====================================================================")
parts.append("-- Ürünler")
parts.append("-- =====================================================================")
parts.append("")
product_rows = [
    f"{p[0]}, {lit(p[1])}, {p[2]}, {p[3]}, {'true' if p[4] else 'false'}" for p in PRODUCTS
]
parts.append(rows_sql("products", ["id", "name", "category_id", "unit_price", "is_active"], product_rows))

parts.append("")
parts.append("-- =====================================================================")
parts.append("-- Siparişler ve satırları")
parts.append("-- =====================================================================")
parts.append("")
order_rows = [
    f"{o['id']}, {o['customer']}, {lit(o['platform'])}, '{o['date']}', {lit(o['status'])}, {money(o['total'])}"
    for o in orders
]
parts.append(rows_sql("orders", ["id", "customer_id", "platform", "order_date", "status", "total_amount"], order_rows))

item_rows = [
    f"{x['id']}, {x['order']}, {x['product']}, {x['qty']}, {money(x['unit'])}" for x in order_items
]
parts.append(rows_sql("order_items", ["id", "order_id", "product_id", "quantity", "unit_price"], item_rows))

parts.append("")
parts.append("-- =====================================================================")
parts.append("-- Stok ve satın alma (q004: inventory < 50 + supplier join)")
parts.append("-- =====================================================================")
parts.append("")
inventory_rows = [
    f"{i['id']}, {i['product']}, {i['qty']}, {lit(i['warehouse'])}, {ts(i['counted_at'])}" for i in inventory
]
parts.append(rows_sql("inventory", ["id", "product_id", "quantity", "warehouse", "last_counted_at"], inventory_rows))

purchase_rows = [
    f"{p['id']}, {p['supplier']}, {p['product']}, {p['qty']}, {money(p['unit_cost'])}, '{p['purchased_at']}'"
    for p in purchases
]
parts.append(rows_sql("purchases", ["id", "supplier_id", "product_id", "quantity", "unit_cost", "purchased_at"], purchase_rows))

parts.append("")
parts.append("-- =====================================================================")
parts.append("-- Ödemeler (q009: Haziran yöntem dağılımı, q012: failed ödemeler)")
parts.append("-- =====================================================================")
parts.append("")
payment_rows = [
    f"{p['id']}, {p['order']}, {p['customer']}, {money(p['amount'])}, {lit(p['method'])}, {lit(p['status'])}, {ts(p['paid_at'])}"
    for p in payments
]
parts.append(rows_sql("payments", ["id", "order_id", "customer_id", "amount", "method", "status", "paid_at"], payment_rows))

parts.append("")
parts.append("-- =====================================================================")
parts.append("-- Faturalar (q005: müşteri bazında toplam)")
parts.append("-- =====================================================================")
parts.append("")
invoice_rows = [
    f"{i['id']}, {lit(i['number'])}, {i['order']}, {i['customer']}, {money(i['total'])}, '{i['issued']}', '{i['due']}', {lit(i['status'])}"
    for i in invoices
]
parts.append(rows_sql("invoices", ["id", "invoice_number", "order_id", "customer_id", "total_amount", "issued_at", "due_at", "status"], invoice_rows))

parts.append("")
parts.append("-- =====================================================================")
parts.append("-- Kargolar (q008: 2025 Q1 teslim edilenler)")
parts.append("-- =====================================================================")
parts.append("")
shipment_rows = []
for s in shipments:
    delivered = "NULL" if s["delivered_at"] is None else ts(s["delivered_at"])
    shipment_rows.append(
        f"{s['id']}, {s['order']}, {lit(s['carrier'])}, {ts(s['shipped_at'])}, {delivered}, {lit(s['status'])}"
    )
parts.append(rows_sql("shipments", ["id", "order_id", "carrier", "shipped_at", "delivered_at", "status"], shipment_rows))

parts.append("")
parts.append("-- =====================================================================")
parts.append("-- İadeler (q003: Nisan 2025 platform dağılımı)")
parts.append("-- =====================================================================")
parts.append("")
return_rows = [
    f"{r['id']}, {r['order']}, '{r['returned_at']}', {lit(r['reason'])}, {r['qty']}, {money(r['refund'])}"
    for r in returns
]
parts.append(rows_sql("returns", ["id", "order_id", "returned_at", "reason", "quantity", "refund_amount"], return_rows))

parts.append("")
parts.append("-- =====================================================================")
parts.append("-- Denetim kaydı — BİLİNÇLİ DECOY: hiçbir golden soruya hizmet etmez.")
parts.append("-- Retrieval bu tabloyu eliyor mu? (3. hafta testi)")
parts.append("-- =====================================================================")
parts.append("")
audit_out = [
    f"{a['id']}, {lit(a['actor'])}, {lit(a['action'])}, {lit(a['entity_table'])}, {a['entity_id']}, {lit(a['detail'])}, {ts(a['created_at'])}"
    for a in audit_rows
]
parts.append(rows_sql("audit_trail", ["id", "actor", "action", "entity_table", "entity_id", "detail", "created_at"], audit_out))

parts.append("-- =====================================================================")
parts.append("-- Sequence'ları açık id'lerden sonra hizala (sonraki INSERT çakışmasın)")
parts.append("-- =====================================================================")
for table in [
    "categories",
    "suppliers",
    "customers",
    "employees",
    "products",
    "orders",
    "order_items",
    "inventory",
    "purchases",
    "payments",
    "invoices",
    "shipments",
    "returns",
    "audit_trail",
]:
    parts.append(
        f"SELECT setval(pg_get_serial_sequence('{table}', 'id'), "
        f"(SELECT COALESCE(MAX(id), 1) FROM {table}), true);"
    )

counts = [
    ("categories", len(CATEGORIES)),
    ("suppliers", len(SUPPLIERS)),
    ("customers", len(CUSTOMERS)),
    ("employees", len(EMPLOYEES_MANAGERS) + len(EMPLOYEES_STAFF)),
    ("products", len(PRODUCTS)),
    ("orders", len(orders)),
    ("order_items", len(order_items)),
    ("inventory", len(inventory)),
    ("purchases", len(purchases)),
    ("payments", len(payments)),
    ("invoices", len(invoices)),
    ("shipments", len(shipments)),
    ("returns", len(returns)),
    ("audit_trail", len(audit_rows)),
]
parts.append("")
parts.append("COMMIT;")
parts.append("")
parts.append("-- Satır sayıları: " + ", ".join(f"{name}={n}" for name, n in counts))
parts.append("")

OUT_PATH.write_text("\n".join(parts), encoding="utf-8")
print(f"yazıldı: {OUT_PATH}")
for name, n in counts:
    print(f"  {name:<12} {n}")
