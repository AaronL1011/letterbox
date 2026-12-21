// Package mimeparse parses raw RFC 5322 / MIME email messages with strict size,
// part-count, and charset safeguards for storage, delivery attribution, and FTS5 indexing.
package mimeparse

import (
	"bytes"
	"errors"
	"io"
	"mime"
	"net/mail"
	"regexp"
	"strings"
	"time"

	"github.com/emersion/go-message"
	_ "github.com/emersion/go-message/charset"
	gomail "github.com/emersion/go-message/mail"
	"golang.org/x/net/html"
)

const (
	MaxRawBytes        = 25 * 1024 * 1024
	MaxParts           = 64
	MaxBodyBytes       = 2 * 1024 * 1024
	MaxAttachmentBytes = 15 * 1024 * 1024
)

// Address is a normalized display-name + email pair.
type Address struct {
	Name  string
	Email string
}

// EvidenceHeader captures a provider-inserted envelope header in top-down order.
type EvidenceHeader struct {
	Header string // e.g. Delivered-To, X-Original-To, Envelope-To, Received
	Email  string // normalized lowercase email
}

// Attachment holds a parsed file attachment or inline CID resource.
type Attachment struct {
	Filename    string
	ContentType string
	ContentID   string // stripped of surrounding <...>
	IsInline    bool
	Data        []byte
}

// Parsed is the structured result of parsing a raw RFC 5322 message.
type Parsed struct {
	MessageID        string
	InReplyTo        string
	References       []string
	Subject          string
	Date             time.Time
	From             Address
	To               []Address
	Cc               []Address
	ReplyTo          []Address
	DeliveryEvidence []EvidenceHeader
	TextBody         string
	HTMLBody         string
	Preview          string
	SearchBody       string
	Attachments      []Attachment
	OversizedFiles   []string // non-inline filenames for explicit forward confirmation
}

var receivedForRe = regexp.MustCompile(`(?i)\bfor\s+(?:<([^>\s]+@[^>\s]+)>|([^\s;(),]+@[^\s;(),]+))`)

// Parse extracts headers, delivery evidence, body parts, and attachments from raw RFC 5322 bytes.
func Parse(raw []byte) (Parsed, error) {
	if len(raw) == 0 {
		return Parsed{}, errors.New("empty message")
	}
	if len(raw) > MaxRawBytes {
		raw = raw[:MaxRawBytes]
	}

	ent, err := message.Read(bytes.NewReader(raw))
	if err != nil && !message.IsUnknownCharset(err) {
		return Parsed{}, err
	}

	mh := gomail.Header{Header: ent.Header}
	var out Parsed

	if id, err := mh.MessageID(); err == nil {
		out.MessageID = normalizeMsgID(id)
	} else {
		out.MessageID = normalizeMsgID(ent.Header.Get("Message-Id"))
	}

	if irt := strings.TrimSpace(ent.Header.Get("In-Reply-To")); irt != "" {
		out.InReplyTo = firstMsgID(irt)
	}
	if refs := strings.TrimSpace(ent.Header.Get("References")); refs != "" {
		out.References = extractMsgIDs(refs)
	}

	if subj, err := mh.Subject(); err == nil {
		out.Subject = strings.TrimSpace(subj)
	} else {
		out.Subject = decodeHeaderFallback(ent.Header.Get("Subject"))
	}

	if dt, err := mh.Date(); err == nil {
		out.Date = dt.UTC()
	} else if rawDate := strings.TrimSpace(ent.Header.Get("Date")); rawDate != "" {
		if dt, err := mail.ParseDate(rawDate); err == nil {
			out.Date = dt.UTC()
		}
	}

	if froms := parseAddressHeader(mh, "From"); len(froms) > 0 {
		out.From = froms[0]
	}
	out.To = parseAddressHeader(mh, "To")
	out.Cc = parseAddressHeader(mh, "Cc")
	out.ReplyTo = parseAddressHeader(mh, "Reply-To")
	out.DeliveryEvidence = extractDeliveryEvidence(ent.Header)

	// Walk MIME parts via go-message/mail.Reader when possible, falling back to single-part read.
	mr, err := gomail.CreateReader(bytes.NewReader(raw))
	if err != nil && !message.IsUnknownCharset(err) {
		// Fall back to reading the root entity body directly.
		ct, _, _ := ent.Header.ContentType()
		data, _ := io.ReadAll(io.LimitReader(ent.Body, MaxBodyBytes))
		if strings.EqualFold(ct, "text/html") {
			out.HTMLBody = string(data)
		} else {
			out.TextBody = string(data)
		}
	} else if mr != nil {
		defer func() { _ = mr.Close() }()
		parts := 0
		for parts < MaxParts {
			p, err := mr.NextPart()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil && !message.IsUnknownCharset(err) {
				break
			}
			if p == nil {
				break
			}
			parts++

			switch h := p.Header.(type) {
			case *gomail.InlineHeader:
				ct, params, _ := h.ContentType()
				ct = strings.ToLower(strings.TrimSpace(ct))
				cid := strings.Trim(strings.TrimSpace(h.Get("Content-Id")), "<>")
				disp, dispParams, _ := h.ContentDisposition()
				filename := dispParams["filename"]
				if filename == "" {
					filename = params["name"]
				}
				switch {
				case (ct == "text/plain" || ct == "") && disp != "attachment" && out.TextBody == "":
					b, _ := io.ReadAll(io.LimitReader(p.Body, MaxBodyBytes))
					out.TextBody = string(b)
				case ct == "text/html" && disp != "attachment" && out.HTMLBody == "":
					b, _ := io.ReadAll(io.LimitReader(p.Body, MaxBodyBytes))
					out.HTMLBody = string(b)
				case cid != "" || filename != "" || (ct != "" && !strings.HasPrefix(ct, "text/")):
					b, _ := io.ReadAll(io.LimitReader(p.Body, MaxAttachmentBytes+1))
					if len(b) <= MaxAttachmentBytes {
						out.Attachments = append(out.Attachments, Attachment{
							Filename:    sanitizeFilename(filename, ct),
							ContentType: defaultCT(ct),
							ContentID:   cid,
							IsInline:    cid != "" || strings.EqualFold(disp, "inline"),
							Data:        b,
						})
					} else if cid == "" && !strings.EqualFold(disp, "inline") {
						out.OversizedFiles = append(out.OversizedFiles, sanitizeFilename(filename, ct))
					}
				}
			case *gomail.AttachmentHeader:
				ct, _, _ := h.ContentType()
				filename, _ := h.Filename()
				cid := strings.Trim(strings.TrimSpace(h.Get("Content-Id")), "<>")
				b, _ := io.ReadAll(io.LimitReader(p.Body, MaxAttachmentBytes+1))
				if len(b) <= MaxAttachmentBytes {
					out.Attachments = append(out.Attachments, Attachment{
						Filename:    sanitizeFilename(filename, ct),
						ContentType: defaultCT(strings.ToLower(ct)),
						ContentID:   cid,
						IsInline:    false,
						Data:        b,
					})
				} else {
					out.OversizedFiles = append(out.OversizedFiles, sanitizeFilename(filename, ct))
				}
			}
		}
	}

	out.SearchBody = buildSearchBody(out.TextBody, out.HTMLBody)
	out.Preview = buildPreview(out.SearchBody)
	return out, nil
}

// FormatAddresses formats addresses for compact display/storage.
func FormatAddresses(addrs []Address) string {
	if len(addrs) == 0 {
		return ""
	}
	parts := make([]string, 0, len(addrs))
	for _, a := range addrs {
		if a.Name != "" && a.Email != "" {
			name := a.Name
			// Keep stored Sent headers parseable for recipient history and Reply all.
			if strings.ContainsAny(name, `",;:<>@()[]\`) {
				name = `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(name) + `"`
			}
			parts = append(parts, name+" <"+a.Email+">")
		} else if a.Email != "" {
			parts = append(parts, a.Email)
		}
	}
	return strings.Join(parts, ", ")
}

func extractDeliveryEvidence(h message.Header) []EvidenceHeader {
	var out []EvidenceHeader
	seen := make(map[string]struct{})
	add := func(hdr, rawAddr string) {
		addr := normalizeEmail(rawAddr)
		if addr == "" {
			return
		}
		key := hdr + "|" + addr
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		out = append(out, EvidenceHeader{Header: hdr, Email: addr})
	}

	// Explicit envelope headers first, in top-down order.
	for _, name := range []string{"Delivered-To", "X-Original-To", "Envelope-To"} {
		fields := h.FieldsByKey(name)
		for fields.Next() {
			val := strings.TrimSpace(fields.Value())
			if val == "" {
				continue
			}
			if list, err := mail.ParseAddressList(val); err == nil && len(list) > 0 {
				for _, a := range list {
					add(name, a.Address)
				}
			} else {
				add(name, val)
			}
		}
	}

	// Topmost Received headers containing `for <addr>` (stop after top 3 hops so we
	// don't trust deep sender-forged Received headers).
	receivedFields := h.FieldsByKey("Received")
	hops := 0
	for receivedFields.Next() && hops < 3 {
		hops++
		val := receivedFields.Value()
		if m := receivedForRe.FindStringSubmatch(val); len(m) == 3 {
			cand := m[1]
			if cand == "" {
				cand = m[2]
			}
			add("Received", cand)
		}
	}
	return out
}

func parseAddressHeader(mh gomail.Header, key string) []Address {
	list, err := mh.AddressList(key)
	if err != nil {
		raw := strings.TrimSpace(mh.Get(key))
		if raw == "" {
			return nil
		}
		if parsed, pErr := mail.ParseAddressList(raw); pErr == nil {
			out := make([]Address, 0, len(parsed))
			for _, a := range parsed {
				if e := normalizeEmail(a.Address); e != "" {
					out = append(out, Address{Name: strings.TrimSpace(a.Name), Email: e})
				}
			}
			return out
		}
		return nil
	}
	out := make([]Address, 0, len(list))
	for _, a := range list {
		if e := normalizeEmail(a.Address); e != "" {
			out = append(out, Address{Name: strings.TrimSpace(a.Name), Email: e})
		}
	}
	return out
}

func normalizeEmail(s string) string {
	s = strings.TrimSpace(s)
	s = strings.Trim(s, "<>\"'")
	s = strings.ToLower(s)
	at := strings.LastIndexByte(s, '@')
	if at <= 0 || at >= len(s)-1 || strings.ContainsAny(s, " \t\r\n") {
		return ""
	}
	return s
}

func normalizeMsgID(s string) string {
	s = strings.TrimSpace(s)
	s = strings.Trim(s, "<>")
	return strings.TrimSpace(s)
}

func firstMsgID(s string) string {
	ids := extractMsgIDs(s)
	if len(ids) == 0 {
		return normalizeMsgID(s)
	}
	return ids[0]
}

func extractMsgIDs(s string) []string {
	var out []string
	for _, field := range strings.Fields(s) {
		id := normalizeMsgID(field)
		if id != "" {
			out = append(out, id)
		}
	}
	return out
}

func decodeHeaderFallback(s string) string {
	dec := new(mime.WordDecoder)
	if out, err := dec.DecodeHeader(s); err == nil {
		return strings.TrimSpace(out)
	}
	return strings.TrimSpace(s)
}

// QuoteText preserves the actual text part rather than the truncated search document.
func (p Parsed) QuoteText() string {
	if p.TextBody != "" {
		return p.TextBody
	}
	return stripHTMLText(p.HTMLBody)
}

func buildSearchBody(textBody, htmlBody string) string {
	s := strings.TrimSpace(textBody)
	if s == "" && htmlBody != "" {
		s = stripHTMLText(htmlBody)
	}
	if len(s) > 128*1024 {
		s = s[:128*1024]
	}
	return s
}

func stripHTMLText(raw string) string {
	doc, err := html.Parse(strings.NewReader(raw))
	if err != nil {
		return ""
	}
	var buf strings.Builder
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			switch strings.ToLower(n.Data) {
			case "script", "style", "head", "title":
				return
			case "br", "p", "div", "li", "tr", "h1", "h2", "h3", "h4":
				buf.WriteByte(' ')
			}
		}
		if n.Type == html.TextNode {
			buf.WriteString(n.Data)
			buf.WriteByte(' ')
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	return strings.Join(strings.Fields(buf.String()), " ")
}

func buildPreview(body string) string {
	clean := strings.Join(strings.Fields(body), " ")
	runes := []rune(clean)
	if len(runes) > 160 {
		return string(runes[:159]) + "…"
	}
	return clean
}

func sanitizeFilename(name, ct string) string {
	name = strings.TrimSpace(name)
	name = strings.ReplaceAll(name, "/", "_")
	name = strings.ReplaceAll(name, "\\", "_")
	if name == "" {
		if exts, err := mime.ExtensionsByType(ct); err == nil && len(exts) > 0 {
			return "attachment" + exts[0]
		}
		return "attachment"
	}
	return name
}

func defaultCT(ct string) string {
	if ct == "" {
		return "application/octet-stream"
	}
	return ct
}
