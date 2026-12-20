//go:build e2e

package e2e

import (
	"testing"

	"github.com/go-rod/rod/lib/proto"

	"github.com/aaronl1011/letterbox/internal/app"
	"github.com/aaronl1011/letterbox/internal/mail/storage"
	"github.com/aaronl1011/letterbox/internal/mail/webmail"
	"github.com/aaronl1011/letterbox/internal/modules/auth"
	"github.com/aaronl1011/letterbox/internal/modules/auth/authtest"
	"github.com/aaronl1011/letterbox/internal/modules/email"
	"github.com/aaronl1011/letterbox/internal/platform/kernel"
	"github.com/aaronl1011/letterbox/internal/platform/kerneltest"
)

func TestMailboxTheme(t *testing.T) {
	var mail *webmail.Service
	h := kerneltest.Start(t, kernel.Brand(app.Brand), email.Module(), auth.Module(), webmail.Module(&mail))
	a := App{Harness: h, browser: sharedBrowser(t)}
	p := a.Visitor(t)
	owner := authtest.SignIn(t, p.HTTP, "alex@example.com")
	p.syncCookies()
	for _, view := range []string{"inbox", "reading"} {
		_, err := mail.Store().UpsertCachedMessage(t.Context(), storage.CachedMessage{
			LocalMsgID: view, OwnerID: owner, AccountID: "personal", View: view,
			SenderName: "Maya Chen", SenderEmail: "maya@example.org", DeliveredTo: "alex@example.com",
			Subject: "A weekend at the cabin", Preview: "Friday works for us. See you by the lake!",
			SanitizedHTML: `<p>Hi Alex,</p><p>Friday works for us. See you by the lake!</p><p><a href="https://example.org/">Directions</a></p><blockquote>Shall we meet at six?</blockquote>`,
			Unread:        true, ReceivedAt: "2026-04-18T10:14:00Z",
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	system := func(scheme string) {
		t.Helper()
		if err := (proto.EmulationSetEmulatedMedia{Features: []*proto.EmulationMediaFeature{
			{Name: "prefers-color-scheme", Value: scheme}, {Name: "prefers-reduced-motion", Value: "reduce"},
		}}).Call(p); err != nil {
			t.Fatal(err)
		}
	}
	check := func(choice, scheme string) {
		t.Helper()
		p.Wait(choice+" theme on both reader and message", func() bool {
			return p.JS(`(choice, scheme, light, dark) => {
				const frame = document.querySelector('.lb-body-frame').contentDocument;
				const meta = [...document.querySelectorAll('meta[name="theme-color"]')].find(m => matchMedia(m.media).matches);
				const reader = getComputedStyle(document.querySelector('.lb-reader'));
				const marker = getComputedStyle(document.querySelector('.lb-mail-row'), '::before');
				const paper = scheme === 'dark' ? dark : light;
				const rgb = paper.slice(1).match(/../g).map(hex => parseInt(hex, 16)).join(', ');
				return document.querySelector('.theme-picker select').value === choice &&
					meta.content === paper && reader.backgroundColor === 'rgb(' + rgb + ')' &&
					getComputedStyle(frame.body).backgroundColor === reader.backgroundColor &&
					getComputedStyle(frame.querySelector('a')).color === marker.backgroundColor;
			}`, choice, scheme, app.Brand.Colors.Light, app.Brand.Colors.Dark).Bool()
		})
	}
	const picker = ".theme-picker select"
	p.MustSetViewport(1350, 840, 1, false)
	system("light")
	p.Goto("/")
	check("system", "light")
	p.MustElement(picker).MustSelect("Dark")
	check("dark", "dark")
	p.Shot("inbox")
	p.Goto("/?view=reading")
	check("dark", "dark")
	p.Shot("reading")

	// Another tab can change the theme without disturbing the open letter.
	system("dark")
	p.JS(`() => { window.openLetter = document.querySelector('.lb-body-frame').contentDocument }`)
	account := p.NewTab().Goto("/account")
	account.MustElement(picker).MustSelect("Light")
	check("light", "light")
	if !p.JS(`() => window.openLetter === document.querySelector('.lb-body-frame').contentDocument`).Bool() {
		t.Fatal("switching theme reloaded the message")
	}
	p.MustSetViewport(390, 844, 1, true)
	p.Click("#mobileMenu")
	p.MustElement(picker).MustSelect("System")
	check("system", "dark")
	p.Shot("mobile")
	system("light")
	check("system", "light")
}
