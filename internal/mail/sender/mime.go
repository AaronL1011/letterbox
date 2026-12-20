// Package sender manages Letterbox's crash-safe outbound queue, RFC 5322 MIME
// construction, sender-policy enforcement, undo-send window, SMTP submission,
// and IMAP Sent-folder APPEND without silent From: fallbacks.
package sender

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/aaronl1011/letterbox/internal/mail/mimeparse"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"net/textproto"
	"strings"
	"time"
)

// OutgoingMessage contains the normalized fields for building an RFC 5322 MIME message.
type OutgoingMessage struct {
	MessageID  string
	Date       time.Time
	From       string
	FromName   string
	To         []string
	Cc         []string
	Subject    string
	InReplyTo  string
	References string
	BodyText   string
	Bcc        []string // envelope only
	Files      []File
}

type File struct {
	Name, Type string
	Data       []byte
}

// ParseAddressList parses a comma- or semicolon-separated address header into normalized
// lowercase email addresses, rejecting control characters / CRLF injection.
func ParseAddressList(raw string) ([]string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	if strings.ContainsAny(raw, "\r\n") {
		return nil, errors.New("address contains invalid newline")
	}
	// Allow semicolons as separators since users frequently paste them.
	normalized := strings.ReplaceAll(raw, ";", ",")
	parsed, err := mail.ParseAddressList(normalized)
	if err != nil {
		return nil, fmt.Errorf("invalid email address list: %w", err)
	}
	seen := make(map[string]struct{}, len(parsed))
	out := make([]string, 0, len(parsed))
	for _, a := range parsed {
		addr := strings.ToLower(strings.TrimSpace(a.Address))
		if addr == "" || !strings.Contains(addr, "@") || strings.ContainsAny(addr, "\r\n <>") {
			return nil, fmt.Errorf("invalid email address %q", a.Address)
		}
		if _, dup := seen[addr]; dup {
			continue
		}
		seen[addr] = struct{}{}
		out = append(out, addr)
	}
	return out, nil
}

// GenerateMessageID returns a fresh RFC 5322 Message-ID using fromAddr's domain.
func GenerateMessageID(fromAddr string) string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	domain := "letterbox.local"
	if at := strings.LastIndex(fromAddr, "@"); at > 0 && at+1 < len(fromAddr) {
		d := sanitizeHeaderValue(strings.ToLower(strings.TrimSpace(fromAddr[at+1:])))
		if d != "" && !strings.ContainsAny(d, " <>@") {
			domain = d
		}
	}
	return fmt.Sprintf("<lb.%d.%s@%s>", time.Now().UTC().Unix(), hex.EncodeToString(b[:]), domain)
}

// BuildMIME encodes msg into a frozen RFC 5322 UTF-8 text/plain MIME payload with CRLF line endings.
// Bcc recipients are intentionally excluded from the MIME headers.
func BuildMIME(msg OutgoingMessage) ([]byte, error) {
	from := sanitizeHeaderValue(strings.ToLower(strings.TrimSpace(msg.From)))
	if from == "" || !strings.Contains(from, "@") {
		return nil, errors.New("sender: missing valid From address")
	}
	if len(msg.To) == 0 && len(msg.Cc) == 0 && len(msg.Bcc) == 0 {
		return nil, errors.New("sender: at least one recipient is required")
	}
	date := msg.Date
	if date.IsZero() {
		date = time.Now().UTC()
	}
	msgID := sanitizeHeaderValue(msg.MessageID)
	if msgID == "" {
		msgID = GenerateMessageID(from)
	}

	var buf bytes.Buffer
	writeHeader := func(k, v string) {
		buf.WriteString(k)
		buf.WriteString(": ")
		buf.WriteString(v)
		buf.WriteString("\r\n")
	}

	fromHeader := (&mail.Address{Name: sanitizeHeaderValue(msg.FromName), Address: from}).String()
	writeHeader("Date", date.UTC().Format(time.RFC1123Z))
	writeHeader("From", fromHeader)
	if len(msg.To) > 0 {
		writeHeader("To", strings.Join(msg.To, ", "))
	}
	if len(msg.Cc) > 0 {
		writeHeader("Cc", strings.Join(msg.Cc, ", "))
	}
	writeHeader("Subject", mime.QEncoding.Encode("utf-8", sanitizeHeaderValue(msg.Subject)))
	writeHeader("Message-ID", msgID)
	if irt := sanitizeHeaderValue(msg.InReplyTo); irt != "" {
		writeHeader("In-Reply-To", irt)
	}
	if refs := sanitizeHeaderValue(msg.References); refs != "" {
		writeHeader("References", refs)
	}
	writeHeader("MIME-Version", "1.0")
	var mixed *multipart.Writer
	const plain = `text/plain; charset="utf-8"`
	if len(msg.Files) > 0 {
		mixed = multipart.NewWriter(&buf)
		writeHeader("Content-Type", mime.FormatMediaType("multipart/mixed", map[string]string{"boundary": mixed.Boundary()}))
	} else {
		writeHeader("Content-Type", plain)
		writeHeader("Content-Transfer-Encoding", "quoted-printable")
	}
	buf.WriteString("\r\n")

	// Normalize body line endings to CRLF before quoted-printable encoding.
	body := strings.ReplaceAll(msg.BodyText, "\r\n", "\n")
	body = strings.ReplaceAll(body, "\r", "\n")
	body = strings.ReplaceAll(body, "\n", "\r\n")

	var bodyPart bytes.Buffer
	qp := quotedprintable.NewWriter(&bodyPart)
	if _, err := qp.Write([]byte(body)); err != nil {
		return nil, err
	}
	if err := qp.Close(); err != nil {
		return nil, err
	}
	if mixed == nil {
		buf.Write(bodyPart.Bytes())
	} else {
		part, err := mixed.CreatePart(textproto.MIMEHeader{"Content-Type": {plain}, "Content-Transfer-Encoding": {"quoted-printable"}})
		if err != nil {
			return nil, err
		}
		if _, err = part.Write(bodyPart.Bytes()); err != nil {
			return nil, err
		}
		for _, file := range msg.Files {
			ct, _, err := mime.ParseMediaType(file.Type)
			if err != nil || !strings.Contains(ct, "/") {
				ct = "application/octet-stream"
			}
			name := sanitizeHeaderValue(file.Name)
			part, err = mixed.CreatePart(textproto.MIMEHeader{"Content-Type": {ct}, "Content-Disposition": {mime.FormatMediaType("attachment", map[string]string{"filename": name})}, "Content-Transfer-Encoding": {"base64"}})
			if err != nil {
				return nil, err
			}
			// RFC 2045: 57 bytes encode to exactly 76 columns.
			for data := file.Data; len(data) > 0; {
				n := min(57, len(data))
				if _, err = fmt.Fprint(part, base64.StdEncoding.EncodeToString(data[:n]), "\r\n"); err != nil {
					return nil, err
				}
				data = data[n:]
			}
		}
		if err = mixed.Close(); err != nil {
			return nil, err
		}
	}
	if !bytes.HasSuffix(buf.Bytes(), []byte("\r\n")) {
		buf.WriteString("\r\n")
	}
	if buf.Len() > mimeparse.MaxRawBytes {
		return nil, errors.New("message exceeds 25 MiB after encoding; remove a file or shorten the message")
	}
	return buf.Bytes(), nil
}

func sanitizeHeaderValue(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.TrimSpace(s)
}
