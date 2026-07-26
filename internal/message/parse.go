package message

import (
	"io"
	"mime"
	"regexp"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/net/html/charset"
)

var htmlLike = regexp.MustCompile(`(?is)<(?:html|body|div|p|br|table|style|script)[^>]*>`)

// CleanText normalizes bodies read from storage, including messages saved by
// older versions that did not decode HTML or a declared Chinese charset.
func CleanText(s string) string {
	s = strings.TrimPrefix(s, "\ufeff")
	if htmlLike.MatchString(s) {
		s = HTMLToText(s)
	}
	s = stripCSSNoise(s)
	if !utf8.ValidString(s) {
		if reader, err := charset.NewReaderLabel("gb18030", strings.NewReader(s)); err == nil {
			if decoded, readErr := io.ReadAll(reader); readErr == nil {
				s = string(decoded)
			}
		}
	}
	return strings.TrimSpace(s)
}

// cssRule matches leftover CSS that slipped into a text body from older
// messages: a selector / at-rule followed by a balanced (possibly nested)
// brace block, e.g. ".mj-column-per-50 { width:50% }" or
// "@media only screen (max-width:750px) { html { font-size:16px } }".
var (
	cssComment = regexp.MustCompile(`(?s)/\*.*?\*/`)
	cssAtRule  = regexp.MustCompile(`(?i)@(?:media|font-face|supports|import|charset|keyframes)\b`)
)

func stripCSSNoise(s string) string {
	s = cssComment.ReplaceAllString(s, "")
	s = removeCSSBlocks(s)
	// Drop dangling declarations like "font-size: 16px !important;" that can
	// remain after unbalanced braces were trimmed.
	var kept []string
	for _, ln := range strings.Split(s, "\n") {
		t := strings.TrimSpace(ln)
		if t == "" {
			continue
		}
		if looksLikeCSSLine(t) {
			continue
		}
		kept = append(kept, t)
	}
	return strings.TrimSpace(strings.Join(kept, "\n"))
}

// removeCSSBlocks deletes every "prelude { ... }" span, matching nested braces,
// and strips the selector/at-rule prelude that introduced it.
func removeCSSBlocks(s string) string {
	var b strings.Builder
	i := 0
	for i < len(s) {
		open := strings.IndexByte(s[i:], '{')
		if open < 0 {
			b.WriteString(s[i:])
			break
		}
		open += i
		// Skip a block only when the text just before "{" looks like a CSS
		// selector or at-rule, not ordinary prose.
		preludeStart := lastBreak(s, open)
		prelude := s[preludeStart:open]
		if !isCSSPrelude(prelude) {
			b.WriteString(s[i : open+1])
			i = open + 1
			continue
		}
		// Find the matching close brace, honoring nesting.
		depth, j := 0, open
		for ; j < len(s); j++ {
			switch s[j] {
			case '{':
				depth++
			case '}':
				depth--
			}
			if depth == 0 {
				break
			}
		}
		b.WriteString(s[i:preludeStart])
		if j >= len(s) {
			i = len(s)
		} else {
			i = j + 1
		}
	}
	return b.String()
}

// lastBreak returns the index just after the nearest newline or "}" before pos,
// i.e. the start of the current selector prelude.
func lastBreak(s string, pos int) int {
	start := 0
	for k := pos - 1; k >= 0; k-- {
		if s[k] == '\n' || s[k] == '}' || s[k] == ';' {
			start = k + 1
			break
		}
	}
	return start
}

func isCSSPrelude(p string) bool {
	p = strings.TrimSpace(p)
	if p == "" {
		return false
	}
	if cssAtRule.MatchString(p) {
		return true
	}
	// CSS selectors start with . # * : or a bare tag/class token and never
	// contain sentence punctuation. Require a selector-ish leading char and
	// no CJK / sentence characters.
	switch p[0] {
	case '.', '#', '*', ':', '@', '&', '>', '~', '+', '[':
		return true
	}
	if strings.ContainsAny(p, "，。！？：、") {
		return false
	}
	// tag-name selectors like "html", "body table", "div.foo" — short, no spaces-with-words prose
	return regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9 .#:_\-*>~+\[\]="',()]*$`).MatchString(p) && len(p) < 120
}

func looksLikeCSSLine(t string) bool {
	lower := strings.ToLower(t)
	if strings.HasSuffix(t, "{") || t == "}" {
		return true
	}
	// declaration form: "prop: value;" with a CSS-ish property name
	if strings.Contains(t, ":") && (strings.HasSuffix(t, ";") || strings.Contains(lower, "!important")) {
		if !strings.ContainsAny(t, "，。！？、") {
			return true
		}
	}
	return false
}

// HTMLToText converts simple HTML to plain text.
func HTMLToText(s string) string {
	z := html.NewTokenizer(strings.NewReader(s))
	var b strings.Builder
	skip := 0
	for {
		tt := z.Next()
		switch tt {
		case html.ErrorToken:
			return collapseWS(b.String())
		case html.TextToken:
			if skip > 0 {
				continue
			}
			b.WriteString(string(z.Text()))
		case html.StartTagToken, html.SelfClosingTagToken:
			tn, _ := z.TagName()
			name := strings.ToLower(string(tn))
			if name == "script" || name == "style" {
				skip++
			}
			if name == "br" || name == "p" || name == "div" || name == "tr" || name == "li" {
				b.WriteByte('\n')
			}
		case html.EndTagToken:
			tn, _ := z.TagName()
			name := strings.ToLower(string(tn))
			if name == "script" || name == "style" {
				if skip > 0 {
					skip--
				}
			}
			if name == "p" || name == "div" || name == "tr" || name == "li" {
				b.WriteByte('\n')
			}
		}
	}
}

func collapseWS(s string) string {
	lines := strings.Split(s, "\n")
	var out []string
	for _, ln := range lines {
		ln = strings.TrimSpace(ln)
		if ln != "" {
			out = append(out, ln)
		}
	}
	return strings.Join(out, "\n")
}

// DecodeMIMEWord decodes encoded-words in headers. A bare WordDecoder only
// handles utf-8/us-ascii/iso-8859-1; Chinese providers commonly send subjects
// as GB2312/GBK/Big5, which would otherwise stay as raw =?GB2312?B?...?= text
// and break subject-keyword OTP matching.
func DecodeMIMEWord(s string) string {
	dec := new(mime.WordDecoder)
	dec.CharsetReader = func(label string, input io.Reader) (io.Reader, error) {
		return charset.NewReaderLabel(label, input)
	}
	out, err := dec.DecodeHeader(s)
	if err != nil {
		return s
	}
	return out
}

// DomainOf extracts domain from email address.
func DomainOf(addr string) string {
	addr = strings.TrimSpace(addr)
	// strip "Name <email>"
	if i := strings.LastIndex(addr, "<"); i >= 0 {
		if j := strings.LastIndex(addr, ">"); j > i {
			addr = addr[i+1 : j]
		}
	}
	parts := strings.Split(addr, "@")
	if len(parts) != 2 {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(parts[1]))
}
