package otp

import (
	"regexp"
	"strings"
	"unicode"
)

// Candidate is a possible verification code.
type Candidate struct {
	Value      string
	Kind       string
	Confidence float64
	Rule       string
}

var (
	reDigit   = regexp.MustCompile(`\b(\d{4,8})\b`)
	reAlnum   = regexp.MustCompile(`\b([A-Za-z0-9]{4,8})\b`)
	reCSSUnit = regexp.MustCompile(`(?i)^\d+(?:px|pt|pc|em|rem|vh|vw|vmin|vmax|dpi)$`)
	keywords  = []string{
		"验证码", "校验码", "动态码", "确认码", "otp", "code", "verification", "verify", "auth code", "安全码",
	}
	// demote patterns near these words
	demote = []string{"电话", "手机", "订单", "金额", "tel", "phone", "order", "price", "date", "时间", "年", "月", "日"}
)

// Extract finds OTP candidates from subject + body.
func Extract(subject, body string) []Candidate {
	text := subject + "\n" + body
	if text == "" {
		return nil
	}
	// Lowered once; keywordDistance would otherwise re-lowercase a suffix of
	// the full text per keyword occurrence (quadratic on large bodies).
	lower := strings.ToLower(text)
	seen := map[string]Candidate{}

	// Prefer digits near keywords.
	for _, m := range reDigit.FindAllStringSubmatchIndex(text, -1) {
		val := text[m[2]:m[3]]
		if looksLikeDateOrPhone(val, text, m[2]) {
			continue
		}
		conf := 0.3 // default: no keyword context — will be filtered out below
		kind := "digit"
		rule := "digit"
		window := windowAround(text, m[2], m[3], 40)
		wlower := strings.ToLower(window)
		keywordHit := false
		for _, kw := range keywords {
			if strings.Contains(wlower, strings.ToLower(kw)) {
				conf = 0.9
				rule = "keyword+digit"
				keywordHit = true
				break
			}
		}
		// subject boost
		if subject != "" && strings.Contains(subject, val) {
			conf += 0.05
		}
		if !keywordHit {
			for _, d := range demote {
				if strings.Contains(wlower, strings.ToLower(d)) {
					conf -= 0.25
				}
			}
		}
		// Only keep digits that have a keyword hit (confidence reaches >=0.75
		// via the keyword path). The 0.05 subject boost alone can never lift a
		// keywordless number (0.3) over this gate — numbers without keyword
		// context are never surfaced to the user.
		if conf < 0.6 {
			continue
		}
		if prev, ok := seen[val]; !ok || prev.Confidence < conf {
			seen[val] = Candidate{Value: val, Kind: kind, Confidence: conf, Rule: rule}
		}
	}

	// Alphanumeric codes with keyword context only (to reduce noise).
	for _, m := range reAlnum.FindAllStringSubmatchIndex(text, -1) {
		val := text[m[2]:m[3]]
		if reDigit.MatchString(val) {
			continue // already handled
		}
		if reCSSUnit.MatchString(val) || isCSSContext(text, m[2], m[3]) {
			continue
		}
		if !hasLetterAndDigit(val) {
			continue
		}
		window := windowAround(text, m[2], m[3], 40)
		wlower := strings.ToLower(window)
		hit := false
		for _, kw := range keywords {
			if strings.Contains(wlower, strings.ToLower(kw)) {
				hit = true
				break
			}
		}
		if !hit {
			continue
		}
		conf := 0.75
		if subject != "" && strings.Contains(subject, val) {
			conf += 0.05
		}
		if prev, ok := seen[val]; !ok || prev.Confidence < conf {
			seen[val] = Candidate{Value: val, Kind: "alnum", Confidence: conf, Rule: "keyword+alnum"}
		}
	}

	out := make([]Candidate, 0, len(seen))
	for _, c := range seen {
		out = append(out, c)
	}
	// simple sort by confidence desc
	for i := 0; i < len(out); i++ {
		for j := i + 1; j < len(out); j++ {
			if out[j].Confidence > out[i].Confidence {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	if len(out) > 5 {
		out = out[:5]
	}
	// If NO candidate reached the keyword-hit confidence level (>=0.75), the
	// email contains no recognisable verification code — return nothing rather
	// than showing unrelated numbers to the user.
	var explicit []Candidate
	for _, c := range out {
		if c.Confidence >= 0.75 {
			explicit = append(explicit, c)
		}
	}
	if len(explicit) == 0 {
		return nil
	}
	// Keep only the explicit candidate closest to a verification keyword so that
	// unrelated dates, order numbers, etc. from the same mail are suppressed.
	best := explicit[0]
	bestDistance := keywordDistance(lower, best.Value)
	for _, candidate := range explicit[1:] {
		distance := keywordDistance(lower, candidate.Value)
		if distance < bestDistance {
			best, bestDistance = candidate, distance
		}
	}
	return []Candidate{best}
}

func isCSSContext(text string, start, end int) bool {
	window := strings.ToLower(windowAround(text, start, end, 24))
	for _, marker := range []string{"font-size", "font-weight", "line-height", "font-family", "@font-face", "url(", "woff", "margin", "padding"} {
		if strings.Contains(window, marker) {
			return true
		}
	}
	return false
}

// keywordDistance operates on the pre-lowered text (keywords are lowercase
// already) so no per-occurrence lowercased copies are allocated.
func keywordDistance(lowerText, value string) int {
	valueAt := strings.Index(lowerText, strings.ToLower(value))
	if valueAt < 0 {
		return len(lowerText)
	}
	best := len(lowerText)
	for _, keyword := range keywords {
		from := 0
		for {
			at := strings.Index(lowerText[from:], keyword)
			if at < 0 {
				break
			}
			at += from
			distance := at - valueAt
			if distance < 0 {
				distance = -distance
			}
			if distance < best {
				best = distance
			}
			from = at + len(keyword)
			if from >= len(lowerText) {
				break
			}
		}
	}
	return best
}

func windowAround(s string, start, end, radius int) string {
	a := start - radius
	if a < 0 {
		a = 0
	}
	b := end + radius
	if b > len(s) {
		b = len(s)
	}
	return s[a:b]
}

func hasLetterAndDigit(s string) bool {
	var l, d bool
	for _, r := range s {
		if unicode.IsLetter(r) {
			l = true
		}
		if unicode.IsDigit(r) {
			d = true
		}
	}
	return l && d
}

func looksLikeDateOrPhone(val, full string, idx int) bool {
	// 8-digit often dates/phones; demote without keyword handled by confidence.
	if len(val) == 8 || len(val) == 11 {
		window := strings.ToLower(windowAround(full, idx, idx+len(val), 20))
		for _, d := range demote {
			if strings.Contains(window, strings.ToLower(d)) {
				return true
			}
		}
	}
	return false
}
