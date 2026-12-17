package redact

import (
	"slices"
	"testing"
)

func TestTRPhoneTieredBareGSM(t *testing.T) {
	positives := []struct {
		name     string
		in       string
		wantText string
	}{
		{
			name:     "bare compact GSM with telefon cue",
			in:       "telefon numarası 5051234545 olan müşterinin siparişlerini listele",
			wantText: "telefon numarası [REDACTED_PHONE] olan müşterinin siparişlerini listele",
		},
		{
			name:     "bare compact GSM with uppercase Turkish TELEFONU cue",
			in:       "TELEFONU 5051234545 olan kayıt",
			wantText: "TELEFONU [REDACTED_PHONE] olan kayıt",
		},
		{
			name:     "bare compact GSM with Turkish dotted İ in MOBİLE cue",
			in:       "MOBİLE: 5321234567 müşteri",
			wantText: "MOBİLE: [REDACTED_PHONE] müşteri",
		},
		{
			name:     "bare compact GSM with English MOBILE cue",
			in:       "MOBILE 5321234567 customer",
			wantText: "MOBILE [REDACTED_PHONE] customer",
		},
		{
			name:     "bare compact GSM with cep cue",
			in:       "cep 5321234567",
			wantText: "cep [REDACTED_PHONE]",
		},
		{
			name:     "bare compact GSM with tel cue after number",
			in:       "5421234567 tel bilgisi",
			wantText: "[REDACTED_PHONE] tel bilgisi",
		},
		{
			name:     "bare compact GSM with whatsapp cue",
			in:       "WhatsApp'tan yazan 5551234567",
			wantText: "WhatsApp'tan yazan [REDACTED_PHONE]",
		},
		{
			name:     "bare compact GSM with gsm cue",
			in:       "GSM: 5611234567",
			wantText: "GSM: [REDACTED_PHONE]",
		},
		{
			name:     "formatted bare 10-digit GSM spaced (unconditional)",
			in:       "müşteri 505 123 45 45 siparişleri",
			wantText: "müşteri [REDACTED_PHONE] siparişleri",
		},
		{
			name:     "formatted bare 10-digit GSM dashed (unconditional)",
			in:       "kayıt 532-123-45-67",
			wantText: "kayıt [REDACTED_PHONE]",
		},
		{
			name:     "formatted bare 10-digit GSM parenthesized (unconditional)",
			in:       "kayıt (532) 123-45-67",
			wantText: "kayıt [REDACTED_PHONE]",
		},
	}

	for _, tc := range positives {
		t.Run(tc.name, func(t *testing.T) {
			got := Text(tc.in)
			if got.Text != tc.wantText {
				t.Errorf("Text = %q, want %q", got.Text, tc.wantText)
			}
			if got.Count != 1 {
				t.Errorf("Count = %d, want 1", got.Count)
			}
			if !slices.Equal(got.Types, []Kind{KindPhone}) {
				t.Errorf("Types = %v, want [PHONE]", got.Types)
			}
			// Idempotency check.
			if again := Text(got.Text); again.Count != 0 || again.Text != got.Text {
				t.Errorf("not idempotent: %+v", again)
			}
		})
	}

	negatives := []struct {
		name string
		in   string
	}{
		{"bare numara must not trigger on invoice", "fatura numarası 5051234545"},
		{"order number without phone cue", "sipariş no 5321234567"},
		{"tax id VKN without phone cue", "vkn 5051234545"},
		{"otel must not false-trigger tel cue", "otel rezervasyonu 5051234545"},
		{"invalid non-BTK 599 prefix even with tel cue", "tel 5991234567"},
		{"11 digits starting with 5 must not match 10-digit rule", "tel 50512345451"},
		{"embedded in alphanumeric code", "tel ORD5051234545"},
	}

	for _, tc := range negatives {
		t.Run(tc.name, func(t *testing.T) {
			got := Text(tc.in)
			if got.Count != 0 || got.Text != tc.in {
				t.Errorf("false positive on %q -> %q (count=%d, types=%v)", tc.in, got.Text, got.Count, got.Types)
			}
		})
	}
}
