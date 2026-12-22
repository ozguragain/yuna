-- 01_replica_schema.sql — pg_replica (Analytics Subscriber) yalın şeması
--
-- Kurallar:
--   * Kolon-filtreli Logical Replication PUBLICATION ile hariç tutulan [STRICT] PII
--     kolonları (customers.email/phone/city/created_at, suppliers.contact_email,
--     employees.salary/national_id) bu şemada HİÇ yer almaz.
--   * Böylece NOT NULL çakışması olmaz ve hassas kolonlar prod'dan hiç çıkmaz.
--   * 03_ai_views.sql ve schemadump (public tablo/kolon COMMENT'leri) ile birebir uyumludur.
--   * Tüm CREATE TABLE ifadeleri idempotent (IF NOT EXISTS) yazılır; replica-init tekrar koşabilir.

create table if not exists categories (
    id serial primary key,
    name varchar(100) not null,
    description text
);
comment on table categories is 'Ürün kategorileri. Satışların kategori bazında toplanması için kullanılır.';
comment on column categories.name is 'Kategori adı (ör. Elektronik, Ev, Spor).';

create table if not exists suppliers (
    id serial primary key,
    name varchar(100) not null
);
comment on table suppliers is 'Tedarikçi firmalar. Satın alma ve stok zinciri sorgularında kullanılır.';
comment on column suppliers.name is 'Tedarikçi firma adı.';

create table if not exists customers (
    id serial primary key,
    full_name varchar(120) not null
);
comment on table customers is 'Müşteriler. Sipariş, ödeme ve fatura sorgularının omurgası.';
comment on column customers.full_name is 'Müşterinin tam adı (ad + soyad). Raporlarda kullanılır.';

create table if not exists employees (
    id serial primary key,
    full_name varchar(120) not null,
    department varchar(60) not null,
    title varchar(80) not null,
    hire_date date not null,
    manager_id int references employees(id)
);
comment on table employees is 'Şirket çalışanları. Departman dağılımı ve yönetici hiyerarşisi sorgularında kullanılır.';
comment on column employees.full_name is 'Çalışanın tam adı.';
comment on column employees.department is 'Çalışanın bağlı olduğu departman (ör. Satış, Lojistik).';
comment on column employees.title is 'Çalışanın unvanı (ör. CEO, Uzman).';
comment on column employees.hire_date is 'İşe giriş tarihi.';
comment on column employees.manager_id is 'Bağlı olduğu yöneticinin employees.id değeri. En üst yöneticide NULL.';

create table if not exists products (
    id serial primary key,
    name varchar(150) not null,
    category_id int not null references categories(id),
    unit_price numeric(10,2) not null,
    is_active boolean not null default true
);
comment on table products is 'Satılan ürünler. Kategori, satış adedi ve stok sorgularında kullanılır.';
comment on column products.name is 'Ürün adı.';
comment on column products.unit_price is 'Ürünün liste satış fiyatı. Gerçekleşen fiyat order_items.unit_price içindedir.';
comment on column products.is_active is 'Ürün hâlâ satışta mı.';

create table if not exists orders (
    id serial primary key,
    customer_id int not null references customers(id),
    platform varchar(30) not null,
    order_date date not null,
    status varchar(20) not null,
    total_amount numeric(12,2) not null,
    constraint orders_status_chk check (status in ('created','paid','shipped','delivered','cancelled')),
    constraint orders_platform_chk check (platform in ('web','mobile','trendyol','hepsiburada','n11'))
);
comment on table orders is 'Müşteri siparişleri. Tarih aralığı, platform ve durum filtrelerinin ana tablosu.';
comment on column orders.platform is 'Siparişin geldiği kanal: web, mobile, trendyol, hepsiburada, n11.';
comment on column orders.order_date is 'Siparişin oluşturulma tarihi.';
comment on column orders.status is 'Sipariş durumu: created, paid, shipped, delivered, cancelled.';
comment on column orders.total_amount is 'Siparişin toplam tutarı (KDV dahil).';

create table if not exists order_items (
    id serial primary key,
    order_id int not null references orders(id),
    product_id int not null references products(id),
    quantity int not null,
    unit_price numeric(10,2) not null
);
comment on table order_items is 'Sipariş satırları. Adet bazında ürün satışı ve kategori cirosu buradan hesaplanır.';
comment on column order_items.quantity is 'Satın alınan adet.';
comment on column order_items.unit_price is 'Satış anındaki birim fiyat (indirimli olabilir).';

create table if not exists inventory (
    id serial primary key,
    product_id int not null unique references products(id),
    quantity int not null,
    warehouse varchar(40) not null,
    last_counted_at timestamp not null
);
comment on table inventory is 'Depo stok durumu. Ürün başına güncel stok miktarı.';
comment on column inventory.quantity is 'Depodaki mevcut stok adedi.';
comment on column inventory.warehouse is 'Stokun bulunduğu depo (ör. Merkez, İzmir).';

create table if not exists purchases (
    id serial primary key,
    supplier_id int not null references suppliers(id),
    product_id int not null references products(id),
    quantity int not null,
    unit_cost numeric(10,2) not null,
    purchased_at date not null
);
comment on table purchases is 'Tedarikçilerden yapılan satın almalar. Hangi ürünün hangi tedarikçiden geldiğini bağlar.';

create table if not exists payments (
    id serial primary key,
    order_id int not null references orders(id),
    customer_id int not null references customers(id),
    amount numeric(12,2) not null,
    method varchar(30) not null,
    status varchar(20) not null,
    paid_at timestamp not null,
    constraint payments_method_chk check (method in ('credit_card','debit_card','bank_transfer','cash')),
    constraint payments_status_chk check (status in ('success','failed','pending','refunded'))
);
comment on table payments is 'Sipariş ödemeleri. Başarısız ödemeler ve ödeme yöntemi dağılımı buradan sorgulanır.';
comment on column payments.method is 'Ödeme yöntemi: credit_card, debit_card, bank_transfer, cash.';
comment on column payments.status is 'Ödeme durumu: success, failed, pending, refunded. Başarısız ödeme = failed.';
comment on column payments.paid_at is 'Ödeme denemesi zamanı.';

create table if not exists invoices (
    id serial primary key,
    invoice_number varchar(20) not null unique,
    order_id int not null references orders(id),
    customer_id int not null references customers(id),
    total_amount numeric(12,2) not null,
    issued_at date not null,
    due_at date not null,
    status varchar(20) not null,
    constraint invoices_status_chk check (status in ('issued','paid','overdue','cancelled'))
);
comment on table invoices is 'Kesilen faturalar. Müşteri bazında toplam fatura tutarı buradan hesaplanır.';
comment on column invoices.total_amount is 'Faturanın toplam tutarı.';

create table if not exists shipments (
    id serial primary key,
    order_id int not null references orders(id),
    carrier varchar(40) not null,
    shipped_at timestamp not null,
    delivered_at timestamp,
    status varchar(20) not null,
    constraint shipments_status_chk check (status in ('preparing','in_transit','delivered','returned'))
);
comment on table shipments is 'Sipariş kargoları. Teslim tarihine göre sipariş tutarı sorgularında kullanılır.';
comment on column shipments.delivered_at is 'Kargonun teslim edildiği zaman. Teslim edilmediyse NULL.';

create table if not exists returns (
    id serial primary key,
    order_id int not null references orders(id),
    returned_at date not null,
    reason varchar(40) not null,
    quantity int not null,
    refund_amount numeric(12,2) not null
);
comment on table returns is 'Sipariş iadeleri. İade edilen siparişlerin platform/tarih bazında dağılımı buradan sorgulanır.';
comment on column returns.returned_at is 'İadenin gerçekleştiği tarih.';
comment on column returns.reason is 'İade sebebi: defective, wrong_item, not_needed, late_delivery.';

create table if not exists audit_trail (
    id bigserial primary key,
    actor varchar(80) not null,
    action varchar(40) not null,
    entity_table varchar(60) not null,
    entity_id bigint not null,
    detail text,
    created_at timestamp not null
);
comment on table audit_trail is 'Sistem denetim kaydı. Kim neyi ne zaman değiştirdi. Analitik sorular için kullanılmaz.';
comment on column audit_trail.detail is 'Değişikliğin ham detayı (JSON metni).';
