package slack

import (
	"strings"
	"testing"
)

func TestIsFastPathAnalysisPositive(t *testing.T) {
	positives := []string{
		"Bunu kısaca özetle",
		"Yorumlar mısın?",
		"Bunu analiz et",
		"Burada ne görüyorsun?",
		"Öne çıkanlar neler?",
		"Bulgular ne diyor?",
		"Trend nasıl görünüyor?",
		"Sonucu değerlendirir misin?",
		"Kısa çıkarım yap",
		"Summarize this please",
		"Key takeaways?",
		"Analyze this for me",
	}
	for _, msg := range positives {
		if !isFastPathAnalysis(msg) {
			t.Errorf("isFastPathAnalysis(%q) = false, want true", msg)
		}
	}
}

func TestIsFastPathAnalysisNegativeZeroFalsePositives(t *testing.T) {
	negatives := []string{
		// Diagnostic ("why") questions must NEVER hit fast-path -> must go to /v1/mention sql_query.
		"Bu ay neden düşük?",
		"Artışın sebebi ne?",
		"Niye düşüş var, özetle",
		"Why did revenue drop?",
		"What is the root cause of this spike?",
		// New filter / breakdown / period / refresh.
		"Bunu yorumla ama sadece İstanbul için",
		"Bunu Temmuz için özetle",
		"2025 yılına göre analiz et",
		"Son 30 gün için özetle",
		"Kategoriye göre kırılım getir",
		"Önceki ayla karşılaştır",
		"İptal olanlar hariç özetle",
		"Bu raporu tekrar çalıştır",
		"Raporu yenile",
		"Summarize this only for Electronics",
		"Summarize this for last month",
		"Analyze this by city",
		"Summarize January sales",
		// Meta / SQL questions.
		"Bu SQL nasıl hesaplandı?",
		"Hangi tabloları kullandın?",
		"Bu sorgu hangi kolonları çekti?",
		// Ambiguous / unrelated / too long.
		"",
		"Merhaba Yuna!",
		"Toplam kaç müşteri var?",
		"Bunu özetle " + strings.Repeat("detay ", 25),
	}
	for _, msg := range negatives {
		if isFastPathAnalysis(msg) {
			t.Errorf("isFastPathAnalysis(%q) = true, want false (negative guard must block)", msg)
		}
	}
}
