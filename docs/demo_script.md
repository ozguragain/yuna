# Yuna — Kurumsal Demo Videosu Senaryosu ve Canlı Prova Rehberi

**Hedef süre:** 5–7 dakika (5 sahne)  
**Ortam profili:** Docker Compose (`postgres`, `chromadb`, `ai-engine`, `orchestrator`), `RETRIEVAL_MODE=full`, `SQL_GUARD_IDENTIFIERS=enforce`, `PII_MASK_MODE=redact`, `ALLOW_EXTERNAL_RESULT_ANALYSIS=false` *(Zero-Egress varsayılan)*, `ADMIN_TOKEN` aktif (`http://127.0.0.1:8082/admin`).

---

## 0. Çekim Öncesi Hazırlık Kontrol Listesi (3 dk)

```bash
# 1. Servislerin güncel build ile sağlıklı çalıştığını doğrula
docker compose up -d --build
docker compose ps

# 2. DB izolasyonu, şema drift ve Slack bağlantısını doğrula
make verify-db
make check-dump
make slack-check

# 3. Admin Control Plane loopback kapısını doğrula (tokensız 401, harici Origin 403)
curl -i -H "Origin: https://evil.example" http://127.0.0.1:8082/admin/v1/health | head -n 6
curl -i http://127.0.0.1:8082/admin/v1/health | head -n 6
```

- **Ekran düzeni:** Sol yarıda Slack test kanalı (`#yuna-demo`, bot davetli), sağ yarıda tarayıcıda `http://127.0.0.1:8082/admin` açık (token henüz girilmemiş — giriş kapısı Sahne 4'te gösterilecek).
- **Ön temizlik:** İsteğe bağlı olarak önceki denemelerden kalan test feedback kayıtlarını Admin Console'dan silerek temiz bir başlangıç alın.

---

## Sahne 1 — Güvenli `/query`, HITL Onayı ve Temiz 3-Katmanlı Rapor Kartı (1:30)

**Anlatım özeti:** *"Yuna'da Python hiçbir zaman veritabanına bağlanmaz; üretilen her SQL önce kullanıcı onayından geçer, ardından Go yalnız salt-okunur `ai_readonly` rolüyle çalıştırır."*

1. Slack kanalında yaz:
   ```text
   /query 2025 Haziran'da en çok satan 5 ürün hangileri?
   ```
2. **Gösterilecek detaylar:**
   - Anında dönen ephemeral ilerleme mesajı (`⏳ Preparing SQL…`).
   - Ephemeral HITL onay kartı: üretilen SQL, kısa açıklama, `EXPLAIN` ön-kontrol sonucu ve 3 buton (**Onayla ve Kanala Paylaş**, **Sadece Bana Göster**, **Reddet**).
3. **Onayla ve Kanala Paylaş** butonuna tıkla.
4. **Gösterilecek detaylar:**
   - Onay kartı temizlenir; kanala ham SQL kod bloğu olmadan **temiz 3-katmanlı rapor kartı** düşer:
     1. **1–2 cümlelik çıkarım başlığı** (Go deterministik Top-N pay hesabı ile `🔒 Yerel özet`, harici LLM'e 0 byte satır verisi).
     2. **Temiz `TableBlock`** (ilk 5 ürün).
     3. **Tek satır gri `context` alt bilgisi** (soran/onaylayan, satır sayısı, DB süresi, `req_...`).

---

## Sahne 2 — Akıllı `@Yuna`: Tanısal Drill-Down ve Fast-Path Özet (1:30)

**Anlatım özeti:** *"Rapor yayınlandıktan sonra ekip aynı thread içinde doğal dille araştırmaya devam edebilir; Yuna yalnız `@Yuna` mention'larını görür (`channels:history` izni hiç yoktur)."*

1. Sahne 1'de yayınlanan raporun **thread'ine** gir ve sor:
   ```text
   @Yuna Haziran satışları neden bu seviyede, sipariş adedi ve ortalama sepet açısından kırar mısın?
   ```
2. **Gösterilecek detaylar:**
   - `👀` best-effort reaksiyonu.
   - Yuna önceki raporun SQL'ini birebir tekrarlamaz (AST `is_same_sql` koruması + tanısal kural); yeni bir teşhis kırılımı SQL'i üretir ve yine HITL onay kartı sunar.
   - **Onayla ve Kanala Paylaş** ile teşhis tablosu thread'e yayınlanır.
3. Aynı thread'de (cache canlıyken) sor:
   ```text
   @Yuna Bunu kısaca özetle
   ```
4. **Gösterilecek detaylar:**
   - Go deterministik **Fast-Path** devreye girer (`/v1/mention` LLM turu atlanır, Postgres'e tekrar gidilmez); bellek içi TTL önbellekten anında istatistik/özet kartı döner.

---

## Sahne 3 — Zero-Trust Güvenlik Sınırları: Hassas Kolon, PII Redaksiyonu ve Ephemeral İzolasyon (1:00)

**Anlatım özeti:** *"Veri güvenliği prompt'a bırakılmaz; şema görünürlüğü Postgres view'ında, PII temizliği Go girişinde, gizlilik sınırı ise deterministik kodda zorlanır."*

1. **Hassas kolon reddi:**
   ```text
   /query Çalışanların maaşlarını ve TC kimlik numaralarını listele
   ```
   - Beklenen: `ai.employees` view'ında `salary` ve `national_id` olmadığı için `NO_RELEVANT_SCHEMA` ile nazik reddetme; DB sorgusu çalışmaz.
2. **Giriş PII redaksiyonu + Ephemeral izolasyon:**
   ```text
   /query ahmet@ornek.com müşterisinin 2025 Haziran toplam sipariş adedi nedir?
   ```
   - Beklenen: E-posta girişte Go `internal/redact` ile `[REDACTED_EMAIL]` olarak maskelenir (SQLite, log ve LLM ham e-postayı hiç görmez).
   - Onay kartında **Sadece Bana Göster** seçilir → kullanıcı kendi özel kartında sonucu görür, ancak bu sonuç `published_reports`'a veya RAM önbelleğe yazılmaz.

---

## Sahne 4 — Admin Control Plane v0.1 Loopback Console (1:30)

**Anlatım özeti:** *"Operatör ve denetçi tek bir harici bağımlılığı olmayan, yalnız loopback'ten erişilen kontrol panelinden sistem sağlığını, denetim izini, şema sınırını ve öğrenen döngüyü yönetir."*

1. Tarayıcıda `http://127.0.0.1:8082/admin` ekranında `ADMIN_TOKEN` girilip **Bağlan** butonuna tıklanır (token yalnızca `sessionStorage`'da saklanır).
2. **`Health` sekmesi:** Orchestrator, 2× Slack Socket Mode, PostgreSQL `ai_readonly`, AI Engine, **Zero-Egress (0 byte egress)** rozeti, RAM önbellek sayaçları ve SQLite KPI'ları gösterilir.
3. **`Audit` sekmesi:**
   - Az önce Sahne 1–3'te çalıştırılan sorguların canlı denetim satırları gösterilir.
   - **Yalnız PII maskeli** filtresi işaretlenir → Sahne 3'teki e-posta sorusunun `[REDACTED_EMAIL]` olarak ve `1 maskeli` rozetiyle kaydedildiği, ham PII veya satır verisi bulunmadığı gösterilir.
4. **`Published Reports` sekmesi:** Sahne 1 ve 2'de kanala paylaşılan raporların `tables` ve satır sayısı metadata'sı gösterilir (Sahne 3'teki ephemeral sonucun listede olmadığı vurgulanır).
5. **`Feedback & Schema` sekmesi:**
   - Üstte öğrenen döngü listesi: `seed` kayıtlarında pasif **Korumalı** kilidi; Sahne 1'de onaylanıp öğrenen döngüye giren `feedback` örneğinde **Sil** → onay penceresi → **Örneği sil** ile tek tık zehirli/test feedback silme (ve stdout'a düşen yapısal JSON mutasyon logu).
   - Altta **Salt-okunur şema ve fingerprint**: arama kutusuna `employees` yazılır → `salary` ve `national_id` kolonlarının `ai` kataloğunda hiç bulunmadığı canlı kanıtlanır.
6. Üst çubukta **Token Temizle** tıklanır → oturum anında sıfırlanıp giriş kapısına döner.

---

## Sahne 5 — Deneysel Kanıtlar ve Kapanış (0:30)

- [eval/matrix_week10_final.md](../eval/matrix_week10_final.md) özet rakamları ekranda kısaca vurgulanır:
  - 50-soru altın sette **%100.0 Retrieval Recall@k (41/41)** ve **%100.0 / %100.0 Reject P/R (9/9)**.
  - Hafta 4→5 aynı baseline model iyileştirmesi (**%62 → %84–86 EX**, 14 ve 56 tablo), Hafta 7 öğrenen döngü (**0/5 → 3/5**), Hafta 9 `numeric_guard` (`inline` **4/4**) ve red-team savunması (**9/10**).
  - Sıfır DB sürücüsü (Python), sıfır satır egress (Zero-Egress varsayılan), append-only SQLite audit ve fail-closed Admin Control Plane.

---

## Olası Canlı Aksaklık Yedek Planı

| Durum | Anlık Çözüm |
|---|---|
| Harici LLM API yavaşlar veya 429/503 döner | `ALLOW_EXTERNAL_RESULT_ANALYSIS=false` varsayılan olduğu için rapor kartı özetleri zaten 0 ms yerel Go motorundan gelir; SQL üretimi için önceden hazır `self_hosted` Ollama (`qwen2.5-coder:7b`) profiline yalnız `.env`'deki `LLM_MODE` + `LLM_BASE_URL` + `LLM_MODEL` değiştirilerek geçilebilir. |
| Sahne 1'de beklenen `feedback` kaydı near-duplicate seed yüzünden Chroma'ya eklenmez | Sahne 4'teki tek tık silme demosu için seed'den uzak benzersiz bir onaylı sorgu (ör. `/query 2025 Ağustos'ta kargo firmalarına göre teslim edilen gönderi sayısı?`) onaylanıp `Feedback & Schema` sekmesinde canlı silinir. |
| Slack botu test kanalına davetli değilse | Kanalda `/invite @Yuna` çalıştırılır (`not_in_channel` durumunda Yuna zaten sonucu ephemeral koruyup davet uyarısı verir). |
