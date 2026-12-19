package slack

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

const fastPathMaxRunes = 120

var (
	reFastPathYear      = regexp.MustCompile(`\b20\d{2}\b`)
	reFastPathRelPeriod = regexp.MustCompile(`(?i)\b(?:son|geçen|önceki|last|past|previous)\s+\d+\b`)
)

// fastPathPositivePatterns match unambiguous requests to summarize or interpret
// the already-cached result table in the current thread.
var fastPathPositivePatterns = []string{
	"özetle",
	"özet",
	"yorumla",
	"analiz et",
	"analiz",
	"ne görüyorsun",
	"öne çıkan",
	"bulgular",
	"trend nasıl",
	"değerlendir",
	"çıkarım",
	"summarize",
	"summary",
	"analyze",
	"analysis",
	"key takeaways",
	"takeaways",
	"insights",
	"interpret",
	"explain the result",
	"explain these results",
}

// fastPathNegativeTokens cancel the fast-path so the message falls back to
// POST /v1/mention (diagnostic drill-down, new SQL filter/period, or meta_chat).
var fastPathNegativeTokens = []string{
	// Diagnostic / causal ("why") questions must trigger a new diagnostic SQL breakdown.
	"neden",
	"niye",
	"sebep",
	"sebebi",
	"kaynaklan",
	"why",
	"reason",
	"cause",
	// New filter / breakdown / period / refresh signals.
	"sadece",
	"yalnızca",
	"hariç",
	"kırılım",
	"kır ",
	"göre",
	"yerine",
	"ekle",
	" çıkar ",
	"çıkart",
	"filtre",
	"getir",
	"listele",
	"kaç tane",
	"karşılaştır",
	"kıyasla",
	"tekrar çalıştır",
	"yeniden çalıştır",
	"yenile",
	"güncelle",
	"ocak",
	"şubat",
	"mart",
	"nisan",
	"mayıs",
	"haziran",
	"temmuz",
	"ağustos",
	"eylül",
	"ekim",
	"kasım",
	"aralık",
	"geçen ay",
	"önceki ay",
	"bu yıl",
	"geçen yıl",
	"only",
	"filter",
	"breakdown",
	"break down",
	"group by",
	"by city",
	"by category",
	"by product",
	"by region",
	"instead",
	"compare",
	"refresh",
	"re-run",
	"rerun",
	"add column",
	"january",
	"february",
	"march",
	"april",
	"may ",
	"june",
	"july",
	"august",
	"september",
	"october",
	"november",
	"december",
	"last month",
	"previous month",
	"this year",
	"last year",
	// Meta / SQL explanation signals.
	"sql",
	"sorgu",
	"tablo",
	"kolon",
	"sütun",
	"şema",
	"nasıl hesaplan",
	"hangi tablo",
	"query",
	"table",
	"column",
	"schema",
	// Compound / multi-clause signals.
	" ama ",
	" fakat ",
	" ancak ",
	" bir de ",
	" ayrıca ",
	" but ",
	" however ",
}

// isFastPathAnalysis returns true only when a thread mention with a live cached
// report is an unambiguous request to summarize/interpret the existing result,
// safely bypassing the extra /v1/mention LLM roundtrip.
func isFastPathAnalysis(message string) bool {
	trimmed := strings.TrimSpace(message)
	if trimmed == "" || utf8.RuneCountInString(trimmed) > fastPathMaxRunes {
		return false
	}

	// Pad with spaces so conjunction checks (" ama ", " but ") work cleanly.
	lower := " " + strings.ToLower(trimmed) + " "

	if reFastPathYear.MatchString(lower) || reFastPathRelPeriod.MatchString(lower) {
		return false
	}
	for _, neg := range fastPathNegativeTokens {
		if strings.Contains(lower, neg) {
			return false
		}
	}
	for _, pos := range fastPathPositivePatterns {
		if strings.Contains(lower, pos) {
			return true
		}
	}
	return false
}
