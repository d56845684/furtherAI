// Package dlp masks personal data in tool results before they reach the model
// (P17). Levels come from authz.document_acl.classification; every read tool
// gets at least the base set (national ID, card number) because the LLM never
// needs those to answer anything.
package dlp

import (
	"encoding/json"
	"regexp"
)

const (
	Public       = "public"
	Internal     = "internal"
	Confidential = "confidential"
	Restricted   = "restricted" // content is withheld entirely by the caller
	Mask         = "***"
)

var Levels = []string{Public, Internal, Confidential, Restricted}

func ValidLevel(s string) bool {
	for _, l := range Levels {
		if s == l {
			return true
		}
	}
	return false
}

// Rank orders levels; an unknown label ranks above restricted (fail closed).
func Rank(level string) int {
	for i, l := range Levels {
		if level == l {
			return i
		}
	}
	return len(Levels)
}

var (
	// 身分證 / 居留證（新式 A8/A9）
	twID  = regexp.MustCompile(`\b[A-Z][1289]\d{8}\b`)
	card  = regexp.MustCompile(`\b\d(?:[ -]?\d){12,18}\b`)
	phone = regexp.MustCompile(`\b09\d{2}[- ]?\d{3}[- ]?\d{3}\b`)
	email = regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}`)
)

// MaskText replaces personal data with Mask; n is how many tokens were hit.
// ponytail: regex, no NER. Add Presidio behind the same signature if recall matters.
func MaskText(s, level string) (out string, n int) {
	sub := func(re *regexp.Regexp, ok func(string) bool) {
		s = re.ReplaceAllStringFunc(s, func(m string) string {
			if ok != nil && !ok(m) {
				return m
			}
			n++
			return Mask
		})
	}
	sub(twID, nil)
	sub(card, luhn)
	if level == Confidential || level == Restricted {
		sub(phone, nil)
		sub(email, nil)
	}
	return s, n
}

// MaskAny masks every string inside an arbitrary JSON-shaped value (structs
// included: it round-trips through JSON, so the result is maps/slices).
func MaskAny(v any, level string) (any, int) {
	b, err := json.Marshal(v)
	if err != nil {
		return v, 0
	}
	var g any
	if json.Unmarshal(b, &g) != nil {
		return v, 0
	}
	n := 0
	return walk(g, level, &n), n
}

func walk(v any, level string, n *int) any {
	switch x := v.(type) {
	case string:
		s, k := MaskText(x, level)
		*n += k
		return s
	case map[string]any:
		for k, e := range x {
			x[k] = walk(e, level, n)
		}
	case []any:
		for i, e := range x {
			x[i] = walk(e, level, n)
		}
	}
	return v
}

// luhn rejects digit runs that merely look like card numbers (order ids, timestamps).
func luhn(s string) bool {
	sum, alt := 0, false
	for i := len(s) - 1; i >= 0; i-- {
		c := s[i]
		if c < '0' || c > '9' {
			continue
		}
		d := int(c - '0')
		if alt {
			d *= 2
			if d > 9 {
				d -= 9
			}
		}
		sum += d
		alt = !alt
	}
	return sum%10 == 0
}
