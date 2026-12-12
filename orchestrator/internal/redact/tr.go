package redact

import "regexp"

// TRProfile returns Turkish structural PII detectors (TCKN, TR IBAN, TR phone).
func TRProfile() []Detector {
	return []Detector{
		TRIBANDetector{},
		TCKNDetector{},
		TRPhoneDetector{},
	}
}

// TCKNDetector matches 11-digit Turkish national IDs verified with the official
// mod-10/11 checksum so random 11-digit order/invoice IDs are not falsely masked.
type TCKNDetector struct{}

func (TCKNDetector) Name() string { return "tr.tckn" }

func (TCKNDetector) Detect(text string) []Finding {
	var findings []Finding
	n := len(text)
	i := 0
	for i < n {
		if !isASCIIDigit(text[i]) {
			i++
			continue
		}
		start := i
		for i < n && isASCIIDigit(text[i]) {
			i++
		}
		end := i
		if end-start != 11 {
			continue
		}
		if start > 0 && isASCIIAlphaNum(text[start-1]) {
			continue
		}
		if end < n && isASCIIAlphaNum(text[end]) {
			continue
		}
		if validTCKN(text[start:end]) {
			findings = append(findings, Finding{
				Kind:        KindTCKN,
				Start:       start,
				End:         end,
				Placeholder: placeholderTCKN,
			})
		}
	}
	return findings
}

func validTCKN(s string) bool {
	if len(s) != 11 || s[0] == '0' {
		return false
	}
	var d [11]int
	for i := 0; i < 11; i++ {
		if !isASCIIDigit(s[i]) {
			return false
		}
		d[i] = int(s[i] - '0')
	}
	odd := d[0] + d[2] + d[4] + d[6] + d[8]
	even := d[1] + d[3] + d[5] + d[7]
	d10 := ((odd*7-even)%10 + 10) % 10
	if d[9] != d10 {
		return false
	}
	sum10 := 0
	for i := 0; i < 10; i++ {
		sum10 += d[i]
	}
	return d[10] == sum10%10
}

var trIBANRe = regexp.MustCompile(`(?i)TR\d{2}(?:[\s\-]?[0-9A-Za-z]){22}`)

// TRIBANDetector matches Turkish IBANs (26 alphanumeric chars, spaced or compact)
// verified with the ISO 13616 mod-97 checksum.
type TRIBANDetector struct{}

func (TRIBANDetector) Name() string { return "tr.iban" }

func (TRIBANDetector) Detect(text string) []Finding {
	locs := trIBANRe.FindAllStringIndex(text, -1)
	if len(locs) == 0 {
		return nil
	}
	findings := make([]Finding, 0, len(locs))
	for _, loc := range locs {
		start, end := loc[0], loc[1]
		if start > 0 && isASCIIAlphaNum(text[start-1]) {
			continue
		}
		if end < len(text) && isASCIIAlphaNum(text[end]) {
			continue
		}
		if validTRIBAN(text[start:end]) {
			findings = append(findings, Finding{
				Kind:        KindIBAN,
				Start:       start,
				End:         end,
				Placeholder: placeholderIBAN,
			})
		}
	}
	return findings
}

func validTRIBAN(raw string) bool {
	var clean [26]byte
	n := 0
	for i := 0; i < len(raw); i++ {
		b := raw[i]
		if b == ' ' || b == '-' || b == '\t' {
			continue
		}
		if b >= 'a' && b <= 'z' {
			b -= 'a' - 'A'
		}
		if !isASCIIAlphaNum(b) || n >= 26 {
			return false
		}
		clean[n] = b
		n++
	}
	if n != 26 || clean[0] != 'T' || clean[1] != 'R' || !isASCIIDigit(clean[2]) || !isASCIIDigit(clean[3]) {
		return false
	}
	// ISO 13616 mod-97: move first 4 chars to the end, expand A-Z -> 10-35.
	rem := 0
	for i := 0; i < 26; i++ {
		b := clean[(i+4)%26]
		if isASCIIDigit(b) {
			rem = (rem*10 + int(b-'0')) % 97
		} else {
			v := int(b-'A') + 10
			rem = (rem*100 + v) % 97
		}
	}
	return rem == 1
}

var trPhoneRe = regexp.MustCompile(
	`(?:\+90|0090)[\s\-]?\(?[2-5]\d{2}\)?[\s\-]?\d{3}[\s\-]?\d{2}[\s\-]?\d{2}` +
		`|0[\s\-]?\(?5\d{2}\)?[\s\-]?\d{3}[\s\-]?\d{2}[\s\-]?\d{2}` +
		`|0[\s\-]?\(?[2-4]\d{2}\)?[\s\-]+\d{3}[\s\-]?\d{2}[\s\-]?\d{2}`,
)

// TRPhoneDetector matches Turkish mobile (+90/05xx) and formatted landline numbers.
type TRPhoneDetector struct{}

func (TRPhoneDetector) Name() string { return "tr.phone" }

func (TRPhoneDetector) Detect(text string) []Finding {
	locs := trPhoneRe.FindAllStringIndex(text, -1)
	if len(locs) == 0 {
		return nil
	}
	findings := make([]Finding, 0, len(locs))
	for _, loc := range locs {
		start, end := loc[0], loc[1]
		if start > 0 && (isASCIIAlphaNum(text[start-1]) || text[start-1] == '+') {
			continue
		}
		if end < len(text) && isASCIIAlphaNum(text[end]) {
			continue
		}
		findings = append(findings, Finding{
			Kind:        KindPhone,
			Start:       start,
			End:         end,
			Placeholder: placeholderPhone,
		})
	}
	return findings
}
