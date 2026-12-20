// Package mail defines outgoing email as a seam. The kernel starts with a Mailer
// that only logs; the email battery installs SMTP delivery and, in development, a
// mailbox you can read at /_dev/mail.
package mail

import (
	"bytes"
	"context"
	"log/slog"

	"github.com/a-h/templ"
)

// Message is one email. HTML is optional; Text is always sent.
type Message struct {
	To      string
	Subject string
	Text    string
	HTML    string
	// Tag names the kind of message ("auth.magic_link"), for logs and the dev mailbox.
	Tag string
}

// Mailer sends email.
type Mailer interface {
	Send(ctx context.Context, m Message) error
}

// Log is a Mailer that records that a message would have been sent, without its
// body (which may hold sign-in links).
type Log struct{ Logger *slog.Logger }

func (l Log) Send(ctx context.Context, m Message) error {
	l.Logger.WarnContext(ctx, "mail not sent: no mailer configured", "to", m.To, "subject", m.Subject, "tag", m.Tag)
	return nil
}

// Render renders a templ component to a string (for email bodies).
func Render(ctx context.Context, c templ.Component) (string, error) {
	var b bytes.Buffer
	if err := c.Render(ctx, &b); err != nil {
		return "", err
	}
	return b.String(), nil
}
