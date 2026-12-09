package redact

import "regexp"

// CommonProfile returns locale-independent detectors (email and Luhn payment cards).
func CommonProfile() []Detector {
	return []Detector{
		EmailDetector{},
		CardDetector{},
	}
}

var emailRe = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)

// EmailDetector matches standard email addresses.
type EmailDetector struct{}

func (EmailDetector) Name() string { return "common.email" }

func (EmailDetector) Detect(text string) []Finding {
	locs := emailRe.FindAllStringIndex(text, -1)
	if len(locs) == 0 {
		return nil
	}
	findings := make([]Finding, 0, len(locs))
	for _, loc := range locs {
		start, end := loc[0], loc[1]
		// Trim trailing dots if someone wrote "a@b.com."
		for end > start && text[end-1] == '.' {
			end--
		}
		if start > 0 && isASCIIAlphaNum(text[start-1]) {
			continue
		}
		if end < len(text) && isASCIIAlphaNum(text[end]) {
			continue
		}
		findings = append(findings, Finding{
			Kind:        KindEmail,
			Start:       start,
			End:         end,
			Placeholder: placeholderEmail,
		})
	}
	return findings
}

// CardDetector matches 13-19 digit payment card numbers validated with Luhn.
type CardDetector struct{}

func (CardDetector) Name() string { return "common.card" }

func (CardDetector) Detect(text string) []Finding {
	var findings []Finding
	n := len(text)
	i := 0
	for i < n {
		if !isASCIIDigit(text[i]) {
			i++
			continue
		}
		if i > 0 && isASCIIAlphaNum(text[i-1]) {
			for i < n && isASCIIAlphaNum(text[i]) {
				i++
			}
			continue
		}

		// Scan a candidate digit run with optional single space or hyphen separators.
		start := i
		j := i
		var digits []byte
		lastWasSep := false
		for j < n {
			b := text[j]
			if isASCIIDigit(b) {
				digits = append(digits, b-'0')
				lastWasSep = false
				j++
				continue
			}
			if (b == ' ' || b == '-') && !lastWasSep && j+1 < n && isASCIIDigit(text[j+1]) {
				lastWasSep = true
				j++
				continue
			}
			break
		}
		end := j
		if end < n && isASCIIAlphaNum(text[end]) {
			i = end + 1
			continue
		}

		if len(digits) >= 13 && len(digits) <= 19 && !allSameDigit(digits) && validLuhn(digits) {
			findings = append(findings, Finding{
				Kind:        KindCard,
				Start:       start,
				End:         end,
				Placeholder: placeholderCard,
			})
		}
		i = end
	}
	return findings
}

func allSameDigit(digits []byte) bool {
	if len(digits) == 0 {
		return true
	}
	first := digits[0]
	for _, d := range digits[1:] {
		if d != first {
			return false
		}
	}
	return true
}

func validLuhn(digits []byte) bool {
	sum := 0
	dbl := false
	for i := len(digits) - 1; i >= 0; i-- {
		v := int(digits[i])
		if dbl {
			v *= 2
			if v > 9 {
				v -= 9
			}
		}
		sum += v
		dbl = !dbl
	}
	return sum%10 == 0
}
