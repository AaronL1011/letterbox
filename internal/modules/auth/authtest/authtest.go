// Package authtest signs test clients in through the real magic-link flow, so
// end-to-end tests can play several users:
//
//	h := kerneltest.Start(t, app.Modules()...)
//	alice := h.NewClient()
//	aliceID := authtest.SignIn(t, alice, "alice@example.com")
//
// It needs the email battery's dev mailbox (APP_ENV=test, which kerneltest sets).
package authtest

import (
	"net/http"
	"net/url"
	"regexp"
	"testing"
	"time"

	"github.com/aaronl1011/letterbox/internal/modules/auth"
	"github.com/aaronl1011/letterbox/internal/modules/auth/store"
	"github.com/aaronl1011/letterbox/internal/modules/email"
	"github.com/aaronl1011/letterbox/internal/platform/kerneltest"
)

var linkRe = regexp.MustCompile(`https?://\S+?/auth/magic\?t=[A-Za-z0-9_-]+`)

// SignIn signs c in as email (registering the user on first use) and returns the
// user's actor ID.
func SignIn(t testing.TB, c *kerneltest.Client, addr string) string {
	t.Helper()
	link := MagicLink(t, c, addr)
	u, err := url.Parse(link)
	if err != nil {
		t.Fatal(err)
	}
	resp := c.Post(t, "/auth/magic/confirm", url.Values{"t": {u.Query().Get("t")}})
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("magic link confirm: %d", resp.StatusCode)
	}
	row, err := store.New(c.H.K.DB.R).GetUserByEmail(t.Context(), auth.NormalizeEmail(addr))
	if err != nil {
		t.Fatalf("signed in, but no user %s: %v", addr, err)
	}
	return row.ID.String()
}

// MagicLink requests a sign-in link for addr and returns it from the mailbox.
func MagicLink(t testing.TB, c *kerneltest.Client, addr string) string {
	t.Helper()
	resp := c.Post(t, "/auth/magic", url.Values{"email": {addr}})
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("request magic link: %d", resp.StatusCode)
	}
	msg := Mail(t, c.H, auth.NormalizeEmail(addr), "auth.magic_link")
	link := linkRe.FindString(msg.Text)
	if link == "" {
		t.Fatalf("no link in %q", msg.Text)
	}
	return link
}

// Mail waits for the newest message to addr with tag (any tag if ""), sent by a
// request or a reactor, and returns it.
func Mail(t testing.TB, h *kerneltest.Harness, addr, tag string) email.Captured {
	t.Helper()
	box, ok := h.K.Mailer.(*email.Mailbox)
	if !ok {
		t.Fatalf("mailer is %T, want the dev mailbox (install email.Module)", h.K.Mailer)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		for _, m := range box.Messages(addr) {
			if tag == "" || m.Tag == tag {
				return m
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no %q mail to %s", tag, addr)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
