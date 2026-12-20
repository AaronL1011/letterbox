// Package sanitize turns untrusted email HTML or plain text into safe, script-free
// HTML suitable for rendering inside a sandboxed iframe under httpx.SandboxedBodyCSP.
//
// Security properties:
//   - Strict input byte, DOM node, and nesting depth budgets.
//   - Allowlist of structural/typographic elements; dangerous subtrees (script, style,
//     iframe, svg, math, object, embed, form, meta, base, link, etc.) are dropped wholly.
//   - Event handlers (on*) and dangerous URI schemes (javascript:, vbscript:, data:text/html,
//     data:image/svg+xml) are stripped.
//   - Remote images (http:/https:) are blocked by default and counted so the reader can
//     report accurate privacy status.
//   - Inline CSS is filtered through a narrow property allowlist with zero url()/expression().
package sanitize

import (
	"bytes"
	"fmt"
	"html"
	"net/url"
	"regexp"
	"strings"

	xhtml "golang.org/x/net/html"
)

const (
	// MaxInputBytes caps raw HTML input before parsing to protect memory.
	MaxInputBytes = 2 << 20 // 2 MiB
	// MaxNodes caps emitted DOM nodes to defend against pathological HTML bombs.
	MaxNodes = 20_000
	// MaxDepth caps HTML tree recursion depth.
	MaxDepth = 64
)

// Options controls sanitization behaviour.
type Options struct {
	// CIDResolver rewrites cid:<id> image sources to owner-scoped URLs.
	// When nil or returning "", cid: images are omitted.
	CIDResolver func(cid string) string
	// AllowRemoteImages permits https:/http: <img src> URLs when the user has
	// explicitly opted in for a specific message. Default false blocks all remote images.
	AllowRemoteImages bool
}

// Result holds the sanitized HTML fragment and privacy/safety telemetry.
type Result struct {
	HTML                string
	BlockedRemoteImages int
	Truncated           bool
}

var allowedTags = map[string]bool{
	"a": true, "abbr": true, "b": true, "blockquote": true, "br": true,
	"caption": true, "cite": true, "code": true, "col": true, "colgroup": true,
	"dd": true, "del": true, "details": true, "div": true, "dl": true, "dt": true,
	"em": true, "figcaption": true, "figure": true, "h1": true, "h2": true,
	"h3": true, "h4": true, "h5": true, "h6": true, "hr": true, "i": true,
	"img": true, "ins": true, "kbd": true, "li": true, "mark": true, "ol": true,
	"p": true, "pre": true, "q": true, "s": true, "small": true, "span": true,
	"strong": true, "sub": true, "summary": true, "sup": true, "table": true,
	"tbody": true, "td": true, "tfoot": true, "th": true, "thead": true, "tr": true,
	"u": true, "ul": true,
}

var voidTags = map[string]bool{
	"br": true, "col": true, "hr": true, "img": true,
}

// dropSubtree lists elements whose entire subtree must be discarded, not unwrapped.
var dropSubtree = map[string]bool{
	"applet": true, "audio": true, "base": true, "button": true, "canvas": true,
	"embed": true, "form": true, "frame": true, "frameset": true, "head": true,
	"iframe": true, "input": true, "link": true, "math": true, "meta": true,
	"noscript": true, "object": true, "option": true, "script": true, "select": true,
	"source": true, "style": true, "svg": true, "template": true, "textarea": true,
	"title": true, "track": true, "video": true,
}

var safeStyleProps = map[string]bool{
	"background-color": true,
	"border-left":      true,
	"color":            true,
	"font-style":       true,
	"font-weight":      true,
	"margin":           true,
	"margin-bottom":    true,
	"margin-left":      true,
	"margin-top":       true,
	"padding":          true,
	"padding-left":     true,
	"text-align":       true,
	"text-decoration":  true,
}

var safeRasterDataPrefixes = []string{
	"data:image/png;base64,",
	"data:image/jpeg;base64,",
	"data:image/jpg;base64,",
	"data:image/gif;base64,",
	"data:image/webp;base64,",
}

// HTML sanitizes an untrusted HTML email body into a clean fragment.
func HTML(raw string, opts Options) Result {
	res := Result{}
	if len(raw) > MaxInputBytes {
		raw = raw[:MaxInputBytes]
		res.Truncated = true
	}
	doc, err := xhtml.Parse(strings.NewReader(raw))
	if err != nil {
		return Result{HTML: PlainTextToHTML(raw)}
	}
	w := &walker{opts: opts}
	w.walk(doc, 0)
	res.HTML = w.buf.String()
	res.BlockedRemoteImages = w.blockedImages
	res.Truncated = res.Truncated || w.truncated
	return res
}

type walker struct {
	opts          Options
	buf           bytes.Buffer
	nodes         int
	blockedImages int
	truncated     bool
}

func (w *walker) walk(n *xhtml.Node, depth int) {
	if n == nil || w.truncated {
		return
	}
	if depth > MaxDepth {
		w.truncated = true
		return
	}
	if w.nodes >= MaxNodes {
		w.truncated = true
		return
	}
	w.nodes++

	switch n.Type {
	case xhtml.DocumentNode:
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			w.walk(c, depth+1)
		}
	case xhtml.TextNode:
		w.buf.WriteString(html.EscapeString(n.Data))
	case xhtml.ElementNode:
		tag := strings.ToLower(n.Data)
		if dropSubtree[tag] {
			return
		}
		if !allowedTags[tag] {
			// Unwrap benign container tags (html, body, center, font, section, article, etc.)
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				w.walk(c, depth+1)
			}
			return
		}
		w.writeElement(n, tag, depth)
	case xhtml.CommentNode, xhtml.DoctypeNode, xhtml.ErrorNode, xhtml.RawNode:
		// Strip comments, doctypes, and raw nodes completely.
	}
}

func (w *walker) writeElement(n *xhtml.Node, tag string, depth int) {
	var attrs []xhtml.Attribute
	var hasHref bool

	for _, a := range n.Attr {
		key := strings.ToLower(strings.TrimSpace(a.Key))
		val := strings.TrimSpace(a.Val)
		if key == "" || strings.HasPrefix(key, "on") || a.Namespace != "" {
			continue
		}
		switch {
		case key == "style":
			if clean := sanitizeStyle(val); clean != "" {
				attrs = append(attrs, xhtml.Attribute{Key: "style", Val: clean})
			}
		case key == "dir" && (val == "ltr" || val == "rtl" || val == "auto"):
			attrs = append(attrs, xhtml.Attribute{Key: "dir", Val: val})
		case key == "title" || key == "alt":
			attrs = append(attrs, xhtml.Attribute{Key: key, Val: val})
		case (tag == "td" || tag == "th") && (key == "colspan" || key == "rowspan" || key == "align"):
			if isSimpleAttr(val) {
				attrs = append(attrs, xhtml.Attribute{Key: key, Val: val})
			}
		case tag == "a" && key == "href":
			if safeURL, ok := sanitizeHref(val); ok {
				attrs = append(attrs, xhtml.Attribute{Key: "href", Val: safeURL})
				hasHref = true
			}
		case tag == "img" && key == "src":
			if safeSrc, blocked, ok := w.sanitizeImgSrc(val); ok {
				attrs = append(attrs, xhtml.Attribute{Key: "src", Val: safeSrc})
			} else if blocked {
				w.blockedImages++
				attrs = append(attrs, xhtml.Attribute{Key: "data-remote-blocked", Val: "1"})
			}
		case tag == "img" && (key == "width" || key == "height"):
			if isDigits(val) {
				attrs = append(attrs, xhtml.Attribute{Key: key, Val: val})
			}
		}
	}

	// If an <img> had only a blocked remote src and no alt text, avoid emitting a broken box.
	if tag == "img" {
		hasSrc := false
		for _, a := range attrs {
			if a.Key == "src" {
				hasSrc = true
				break
			}
		}
		if !hasSrc {
			return
		}
	}

	if tag == "a" && hasHref {
		attrs = append(attrs,
			xhtml.Attribute{Key: "target", Val: "_blank"},
			xhtml.Attribute{Key: "rel", Val: "noopener noreferrer nofollow"},
		)
	}

	w.buf.WriteByte('<')
	w.buf.WriteString(tag)
	for _, a := range attrs {
		w.buf.WriteByte(' ')
		w.buf.WriteString(a.Key)
		w.buf.WriteString(`="`)
		w.buf.WriteString(html.EscapeString(a.Val))
		w.buf.WriteByte('"')
	}
	w.buf.WriteByte('>')
	if voidTags[tag] {
		return
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		w.walk(c, depth+1)
	}
	w.buf.WriteString("</")
	w.buf.WriteString(tag)
	w.buf.WriteByte('>')
}

func sanitizeHref(raw string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", false
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "mailto":
		return u.String(), true
	default:
		return "", false
	}
}

func (w *walker) sanitizeImgSrc(raw string) (safe string, blockedRemote bool, ok bool) {
	trimmed := strings.TrimSpace(raw)
	low := strings.ToLower(trimmed)
	switch {
	case strings.HasPrefix(low, "http://"), strings.HasPrefix(low, "https://"):
		if w.opts.AllowRemoteImages {
			u, err := url.Parse(trimmed)
			if err == nil && (strings.EqualFold(u.Scheme, "https") || strings.EqualFold(u.Scheme, "http")) && u.Host != "" {
				return u.String(), false, true
			}
		}
		return "", true, false
	case strings.HasPrefix(low, "//"):
		return "", true, false
	case strings.HasPrefix(low, "cid:"):
		if w.opts.CIDResolver == nil {
			return "", false, false
		}
		resolved := strings.TrimSpace(w.opts.CIDResolver(strings.TrimPrefix(trimmed, trimmed[:4])))
		if resolved == "" || !strings.HasPrefix(resolved, "/") {
			return "", false, false
		}
		return resolved, false, true
	default:
		for _, pfx := range safeRasterDataPrefixes {
			if strings.HasPrefix(low, pfx) {
				return trimmed, false, true
			}
		}
		return "", false, false
	}
}

func sanitizeStyle(raw string) string {
	low := strings.ToLower(raw)
	for _, banned := range []string{"url(", "expression(", "@import", "javascript:", "vbscript:", "data:", "\\", "behavior", "-moz-binding"} {
		if strings.Contains(low, banned) {
			return ""
		}
	}
	var kept []string
	for decl := range strings.SplitSeq(raw, ";") {
		prop, val, ok := strings.Cut(decl, ":")
		if !ok {
			continue
		}
		prop = strings.ToLower(strings.TrimSpace(prop))
		val = strings.TrimSpace(val)
		if !safeStyleProps[prop] || val == "" || len(val) > 64 {
			continue
		}
		kept = append(kept, prop+": "+val)
	}
	return strings.Join(kept, "; ")
}

func isDigits(s string) bool {
	if s == "" || len(s) > 6 {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func isSimpleAttr(s string) bool {
	if s == "" || len(s) > 16 {
		return false
	}
	for _, r := range s {
		asciiLetter := ('a' <= r && r <= 'z') || ('A' <= r && r <= 'Z')
		if !asciiLetter && (r < '0' || r > '9') {
			return false
		}
	}
	return true
}

var urlRe = regexp.MustCompile(`https?://[^\s<>"]+`)

// PlainTextToHTML formats plain-text email safely with paragraph breaks and clickable links.
func PlainTextToHTML(text string) string {
	norm := strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	paras := strings.Split(strings.TrimSpace(norm), "\n\n")
	var b strings.Builder
	for _, p := range paras {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		b.WriteString("<p>")
		escaped := html.EscapeString(p)
		linked := urlRe.ReplaceAllStringFunc(escaped, func(m string) string {
			u := html.UnescapeString(m)
			safe, ok := sanitizeHref(u)
			if !ok {
				return m
			}
			return fmt.Sprintf(`<a href="%s" target="_blank" rel="noopener noreferrer nofollow">%s</a>`,
				html.EscapeString(safe), m)
		})
		b.WriteString(strings.ReplaceAll(linked, "\n", "<br>"))
		b.WriteString("</p>")
	}
	return b.String()
}

// WrapDocument wraps a sanitized HTML fragment into a standalone, script-free HTML
// document matching Letterbox's warm paper reading surface (.message-copy).
func WrapDocument(fragment string) string {
	return wrapDoc(fragment, false)
}

// WrapReadingDocument wraps a sanitized HTML fragment using Letterbox's serif
// long-form Reading typography (.reading-copy).
func WrapReadingDocument(fragment string) string {
	return wrapDoc(fragment, true)
}

func wrapDoc(fragment string, reading bool) string {
	fontRule := `font: 15px/1.8 -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif; color: light-dark(#3f453b, #dddfd3);`
	paraGap := "17px"
	if reading {
		fontRule = `font: 17px/1.85 Georgia, "Times New Roman", serif; color: light-dark(#3b4035, #e4e2d5);`
		paraGap = "22px"
	}
	return `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<style>
  *, *::before, *::after { box-sizing: border-box; }
  :root { color-scheme: light dark; }
  :root[data-theme="light"] { color-scheme: light; }
  :root[data-theme="dark"] { color-scheme: dark; }
  html, body { margin: 0; padding: 0; height: auto; background: light-dark(#fffefa, #222420); }
  body {
    ` + fontRule + `
    display: flow-root;
    max-width: 570px;
    overflow-x: auto;
    overflow-y: hidden;
    -webkit-font-smoothing: antialiased;
    overflow-wrap: anywhere;
  }
  p { margin: 0 0 ` + paraGap + `; }
  p:last-child { margin-bottom: 0; }
  a { color: light-dark(#9e402b, #f09376); text-underline-offset: 2px; }
  blockquote {
    margin: 14px 0;
    padding: 2px 0 2px 14px;
    border-left: 2px solid light-dark(#d5d9cb, #505649);
    color: light-dark(#72756e, #adb2a4);
  }
  pre, code {
    font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
    font-size: 13px;
    background: light-dark(#f7f8f3, #2b2e28);
    border-radius: 3px;
  }
  pre { padding: 12px 14px; overflow-x: auto; }
  code { padding: 1px 4px; }
  pre code { padding: 0; background: transparent; }
  img { max-width: 100%; height: auto; }
  table { border-collapse: collapse; max-width: 100%; }
  td, th { padding: 6px 8px; vertical-align: top; }
</style>
</head>
<body>` + fragment + `</body>
</html>`
}
