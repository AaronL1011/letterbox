//go:build e2e

package e2e

import (
	"testing"

	"github.com/aaronl1011/letterbox/internal/mail/accounts"
	"github.com/aaronl1011/letterbox/internal/mail/storage"
	"github.com/aaronl1011/letterbox/internal/mail/webmail"
	"github.com/aaronl1011/letterbox/internal/modules/auth"
	"github.com/aaronl1011/letterbox/internal/modules/auth/authtest"
	"github.com/aaronl1011/letterbox/internal/modules/email"
	"github.com/aaronl1011/letterbox/internal/platform/kerneltest"
)

func TestSenderIdentity(t *testing.T) {
	var mail *webmail.Service
	h := kerneltest.Start(t, email.Module(), auth.Module(), webmail.Module(&mail))
	a := App{Harness: h, browser: sharedBrowser(t)}
	p := a.Visitor(t)
	owner := authtest.SignIn(t, p.HTTP, "owner@example.com")
	p.syncCookies()
	acct, err := mail.Accounts().Create(t.Context(), owner, accounts.CreateInput{
		PrimaryEmail: "mail@example.com", Name: "Private mailbox", Password: "test",
		IMAPHost: "imap.example.com", IMAPPort: 993, SMTPHost: "smtp.example.com", SMTPPort: 465,
	}, accounts.ProbeResult{})
	if err != nil {
		t.Fatal(err)
	}
	p.Goto("/account")
	p.MustElement("#defaultSenderName").MustInput("Alex Smith")
	p.Click("#sender-name button")
	p.Wait("sender name saved", func() bool { return p.Has("Saved.") })
	p.Goto("/").Click("#addressesButton").Click("#addAddressButton")
	p.MustElement("#addrName").MustInput("Private label")
	p.MustElement("#addrEmail").MustInput("*@studio.example.com")
	p.MustElement("#addrSenderName").MustInput("Studio & Co.")
	p.Shot("editor")
	p.Click("#addressForm button[type=submit]")
	p.Wait("address saved", func() bool { return p.Count(`[data-addr-sender-name="Studio & Co."]`) > 0 })
	p.Goto("/compose")
	if !p.Has("Alex Smith <mail@example.com>") {
		t.Fatal("wrong default From preview")
	}
	p.MustElement("#composeFrom").MustSelectAllText().MustInput("hello@studio.example.com")
	p.Wait("updated wildcard preview", func() bool { return p.Has("Studio & Co. <hello@studio.example.com>") })
	p.MustElement("#composeTo").MustInput("unfinished@")
	p.Wait("save incomplete recipient", func() bool { return p.Count("[data-saved]") == 1 })
	p.Shot("compose")
	drafts, err := mail.Store().ListDrafts(t.Context(), owner)
	if err != nil || len(drafts) != 1 || drafts[0].Editor.To != "unfinished@" {
		t.Fatalf("draft = %+v, %v", drafts, err)
	}

	_, err = mail.Store().UpsertCachedMessage(t.Context(), storage.CachedMessage{
		LocalMsgID: "hello", OwnerID: owner, AccountID: acct.ID, View: "inbox",
		SenderEmail: "visitor@example.org", DeliveredTo: "hello@studio.example.com", Subject: "Hello",
		ReceivedAt: "2026-04-18T10:14:00Z",
	})
	if err != nil {
		t.Fatal(err)
	}
	p.Goto("/?m=hello&reply=1")
	if got := p.JS(`() => document.querySelector('#replyFrom').selectedOptions[0].text`).Str(); got != "Studio & Co. <hello@studio.example.com>" {
		t.Fatalf("wrong reply identity: %s", got)
	}
	p.Click(".lb-address-button")
	if got := p.JS(`() => document.querySelector('#addrSenderName').value`).Str(); got != "Studio & Co." {
		t.Fatalf("one-off editor lost wildcard sender name: %s", got)
	}
}
