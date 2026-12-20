//go:build e2e

package e2e

import (
	"testing"

	"github.com/aaronl1011/letterbox/internal/mail/live"
	"github.com/aaronl1011/letterbox/internal/mail/storage"
	"github.com/aaronl1011/letterbox/internal/mail/webmail"
	"github.com/aaronl1011/letterbox/internal/modules/auth"
	"github.com/aaronl1011/letterbox/internal/modules/auth/authtest"
	"github.com/aaronl1011/letterbox/internal/modules/email"
	"github.com/aaronl1011/letterbox/internal/platform/kerneltest"
)

func TestLiveMailPreservesReaderAndReply(t *testing.T) {
	var mail *webmail.Service
	h := kerneltest.Start(t, email.Module(), auth.Module(), webmail.Module(&mail))
	a := App{Harness: h, browser: sharedBrowser(t)}
	p := a.Visitor(t)
	owner := authtest.SignIn(t, p.HTTP, "alex@example.com")
	p.syncCookies()
	p.MustSetViewport(1350, 840, 1, false)
	add := func(id, day, view string) {
		t.Helper()
		v, err := mail.Store().UpsertCachedMessage(t.Context(), storage.CachedMessage{
			LocalMsgID: id, OwnerID: owner, AccountID: "personal", View: view,
			SenderEmail: id + "@example.org", DeliveredTo: "alex@example.com",
			Subject: id, BodyText: "hello", ReceivedAt: "2026-04-" + day + "T10:00:00Z", Unread: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := mail.Broker().Publish(live.Signal{OwnerID: owner, Revision: v, Views: []string{view}}); err != nil {
			t.Fatal(err)
		}
	}
	add("opened", "15", "inbox")
	p.Goto("/?m=opened")
	p.MustElement("#reader .lb-body-frame")
	p.JS(`() => { window.openLetter = document.querySelector('#reader iframe') }`)
	add("incoming", "16", "inbox")
	p.Wait("SSE refresh keeps counts, selection and reader in sync", func() bool {
		return p.JS(`() => document.querySelectorAll('#messageList a[data-message]').length === 2 &&
			document.querySelector('#messageList [aria-current="true"]')?.dataset.message === 'opened' &&
			document.querySelector('#reader iframe') === window.openLetter &&
			document.querySelector('#listTotal').innerText === '2 messages' &&
			document.querySelector('#count-inbox').innerText === '2' &&
			document.querySelector('.lb-reader-position').innerText === '2 of 2'`).Bool()
	})
	p.Click("#replyButton")
	p.Wait("reply opens without replacing reader", func() bool {
		return p.JS(`() => !!document.querySelector('#replyBox') && window.openLetter===document.querySelector('#reader iframe')`).Bool()
	})
	p.MustElement("#replyText").MustInput("work in progress")
	add("new", "17", "screening")
	p.Wait("new sender banner", func() bool { return p.JS(`() => !!document.querySelector('#reviewSenders')`).Bool() })
	p.Click("#reviewSenders")
	p.Wait("new sender available for review", func() bool {
		return p.JS(`() => document.querySelector('#requestDialog').open &&
			document.querySelector('#requestDialog').textContent.includes('new@example.org')`).Bool()
	})
	if !p.JS(`() => document.querySelector('#replyText').value === 'work in progress'`).Bool() {
		t.Fatal("live update discarded reply text")
	}
}
