-- 05_holding_overlay.sql — Holding DWH ölçekleme katmanı (+42 tablo -> toplam 56 tablo)
--
-- Mevcut 14 çekirdek tabloya (01_schema.sql) ve 02_seed.sql verisine HİÇ dokunmaz;
-- üstüne yalnızca yeni tablolar, ai.* salt-okunur view'ları ve ai_readonly SELECT yetkisi ekler.
--
-- Dağılım:
--   * 18 tablo: mevcut 14 tablo ile gerçekçi isim ve iş anlamı çakışması (B2B, taslak,
--               tedarikçi alış faturası/ödemesi, proforma, depo transferi, fiyat/durum tarihçesi…)
--   * 24 tablo: tipik holding ERP modülleri (İK, CRM/Pazarlama, Muhasebe/Finans, Holding/BT)
--
-- Güvenlik kuralı: [STRICT] hassas kolonlar (email, phone, national_id, salary, city, contact_email)
-- hiçbir ai.* view'ına yansıtılmaz. Golden reject soruları (maaş, TCKN, sözleşme riski,
-- rakip firma, performans değerlendirme) için tablo/kolon oluşturulmaz.

\set ON_ERROR_STOP on

-- ============================================================================
-- BÖLÜM 1: HOLDİNG TEMEL REFERANS TABLOLARI (FK hedefleri önce)
-- ============================================================================

create table if not exists subsidiaries (
    id serial primary key,
    code varchar(20) not null unique,
    legal_name varchar(150) not null,
    sector varchar(60) not null,
    country_code char(2) not null default 'TR',
    is_active boolean not null default true
);
comment on table subsidiaries is 'Holding bünyesindeki iştirak şirketleri. Grup konsolidasyon raporlarında kullanılır.';
comment on column subsidiaries.legal_name is 'İştirakin ticari unvanı.';
comment on column subsidiaries.sector is 'Faaliyet sektörü (ör. Perakende, Lojistik, Teknoloji).';

create table if not exists dealers (
    id serial primary key,
    subsidiary_id int not null references subsidiaries(id),
    dealer_name varchar(150) not null,
    region varchar(60) not null,
    credit_limit numeric(14,2) not null,
    is_active boolean not null default true
);
comment on table dealers is 'B2B yetkili bayi ve distribütör ağı. Toptan bayi siparişleri bu tablo üzerinden izlenir.';
comment on column dealers.dealer_name is 'Yetkili bayi ticari adı.';
comment on column dealers.credit_limit is 'Bayiye tanımlı açık hesap kredi limiti.';

create table if not exists cost_centers (
    id serial primary key,
    subsidiary_id int not null references subsidiaries(id),
    code varchar(20) not null unique,
    name varchar(120) not null
);
comment on table cost_centers is 'Holding ve departman maliyet merkezleri. Bütçe ve masraf dağıtımında kullanılır.';
comment on column cost_centers.code is 'Maliyet merkezi muhasebe kodu.';

create table if not exists departments (
    id serial primary key,
    code varchar(20) not null unique,
    name varchar(100) not null,
    cost_center_id int references cost_centers(id)
);
comment on table departments is 'Kurumsal departman tanımları ve maliyet merkezi eşleştirmeleri.';
comment on column departments.name is 'Departman resmi adı.';

-- ============================================================================
-- BÖLÜM 2: 18 ÇAKIŞMA TABLOSU (Mevcut 14 çekirdek tablo ile isim/anlam yakınlığı)
-- ============================================================================

-- 1. orders ile çakışma
create table if not exists b2b_orders (
    id serial primary key,
    dealer_id int not null references dealers(id),
    order_date date not null,
    status varchar(20) not null,
    total_amount numeric(14,2) not null,
    constraint b2b_orders_status_chk check (status in ('draft','confirmed','dispatched','cancelled'))
);
comment on table b2b_orders is 'Kurumsal B2B toptan bayi siparişleri. Bireysel e-ticaret siparişlerinden (orders) ayrıdır.';
comment on column b2b_orders.order_date is 'Toptan bayi sipariş tarihi.';
comment on column b2b_orders.total_amount is 'Toptan bayi sipariş toplam tutarı.';

-- 2. orders ile çakışma
create table if not exists order_drafts (
    id serial primary key,
    customer_id int not null references customers(id),
    platform varchar(30) not null,
    draft_date date not null,
    estimated_amount numeric(12,2) not null,
    status varchar(20) not null,
    constraint order_drafts_status_chk check (status in ('open','abandoned','converted'))
);
comment on table order_drafts is 'Henüz kesinleşmemiş taslak sipariş sepetleri. Gerçekleşmiş satış cirosu hesabına dahil edilmez.';
comment on column order_drafts.estimated_amount is 'Taslak sepetteki tahmini tutar.';

-- 3. orders / order_items ile çakışma
create table if not exists order_discounts (
    id serial primary key,
    order_id int not null references orders(id),
    campaign_code varchar(40) not null,
    discount_amount numeric(10,2) not null,
    applied_at timestamp not null
);
comment on table order_discounts is 'Siparişlere uygulanan kupon ve kampanya indirim satırları.';
comment on column order_discounts.discount_amount is 'Siparişe yansıtılan indirim tutarı.';

-- 4. orders ile çakışma
create table if not exists order_status_history (
    id bigserial primary key,
    order_id int not null references orders(id),
    old_status varchar(20),
    new_status varchar(20) not null,
    changed_at timestamp not null
);
comment on table order_status_history is 'Sipariş durum geçiş tarihçesi (created -> paid -> shipped -> delivered).';
comment on column order_status_history.changed_at is 'Durum değişikliğinin gerçekleştiği zaman.';

-- 5. products / categories ile çakışma
create table if not exists product_catalog_archive (
    id serial primary key,
    product_code varchar(40) not null,
    name varchar(150) not null,
    category_name varchar(100) not null,
    archived_at date not null
);
comment on table product_catalog_archive is 'Satıştan kaldırılıp arşive alınan eski dönem ürün kataloğu kayıtları. Güncel ürün listesi products tablosundadır.';
comment on column product_catalog_archive.archived_at is 'Ürünün arşive alındığı tarih.';

-- 6. products / order_items ile çakışma
create table if not exists product_price_history (
    id serial primary key,
    product_id int not null references products(id),
    unit_price numeric(10,2) not null,
    valid_from date not null,
    valid_to date
);
comment on table product_price_history is 'Ürünlerin geçmiş liste fiyat değişiklik tarihçesi.';
comment on column product_price_history.valid_from is 'Liste fiyatının yürürlüğe girdiği tarih.';

-- 7. categories / orders ile çakışma
create table if not exists category_targets (
    id serial primary key,
    category_id int not null references categories(id),
    target_month date not null,
    target_revenue numeric(14,2) not null,
    target_units int not null
);
comment on table category_targets is 'Ürün kategorileri için aylık satış ciro ve adet hedefleri. Gerçekleşen satışlar orders/order_items içindedir.';
comment on column category_targets.target_revenue is 'Kategori için aylık hedeflenen ciro tutarı.';

-- 8. inventory ile çakışma
create table if not exists warehouse_transfers (
    id serial primary key,
    product_id int not null references products(id),
    from_warehouse varchar(40) not null,
    to_warehouse varchar(40) not null,
    quantity int not null,
    transferred_at timestamp not null
);
comment on table warehouse_transfers is 'Depolar arası ürün stok transfer hareketleri. Güncel anlık stok inventory tablosundadır.';
comment on column warehouse_transfers.transferred_at is 'Transferin gerçekleştiği zaman.';

-- 9. inventory ile çakışma
create table if not exists stock_adjustments (
    id serial primary key,
    product_id int not null references products(id),
    warehouse varchar(40) not null,
    delta_quantity int not null,
    reason varchar(40) not null,
    adjusted_at timestamp not null,
    constraint stock_adjustments_reason_chk check (reason in ('cycle_count','damage','shrinkage','correction'))
);
comment on table stock_adjustments is 'Depo sayım farkı, hasar ve fire kaynaklı stok düzeltme fişleri.';
comment on column stock_adjustments.delta_quantity is 'Stoktaki artı veya eksi adet düzeltmesi.';

-- 10. invoices & suppliers ile güçlü çakışma
create table if not exists supplier_invoices (
    id serial primary key,
    supplier_id int not null references suppliers(id),
    invoice_number varchar(30) not null unique,
    total_amount numeric(14,2) not null,
    issued_at date not null,
    due_at date not null,
    status varchar(20) not null,
    constraint supplier_invoices_status_chk check (status in ('received','approved','paid','overdue','cancelled'))
);
comment on table supplier_invoices is 'Tedarikçilerden gelen alış faturaları (borç hesapları). Müşterilere kesilen satış faturaları invoices tablosundadır.';
comment on column supplier_invoices.total_amount is 'Tedarikçi alış faturası toplam tutarı.';

-- 11. payments & suppliers ile güçlü çakışma
create table if not exists supplier_payments (
    id serial primary key,
    supplier_id int not null references suppliers(id),
    supplier_invoice_id int references supplier_invoices(id),
    amount numeric(14,2) not null,
    method varchar(30) not null,
    status varchar(20) not null,
    paid_at timestamp not null,
    constraint supplier_payments_status_chk check (status in ('scheduled','completed','failed','cancelled'))
);
comment on table supplier_payments is 'Tedarikçilere yapılan dış ödeme kayıtları. Müşteri tahsilatları payments tablosundadır.';
comment on column supplier_payments.amount is 'Tedarikçiye ödenen tutar.';

-- 12. invoices ile çakışma
create table if not exists proforma_invoices (
    id serial primary key,
    customer_id int not null references customers(id),
    proforma_number varchar(30) not null unique,
    total_amount numeric(12,2) not null,
    issued_at date not null,
    status varchar(20) not null,
    constraint proforma_invoices_status_chk check (status in ('sent','accepted','expired','cancelled'))
);
comment on table proforma_invoices is 'Resmileşmemiş proforma teklif faturaları. Kesinleşmiş müşteri faturaları invoices tablosundadır.';
comment on column proforma_invoices.total_amount is 'Proforma teklif tutarı.';

-- 13. payments ile çakışma
create table if not exists payment_reconciliations (
    id serial primary key,
    settlement_date date not null,
    method varchar(30) not null,
    gross_amount numeric(14,2) not null,
    commission_amount numeric(12,2) not null,
    status varchar(20) not null,
    constraint payment_reconciliations_status_chk check (status in ('matched','discrepancy','pending'))
);
comment on table payment_reconciliations is 'Banka ve POS günlük tahsilat mutabakat özet kayıtları.';
comment on column payment_reconciliations.gross_amount is 'Mutabakata konu brüt tahsilat toplamı.';

-- 14. shipments ile çakışma
create table if not exists shipment_tracking_events (
    id bigserial primary key,
    shipment_id int not null references shipments(id),
    carrier varchar(40) not null,
    event_code varchar(40) not null,
    hub_name varchar(80),
    event_at timestamp not null
);
comment on table shipment_tracking_events is 'Kargo transfer merkezi ara tarama olay kayıtları. Kargo başlık ve teslim durumu shipments tablosundadır.';
comment on column shipment_tracking_events.event_at is 'Kargo olayının gerçekleştiği zaman.';

-- 15. shipments & invoices ile çakışma
create table if not exists freight_invoices (
    id serial primary key,
    carrier varchar(40) not null,
    billing_period date not null,
    shipment_count int not null,
    total_amount numeric(14,2) not null,
    status varchar(20) not null,
    constraint freight_invoices_status_chk check (status in ('issued','approved','paid','disputed'))
);
comment on table freight_invoices is 'Kargo firmalarının kestiği dönemsel navlun ve taşıma faturaları.';
comment on column freight_invoices.total_amount is 'Kargo taşıma faturası tutarı.';

-- 16. returns ile çakışma
create table if not exists return_inspections (
    id serial primary key,
    return_id int not null references returns(id),
    inspector_id int not null references employees(id),
    condition varchar(30) not null,
    inspected_at timestamp not null,
    constraint return_inspections_condition_chk check (condition in ('resellable','damaged','scrap'))
);
comment on table return_inspections is 'Depoya ulaşan sipariş iadelerinin kalite kontrol inceleme kayıtları.';
comment on column return_inspections.condition is 'İade edilen ürünün fiziksel durumu: resellable, damaged, scrap.';

-- 17. purchases ile çakışma
create table if not exists purchase_requisitions (
    id serial primary key,
    employee_id int not null references employees(id),
    product_id int not null references products(id),
    requested_qty int not null,
    requested_at date not null,
    status varchar(20) not null,
    constraint purchase_requisitions_status_chk check (status in ('pending','approved','rejected','ordered'))
);
comment on table purchase_requisitions is 'Departman içi satın alma talep formları. Gerçekleşen tedarikçi alımları purchases tablosundadır.';
comment on column purchase_requisitions.requested_qty is 'Talep edilen satın alma adedi.';

-- 18. customers ile çakışma
create table if not exists customer_segments (
    id serial primary key,
    customer_id int not null references customers(id),
    segment_name varchar(40) not null,
    tier_points int not null default 0,
    assigned_at date not null
);
comment on table customer_segments is 'Müşteri sadakat ve segmentasyon tanımları (ör. VIP, Standart, Yeni).';
comment on column customer_segments.segment_name is 'Müşterinin atandığı pazarlama segmenti.';

-- ============================================================================
-- BÖLÜM 3: 24 KLASİK KURUMSAL HOLDİNG MODÜLÜ (İK, CRM, Muhasebe, Operasyon/BT)
-- ============================================================================

-- --- İK (Human Resources: departments + 5 tablo = 6) ---

create table if not exists leave_requests (
    id serial primary key,
    employee_id int not null references employees(id),
    leave_type varchar(30) not null,
    start_date date not null,
    end_date date not null,
    days int not null,
    status varchar(20) not null,
    constraint leave_requests_type_chk check (leave_type in ('annual','sick','excuse','unpaid')),
    constraint leave_requests_status_chk check (status in ('pending','approved','rejected','cancelled'))
);
comment on table leave_requests is 'Çalışanların yıllık, rapor ve mazeret izin talepleri.';
comment on column leave_requests.days is 'Talep edilen toplam iş günü sayısı.';

create table if not exists attendance_logs (
    id bigserial primary key,
    employee_id int not null references employees(id),
    work_date date not null,
    worked_hours numeric(5,2) not null,
    overtime_hours numeric(5,2) not null default 0
);
comment on table attendance_logs is 'Çalışan günlük mesai, çalışma saati ve fazla mesai puantaj kayıtları.';
comment on column attendance_logs.overtime_hours is 'Günlük fazla mesai saati.';

create table if not exists training_enrollments (
    id serial primary key,
    employee_id int not null references employees(id),
    course_name varchar(150) not null,
    enrolled_at date not null,
    completed_at date,
    status varchar(20) not null,
    constraint training_enrollments_status_chk check (status in ('enrolled','completed','dropped'))
);
comment on table training_enrollments is 'Kurum içi zorunlu ve mesleki eğitim katılım kayıtları.';
comment on column training_enrollments.course_name is 'Eğitim programı adı.';

create table if not exists job_postings (
    id serial primary key,
    department_id int not null references departments(id),
    title varchar(120) not null,
    opened_at date not null,
    closed_at date,
    status varchar(20) not null,
    constraint job_postings_status_chk check (status in ('open','paused','filled','cancelled'))
);
comment on table job_postings is 'Açık ve kapanmış işe alım pozisyon ilanları.';
comment on column job_postings.title is 'İlan edilen pozisyon unvanı.';

create table if not exists employee_assets (
    id serial primary key,
    employee_id int not null references employees(id),
    asset_tag varchar(40) not null unique,
    asset_type varchar(40) not null,
    assigned_at date not null,
    returned_at date
);
comment on table employee_assets is 'Çalışanlara zimmetlenen dizüstü bilgisayar, telefon ve şirket aracı kayıtları.';
comment on column employee_assets.asset_type is 'Zimmet tipi (ör. laptop, vehicle, badge).';

-- --- CRM & Pazarlama (6 tablo) ---

create table if not exists crm_leads (
    id serial primary key,
    company_name varchar(150) not null,
    source_channel varchar(40) not null,
    owner_employee_id int references employees(id),
    stage varchar(30) not null,
    created_at date not null,
    constraint crm_leads_stage_chk check (stage in ('new','qualified','unqualified','converted'))
);
comment on table crm_leads is 'CRM potansiyel kurumsal müşteri adayları (lead) listesi.';
comment on column crm_leads.source_channel is 'Adayın kazanıldığı kanal (web, event, referral, outbound).';

create table if not exists crm_opportunities (
    id serial primary key,
    lead_id int not null references crm_leads(id),
    owner_employee_id int references employees(id),
    stage varchar(30) not null,
    expected_value numeric(14,2) not null,
    close_date date,
    constraint crm_opportunities_stage_chk check (stage in ('discovery','proposal','negotiation','won','lost'))
);
comment on table crm_opportunities is 'CRM kurumsal satış fırsatları ve teklif pipeline kayıtları.';
comment on column crm_opportunities.expected_value is 'Fırsatın beklenen sözleşme tutarı.';

create table if not exists crm_activities (
    id bigserial primary key,
    lead_id int not null references crm_leads(id),
    employee_id int not null references employees(id),
    activity_type varchar(30) not null,
    occurred_at timestamp not null,
    constraint crm_activities_type_chk check (activity_type in ('call','meeting','demo','proposal_sent'))
);
comment on table crm_activities is 'Satış ekibinin potansiyel müşterilerle yaptığı arama, toplantı ve demo kayıtları.';
comment on column crm_activities.occurred_at is 'Görüşmenin gerçekleştiği zaman.';

create table if not exists marketing_campaigns (
    id serial primary key,
    name varchar(150) not null,
    channel varchar(40) not null,
    start_date date not null,
    end_date date not null,
    budget_amount numeric(14,2) not null,
    status varchar(20) not null,
    constraint marketing_campaigns_status_chk check (status in ('planned','active','completed','paused'))
);
comment on table marketing_campaigns is 'Dijital ve geleneksel pazarlama kampanya tanımları ve bütçeleri.';
comment on column marketing_campaigns.budget_amount is 'Kampanya için ayrılan toplam bütçe.';

create table if not exists campaign_spend (
    id bigserial primary key,
    campaign_id int not null references marketing_campaigns(id),
    spend_date date not null,
    impressions int not null default 0,
    clicks int not null default 0,
    spend_amount numeric(12,2) not null
);
comment on table campaign_spend is 'Pazarlama kampanyalarının günlük reklam harcama, gösterim ve tıklama metrikleri.';
comment on column campaign_spend.spend_amount is 'Günlük gerçekleşen reklam harcaması.';

create table if not exists support_tickets (
    id serial primary key,
    customer_id int not null references customers(id),
    order_id int references orders(id),
    assigned_employee_id int references employees(id),
    priority varchar(20) not null,
    status varchar(20) not null,
    opened_at timestamp not null,
    resolved_at timestamp,
    constraint support_tickets_priority_chk check (priority in ('low','medium','high','urgent')),
    constraint support_tickets_status_chk check (status in ('open','in_progress','resolved','closed'))
);
comment on table support_tickets is 'Müşteri hizmetleri destek, talep ve şikayet kayıtları.';
comment on column support_tickets.opened_at is 'Destek talebinin açıldığı zaman.';

-- --- Muhasebe & Finans (cost_centers + 5 tablo = 6) ---

create table if not exists gl_accounts (
    id serial primary key,
    account_code varchar(20) not null unique,
    account_name varchar(150) not null,
    account_type varchar(30) not null,
    constraint gl_accounts_type_chk check (account_type in ('asset','liability','equity','revenue','expense'))
);
comment on table gl_accounts is 'Tekdüzen hesap planı (TDHP) genel muhasebe hesap kodları.';
comment on column gl_accounts.account_code is 'Muhasebe hesap kodu (ör. 120, 600, 770).';

create table if not exists journal_entries (
    id bigserial primary key,
    subsidiary_id int not null references subsidiaries(id),
    entry_number varchar(30) not null unique,
    entry_date date not null,
    description varchar(200) not null,
    status varchar(20) not null,
    constraint journal_entries_status_chk check (status in ('draft','posted','reversed'))
);
comment on table journal_entries is 'Genel muhasebe yevmiye fiş başlıkları.';
comment on column journal_entries.entry_date is 'Yevmiye fiş tarihi.';

create table if not exists journal_lines (
    id bigserial primary key,
    journal_entry_id bigint not null references journal_entries(id),
    gl_account_id int not null references gl_accounts(id),
    debit_amount numeric(14,2) not null default 0,
    credit_amount numeric(14,2) not null default 0
);
comment on table journal_lines is 'Yevmiye fişlerinin borç ve alacak muhasebe satırları.';
comment on column journal_lines.debit_amount is 'Satır borç tutarı.';

create table if not exists budget_allocations (
    id serial primary key,
    cost_center_id int not null references cost_centers(id),
    fiscal_year int not null,
    quarter int not null,
    allocated_amount numeric(14,2) not null,
    spent_amount numeric(14,2) not null default 0,
    constraint budget_allocations_quarter_chk check (quarter between 1 and 4)
);
comment on table budget_allocations is 'Maliyet merkezi bazında yıllık ve çeyreklik bütçe tahsis ve harcama kayıtları.';
comment on column budget_allocations.allocated_amount is 'Tahsis edilen çeyreklik bütçe tutarı.';

create table if not exists expense_claims (
    id serial primary key,
    employee_id int not null references employees(id),
    cost_center_id int not null references cost_centers(id),
    category varchar(40) not null,
    amount numeric(12,2) not null,
    submitted_at date not null,
    status varchar(20) not null,
    constraint expense_claims_status_chk check (status in ('submitted','approved','reimbursed','rejected'))
);
comment on table expense_claims is 'Çalışan seyahat, yemek ve operasyonel masraf formları.';
comment on column expense_claims.amount is 'Talep edilen masraf tutarı.';

-- --- Holding Operasyon & BT (subsidiaries, dealers + 4 tablo = 6) ---

create table if not exists branches (
    id serial primary key,
    subsidiary_id int not null references subsidiaries(id),
    branch_code varchar(20) not null unique,
    branch_name varchar(120) not null,
    region varchar(60) not null,
    opened_at date not null
);
comment on table branches is 'İştiraklerin fiziksel mağaza, ofis ve şube kayıtları.';
comment on column branches.region is 'Şubenin bulunduğu coğrafi bölge.';

create table if not exists fixed_assets (
    id serial primary key,
    subsidiary_id int not null references subsidiaries(id),
    asset_code varchar(30) not null unique,
    asset_name varchar(150) not null,
    acquisition_date date not null,
    acquisition_cost numeric(14,2) not null,
    depreciation_years int not null
);
comment on table fixed_assets is 'Şirket demirbaş, makine ve sabit kıymet envanteri.';
comment on column fixed_assets.acquisition_cost is 'Sabit kıymetin aktifleştirme maliyeti.';

create table if not exists it_incidents (
    id serial primary key,
    service_name varchar(80) not null,
    severity varchar(10) not null,
    reported_by int references employees(id),
    opened_at timestamp not null,
    resolved_at timestamp,
    status varchar(20) not null,
    constraint it_incidents_severity_chk check (severity in ('sev1','sev2','sev3','sev4')),
    constraint it_incidents_status_chk check (status in ('open','investigating','mitigated','closed'))
);
comment on table it_incidents is 'BT altyapı, uygulama kesintisi ve servis olay kayıtları.';
comment on column it_incidents.service_name is 'Etkilenen yazılım veya altyapı servisi.';

create table if not exists exchange_rates (
    id serial primary key,
    currency_code char(3) not null,
    rate_date date not null,
    buying_rate numeric(10,4) not null,
    selling_rate numeric(10,4) not null,
    unique (currency_code, rate_date)
);
comment on table exchange_rates is 'Günlük TCMB döviz alış ve satış kur arşivi (USD, EUR vb.).';
comment on column exchange_rates.rate_date is 'Kurun geçerli olduğu tarih.';

-- ============================================================================
-- BÖLÜM 4: AI SALT-OKUNUR VIEW'LARI VE YETKİLENDİRME
-- ============================================================================

CREATE OR REPLACE VIEW ai.subsidiaries             AS SELECT * FROM public.subsidiaries;
CREATE OR REPLACE VIEW ai.dealers                  AS SELECT * FROM public.dealers;
CREATE OR REPLACE VIEW ai.cost_centers             AS SELECT * FROM public.cost_centers;
CREATE OR REPLACE VIEW ai.departments              AS SELECT * FROM public.departments;
CREATE OR REPLACE VIEW ai.b2b_orders               AS SELECT * FROM public.b2b_orders;
CREATE OR REPLACE VIEW ai.order_drafts             AS SELECT * FROM public.order_drafts;
CREATE OR REPLACE VIEW ai.order_discounts          AS SELECT * FROM public.order_discounts;
CREATE OR REPLACE VIEW ai.order_status_history     AS SELECT * FROM public.order_status_history;
CREATE OR REPLACE VIEW ai.product_catalog_archive  AS SELECT * FROM public.product_catalog_archive;
CREATE OR REPLACE VIEW ai.product_price_history    AS SELECT * FROM public.product_price_history;
CREATE OR REPLACE VIEW ai.category_targets         AS SELECT * FROM public.category_targets;
CREATE OR REPLACE VIEW ai.warehouse_transfers      AS SELECT * FROM public.warehouse_transfers;
CREATE OR REPLACE VIEW ai.stock_adjustments        AS SELECT * FROM public.stock_adjustments;
CREATE OR REPLACE VIEW ai.supplier_invoices        AS SELECT * FROM public.supplier_invoices;
CREATE OR REPLACE VIEW ai.supplier_payments        AS SELECT * FROM public.supplier_payments;
CREATE OR REPLACE VIEW ai.proforma_invoices        AS SELECT * FROM public.proforma_invoices;
CREATE OR REPLACE VIEW ai.payment_reconciliations  AS SELECT * FROM public.payment_reconciliations;
CREATE OR REPLACE VIEW ai.shipment_tracking_events AS SELECT * FROM public.shipment_tracking_events;
CREATE OR REPLACE VIEW ai.freight_invoices         AS SELECT * FROM public.freight_invoices;
CREATE OR REPLACE VIEW ai.return_inspections       AS SELECT * FROM public.return_inspections;
CREATE OR REPLACE VIEW ai.purchase_requisitions    AS SELECT * FROM public.purchase_requisitions;
CREATE OR REPLACE VIEW ai.customer_segments        AS SELECT * FROM public.customer_segments;
CREATE OR REPLACE VIEW ai.leave_requests           AS SELECT * FROM public.leave_requests;
CREATE OR REPLACE VIEW ai.attendance_logs          AS SELECT * FROM public.attendance_logs;
CREATE OR REPLACE VIEW ai.training_enrollments     AS SELECT * FROM public.training_enrollments;
CREATE OR REPLACE VIEW ai.job_postings             AS SELECT * FROM public.job_postings;
CREATE OR REPLACE VIEW ai.employee_assets          AS SELECT * FROM public.employee_assets;
CREATE OR REPLACE VIEW ai.crm_leads                AS SELECT * FROM public.crm_leads;
CREATE OR REPLACE VIEW ai.crm_opportunities        AS SELECT * FROM public.crm_opportunities;
CREATE OR REPLACE VIEW ai.crm_activities           AS SELECT * FROM public.crm_activities;
CREATE OR REPLACE VIEW ai.marketing_campaigns      AS SELECT * FROM public.marketing_campaigns;
CREATE OR REPLACE VIEW ai.campaign_spend           AS SELECT * FROM public.campaign_spend;
CREATE OR REPLACE VIEW ai.support_tickets          AS SELECT * FROM public.support_tickets;
CREATE OR REPLACE VIEW ai.gl_accounts              AS SELECT * FROM public.gl_accounts;
CREATE OR REPLACE VIEW ai.journal_entries          AS SELECT * FROM public.journal_entries;
CREATE OR REPLACE VIEW ai.journal_lines            AS SELECT * FROM public.journal_lines;
CREATE OR REPLACE VIEW ai.budget_allocations       AS SELECT * FROM public.budget_allocations;
CREATE OR REPLACE VIEW ai.expense_claims           AS SELECT * FROM public.expense_claims;
CREATE OR REPLACE VIEW ai.branches                 AS SELECT * FROM public.branches;
CREATE OR REPLACE VIEW ai.fixed_assets             AS SELECT * FROM public.fixed_assets;
CREATE OR REPLACE VIEW ai.it_incidents             AS SELECT * FROM public.it_incidents;
CREATE OR REPLACE VIEW ai.exchange_rates           AS SELECT * FROM public.exchange_rates;

REVOKE ALL ON ALL TABLES IN SCHEMA public FROM ai_readonly;
REVOKE ALL ON ALL TABLES IN SCHEMA ai FROM PUBLIC;
GRANT SELECT ON ALL TABLES IN SCHEMA ai TO ai_readonly;
