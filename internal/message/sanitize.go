package message

import (
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// SanitizeHTML returns a safe subset of the input HTML suitable for rendering
// inside a sandboxed iframe. It is defense-in-depth: the iframe sandbox (no
// allow-scripts) is the primary boundary, this removes obviously dangerous
// nodes so even a sandbox escape has little to work with.
//
// Rules:
//   - <script>, <iframe>, <object>, <embed>, <link>, <meta>, <base>, <form>
//     and their subtrees are dropped.
//   - on* event-handler attributes are dropped.
//   - javascript:/vbscript:/data: (non-image) URLs are neutralized.
//   - When blockRemote is true, external image sources are stripped so remote
//     content (tracking pixels) does not load.
func SanitizeHTML(input string, blockRemote bool) string {
	doc, err := html.Parse(strings.NewReader(input))
	if err != nil {
		return ""
	}
	var b strings.Builder
	sanitizeNode(&b, doc, blockRemote)
	return b.String()
}

// droppedElements are removed together with their subtree.
var droppedElements = map[atom.Atom]bool{
	atom.Script:   true,
	atom.Iframe:   true,
	atom.Object:   true,
	atom.Embed:    true,
	atom.Link:     true,
	atom.Meta:     true,
	atom.Base:     true,
	atom.Form:     true,
	atom.Applet:   true,
	atom.Noscript: true,
	atom.Template: true,
}

func sanitizeNode(b *strings.Builder, n *html.Node, blockRemote bool) {
	switch n.Type {
	case html.TextNode:
		b.WriteString(html.EscapeString(n.Data))
		return
	case html.DocumentNode:
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			sanitizeNode(b, c, blockRemote)
		}
		return
	case html.ElementNode:
		// noop, handled below
	default:
		return
	}

	if droppedElements[n.DataAtom] {
		return
	}

	b.WriteByte('<')
	b.WriteString(n.Data)
	for _, a := range n.Attr {
		if attr, ok := sanitizeAttr(n.DataAtom, a, blockRemote); ok {
			b.WriteByte(' ')
			b.WriteString(attr.Key)
			b.WriteString(`="`)
			b.WriteString(html.EscapeString(attr.Val))
			b.WriteByte('"')
		}
	}
	if voidElements[n.DataAtom] {
		b.WriteString(" />")
		return
	}
	b.WriteByte('>')
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		sanitizeNode(b, c, blockRemote)
	}
	b.WriteString("</")
	b.WriteString(n.Data)
	b.WriteByte('>')
}

var voidElements = map[atom.Atom]bool{
	atom.Br: true, atom.Img: true, atom.Hr: true, atom.Input: true,
	atom.Area: true, atom.Col: true, atom.Wbr: true, atom.Source: true,
}

func sanitizeAttr(el atom.Atom, a html.Attribute, blockRemote bool) (html.Attribute, bool) {
	key := strings.ToLower(a.Key)
	// Drop all event handlers.
	if strings.HasPrefix(key, "on") {
		return a, false
	}
	// Drop namespaced/binding attributes that can carry script, plus srcset
	// variants (multiple comma-separated URLs that the scheme check below
	// does not parse; img src is enough for mail rendering).
	switch key {
	case "srcdoc", "xlink:href", "formaction", "background", "srcset", "imagesrcset":
		return a, false
	}

	val := strings.TrimSpace(a.Val)
	lower := strings.ToLower(val)
	// Neutralize dangerous URL schemes on link/src-bearing attributes.
	if key == "href" || key == "src" || key == "action" || key == "poster" {
		if hasDangerScheme(lower) {
			return a, false
		}
		if key == "src" && blockRemote && isRemoteURL(lower) {
			// Strip remote image sources to block tracking pixels.
			return a, false
		}
	}
	// style can contain url()/expression(); block remote fetches there too.
	if key == "style" {
		if strings.Contains(lower, "javascript:") || strings.Contains(lower, "expression(") {
			return a, false
		}
		if blockRemote && strings.Contains(lower, "url(") && isRemoteURL(lower) {
			return a, false
		}
	}
	return a, true
}

func hasDangerScheme(v string) bool {
	// HTML entity decoding happens before we see the value, and browsers
	// strip ASCII control characters and whitespace anywhere inside a URL
	// when navigating — "jav\tascript:" is live javascript:. Remove them all
	// before matching, not just a leading run.
	var b strings.Builder
	b.Grow(len(v))
	for i := 0; i < len(v); i++ {
		if v[i] > 0x20 {
			b.WriteByte(v[i])
		}
	}
	v = strings.ToLower(b.String())
	for _, s := range []string{"javascript:", "vbscript:", "data:text/html", "data:application", "data:image/svg"} {
		if strings.HasPrefix(v, s) {
			return true
		}
	}
	return false
}

func isRemoteURL(v string) bool {
	return strings.Contains(v, "http://") || strings.Contains(v, "https://") || strings.Contains(v, "//")
}
