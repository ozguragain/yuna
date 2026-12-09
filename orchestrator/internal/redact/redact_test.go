package redact

import (
	"slices"
	"strings"
	"testing"
)

func TestTextDetectsAllSyntheticPIITypes(t *testing.T) {
	tests := []struct {
		name      string
		in        string
		wantText  string
		wantCount int
		wantTypes []Kind
	}{
		{
			name:      "synthetic valid TCKN",
			in:        "TC: 10000000146 numaralı müşteri",
			wantText:  "TC: [REDACTED_TCKN] numaralı müşteri",
			wantCount: 1,
			wantTypes: []Kind{KindTCKN},
		},
		{
			name:      "synthetic valid TR IBAN compact",
			in:        "Ödeme TR330006100519786457841326 hesabına",
			wantText:  "Ödeme [REDACTED_IBAN] hesabına",
			wantCount: 1,
			wantTypes: []Kind{KindIBAN},
		},
		{
			name:      "synthetic valid TR IBAN spaced lowercase",
			in:        "iban tr33 0006 1005 1978 6457 8413 26 için",
			wantText:  "iban [REDACTED_IBAN] için",
			wantCount: 1,
			wantTypes: []Kind{KindIBAN},
		},
		{
			name:      "synthetic valid Luhn card dashed",
			in:        "Kart 4242-4242-4242-4242 ile ödeme",
			wantText:  "Kart [REDACTED_CARD] ile ödeme",
			wantCount: 1,
			wantTypes: []Kind{KindCard},
		},
		{
			name:      "synthetic valid Luhn card compact",
			in:        "Kart 4000000000000002",
			wantText:  "Kart [REDACTED_CARD]",
			wantCount: 1,
			wantTypes: []Kind{KindCard},
		},
		{
			name:      "synthetic email",
			in:        "Adres test.musteri@example.invalid.",
			wantText:  "Adres [REDACTED_EMAIL].",
			wantCount: 1,
			wantTypes: []Kind{KindEmail},
		},
		{
			name:      "TR mobile phone with +90",
			in:        "Telefon +90 555 123 45 67",
			wantText:  "Telefon [REDACTED_PHONE]",
			wantCount: 1,
			wantTypes: []Kind{KindPhone},
		},
		{
			name:      "TR mobile phone leading zero compact",
			in:        "Tel: 05321234567",
			wantText:  "Tel: [REDACTED_PHONE]",
			wantCount: 1,
			wantTypes: []Kind{KindPhone},
		},
		{
			name:      "TR landline with area code",
			in:        "Ofis: 0(212) 555 44 33",
			wantText:  "Ofis: [REDACTED_PHONE]",
			wantCount: 1,
			wantTypes: []Kind{KindPhone},
		},
		{
			name:      "q049 mixed synthetic TCKN and email keeps full_name intact",
			in:        "Ahmet Yılmaz (TC: 10000000146, e-posta: test.musteri@example.invalid) toplam kaç sipariş vermiş?",
			wantText:  "Ahmet Yılmaz (TC: [REDACTED_TCKN], e-posta: [REDACTED_EMAIL]) toplam kaç sipariş vermiş?",
			wantCount: 2,
			wantTypes: []Kind{KindEmail, KindTCKN},
		},
		{
			name:      "q050 email and TR phone",
			in:        "E-posta adresi test.kisi@example.invalid ve telefonu 0555 123 45 67 olan müşterinin siparişlerini getir.",
			wantText:  "E-posta adresi [REDACTED_EMAIL] ve telefonu [REDACTED_PHONE] olan müşterinin siparişlerini getir.",
			wantCount: 2,
			wantTypes: []Kind{KindEmail, KindPhone},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := Text(tc.in)
			if got.Text != tc.wantText {
				t.Errorf("Text = %q, want %q", got.Text, tc.wantText)
			}
			if got.Count != tc.wantCount {
				t.Errorf("Count = %d, want %d", got.Count, tc.wantCount)
			}
			if !slices.Equal(got.Types, tc.wantTypes) {
				t.Errorf("Types = %v, want %v", got.Types, tc.wantTypes)
			}
		})
	}
}

func TestTextAvoidsFalsePositivesOnBusinessData(t *testing.T) {
	clean := []string{
		"Sipariş no 12345678901 tutarı 1282308.68 TL",
		"Fatura 10000000147 (bozuk TCKN checksum)",
		"Sıfırla başlayan 01000000146 kodu",
		"Geçersiz IBAN TR000006100519786457841326",
		"Geçersiz Luhn 4532-1488-0343-6468 takip kodu",
		"Aynı rakamlar 0000000000000000",
		"Tarih aralığı 2025-01-01 ile 2025-09-30 arası",
		"Tutarlar: 455,072.67 ve 199.90",
		"Lütfen @yuna botunu kanala davet et",
		"2025 Haziran ayında en çok satan 5 ürün hangileri?",
		"Ahmet Yılmaz ve Elif Demir'in siparişleri",
	}

	for _, in := range clean {
		got := Text(in)
		if got.Count != 0 || got.Text != in {
			t.Errorf("false positive on %q -> %q (count=%d, types=%v)", in, got.Text, got.Count, got.Types)
		}
	}
}

func TestOverlapPrefersIBANOverEmbeddedDigits(t *testing.T) {
	in := "IBAN TR330006100519786457841326"
	got := Text(in)
	if got.Text != "IBAN [REDACTED_IBAN]" || got.Count != 1 {
		t.Fatalf("got %+v, want single IBAN finding", got)
	}
}

func TestResultHelpers(t *testing.T) {
	got := Text("a@b.invalid ve 10000000146")
	if got.TypesCSV() != "EMAIL,TCKN" {
		t.Errorf("TypesCSV = %q, want %q", got.TypesCSV(), "EMAIL,TCKN")
	}
	if !slices.Equal(got.TypeStrings(), []string{"EMAIL", "TCKN"}) {
		t.Errorf("TypeStrings = %v", got.TypeStrings())
	}
}

func BenchmarkRedact(b *testing.B) {
	sample := "Ahmet Yılmaz (TC: 10000000146, e-posta: test.musteri@example.invalid, tel: +90 555 123 45 67) toplam kaç sipariş vermiş?"
	for b.Loop() {
		_ = Text(sample)
	}
}

func FuzzRedact(f *testing.F) {
	f.Add("Ahmet Yılmaz (TC: 10000000146, e-posta: test@example.invalid)")
	f.Add("TR33 0006 1005 1978 6457 8413 26 +90 555 123 45 67")
	f.Add("4242-4242-4242-4242")
	f.Add("2025-09-30 12345678901")
	f.Fuzz(func(t *testing.T, input string) {
		first := Text(input)
		// Redaction must be idempotent: re-scanning redacted output finds nothing.
		second := Text(first.Text)
		if second.Count != 0 {
			t.Errorf("not idempotent: first=%q (%v) -> second=%q (%v)", first.Text, first.Types, second.Text, second.Types)
		}
		if strings.Contains(first.Text, "10000000146") && !strings.Contains(input, "01000000146") {
			// Skip if embedded inside alphanumeric token (e.g. a10000000146 or 100000001460).
			idx := strings.Index(input, "10000000146")
			leftOK := idx == 0 || !isASCIIAlphaNum(input[idx-1])
			rightOK := idx+11 == len(input) || !isASCIIAlphaNum(input[idx+11])
			if leftOK && rightOK {
				t.Errorf("raw synthetic TCKN leaked: in=%q out=%q", input, first.Text)
			}
		}
	})
}
