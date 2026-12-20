// Package email is the outgoing-mail battery. It replaces the kernel's Mailer:
//
//	APP_SMTP_URL set     deliver over SMTP (smtp://user:pass@host:587 uses STARTTLS,
//	                     smtps://…:465 implicit TLS)
//	dev/test, no SMTP    capture into a mailbox you can read at /_dev/mail
//	prod, no SMTP        log a warning per message (the kernel default)
//
// APP_MAIL_FROM sets the sender (default "noreply@<public host>").
//
// Remove it by deleting this folder and its line in internal/app/app.go.
package email

import (
	"context"
	"fmt"
	"net/mail"
	"net/url"

	"github.com/aaronl1011/letterbox/internal/platform/kernel"
)

// Module installs the mailer.
func Module() kernel.Module {
	return kernel.ModuleFunc{ID: "email", Fn: func(k *kernel.Kernel) error {
		from, err := mail.ParseAddress(k.Config.Get("APP_MAIL_FROM", "noreply@"+k.Config.PublicURL.Hostname()))
		if err != nil {
			return fmt.Errorf("APP_MAIL_FROM: %w", err)
		}
		if raw := k.Config.Get("APP_SMTP_URL", ""); raw != "" {
			u, err := url.Parse(raw)
			if err != nil || (u.Scheme != "smtp" && u.Scheme != "smtps") || u.Hostname() == "" {
				return fmt.Errorf("APP_SMTP_URL: want smtp://user:pass@host:port or smtps://…, got %q", raw)
			}
			k.Mailer = &SMTP{URL: u, From: *from}
			return nil
		}
		if k.Config.Dev() || k.Config.Env == "test" {
			box := NewMailbox(100)
			k.Mailer = box
			box.mount(k)
			k.OnStart(func(context.Context) error {
				if !k.Bus.Clustered() {
					return nil
				}
				return box.Share(k.Bus.Conn)
			})
			return nil
		}
		k.Log.Warn("email: APP_SMTP_URL is not set; mail is logged, not sent")
		return nil
	}}
}
