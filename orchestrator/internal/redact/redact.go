// Package redact performs deterministic structural PII redaction using only
// the Go standard library. It has no Yuna-internal imports so it can be
// extracted as a standalone Go package without changing its API.
package redact

import (
	"slices"
	"strings"
)

// Kind identifies a structural PII category.
type Kind string

const (
	KindIBAN  Kind = "IBAN"
	KindCard  Kind = "CARD"
	KindEmail Kind = "EMAIL"
	KindTCKN  Kind = "TCKN"
	KindPhone Kind = "PHONE"
)

const (
	placeholderIBAN  = "[REDACTED_IBAN]"
	placeholderCard  = "[REDACTED_CARD]"
	placeholderEmail = "[REDACTED_EMAIL]"
	placeholderTCKN  = "[REDACTED_TCKN]"
	placeholderPhone = "[REDACTED_PHONE]"
)

// Finding marks a detected PII span by byte offsets and placeholder.
// By design it never stores the raw matched value.
type Finding struct {
	Kind        Kind
	Start       int
	End         int
	Placeholder string
}

// Detector finds structural PII spans in plain text.
type Detector interface {
	Name() string
	Detect(text string) []Finding
}

// Result holds the redacted text plus non-sensitive summary metadata for logs.
type Result struct {
	Text     string
	Count    int
	Types    []Kind
	Findings []Finding
}

// TypeStrings returns the unique detected PII kinds in sorted order.
func (r Result) TypeStrings() []string {
	if len(r.Types) == 0 {
		return nil
	}
	out := make([]string, len(r.Types))
	for i, k := range r.Types {
		out[i] = string(k)
	}
	return out
}

// TypesCSV returns a comma-separated list of unique detected PII kinds.
func (r Result) TypesCSV() string {
	return strings.Join(r.TypeStrings(), ",")
}

// Engine applies an ordered set of PII detectors and resolves overlapping spans.
type Engine struct {
	detectors []Detector
}

var defaultEngine = Default()

// Default returns an Engine configured with both the common and Turkish (tr)
// structural PII profiles.
func Default() *Engine {
	var all []Detector
	all = append(all, CommonProfile()...)
	all = append(all, TRProfile()...)
	return New(all...)
}

// New builds an Engine with the given detectors.
func New(detectors ...Detector) *Engine {
	copied := make([]Detector, len(detectors))
	copy(copied, detectors)
	return &Engine{detectors: copied}
}

// Text redacts text using the default engine.
func Text(text string) Result {
	return defaultEngine.Text(text)
}

// Scan returns non-overlapping PII findings in text using the default engine.
func Scan(text string) []Finding {
	return defaultEngine.Scan(text)
}

// Scan runs all detectors and returns sorted, non-overlapping findings.
func (e *Engine) Scan(text string) []Finding {
	if text == "" || len(e.detectors) == 0 {
		return nil
	}
	var raw []Finding
	for _, d := range e.detectors {
		raw = append(raw, d.Detect(text)...)
	}
	if len(raw) == 0 {
		return nil
	}

	slices.SortFunc(raw, func(a, b Finding) int {
		if a.Start != b.Start {
			return a.Start - b.Start
		}
		lenA, lenB := a.End-a.Start, b.End-b.Start
		if lenA != lenB {
			return lenB - lenA // longer span wins
		}
		return kindPriority(a.Kind) - kindPriority(b.Kind)
	})

	selected := make([]Finding, 0, len(raw))
	for _, f := range raw {
		if f.Start < 0 || f.End > len(text) || f.Start >= f.End {
			continue
		}
		if len(selected) > 0 && f.Start < selected[len(selected)-1].End {
			continue
		}
		selected = append(selected, f)
	}
	return selected
}

// Text replaces every detected PII span with its typed placeholder.
func (e *Engine) Text(text string) Result {
	findings := e.Scan(text)
	if len(findings) == 0 {
		return Result{Text: text}
	}

	var b strings.Builder
	b.Grow(len(text))
	pos := 0
	seen := make(map[Kind]struct{}, len(findings))
	types := make([]Kind, 0, len(findings))

	for _, f := range findings {
		b.WriteString(text[pos:f.Start])
		b.WriteString(f.Placeholder)
		pos = f.End
		if _, ok := seen[f.Kind]; !ok {
			seen[f.Kind] = struct{}{}
			types = append(types, f.Kind)
		}
	}
	b.WriteString(text[pos:])
	slices.Sort(types)

	return Result{
		Text:     b.String(),
		Count:    len(findings),
		Types:    types,
		Findings: findings,
	}
}

func kindPriority(k Kind) int {
	switch k {
	case KindIBAN:
		return 1
	case KindCard:
		return 2
	case KindEmail:
		return 3
	case KindTCKN:
		return 4
	case KindPhone:
		return 5
	default:
		return 99
	}
}

func isASCIIDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

func isASCIIAlphaNum(b byte) bool {
	return isASCIIDigit(b) || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}
