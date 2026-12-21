//go:build e2e

package e2e

import (
	"testing"
	"time"

	"github.com/go-rod/rod/lib/proto"

	"github.com/aaronl1011/letterbox/internal/mail/accounts"
	"github.com/aaronl1011/letterbox/internal/mail/addresses"
	"github.com/aaronl1011/letterbox/internal/mail/storage"
	"github.com/aaronl1011/letterbox/internal/mail/webmail"
	"github.com/aaronl1011/letterbox/internal/modules/auth"
	"github.com/aaronl1011/letterbox/internal/modules/auth/authtest"
	"github.com/aaronl1011/letterbox/internal/modules/email"
	"github.com/aaronl1011/letterbox/internal/platform/kerneltest"
)

func composeMailbox(t *testing.T) (*Page, *webmail.Service, string, accounts.Account) {
	t.Helper()
	var mail *webmail.Service
	h := kerneltest.Start(t, email.Module(), auth.Module(), webmail.Module(&mail))
	a := App{Harness: h, browser: sharedBrowser(t)}
	p := a.Visitor(t)
	owner := authtest.SignIn(t, p.HTTP, "owner@example.com")
	p.syncCookies()
	mail.SetTestTransport(nil, time.Hour)
	ctx := t.Context()
	acct, err := mail.Accounts().Create(ctx, owner, accounts.CreateInput{PrimaryEmail: "mail@example.com", Password: "test", IMAPHost: "imap.example.com", IMAPPort: 993, SMTPHost: "smtp.example.com", SMTPPort: 465}, accounts.ProbeResult{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = mail.Store().UpsertCachedMessage(ctx, storage.CachedMessage{LocalMsgID: "original", OwnerID: owner, AccountID: acct.ID, View: "inbox", SenderEmail: "shop@example.org", DeliveredTo: acct.PrimaryEmail, Subject: "Estimate", BodyText: "Hello there", ToHeader: "mail@example.com, lee@example.org", CcHeader: "lee@example.org, clara@example.org", ReplyToHeader: "support@example.org", ReceivedAt: "2026-04-18T10:14:00Z"})
	if err != nil {
		t.Fatal(err)
	}
	return p, mail, owner, acct
}

func TestComposeReplyAll(t *testing.T) {
	p, mail, owner, _ := composeMailbox(t)
	ctx := t.Context()
	p.MustSetViewport(1350, 900, 1, false)
	p.Goto("/?m=original")
	p.Click("#replyAllButton")
	p.Wait("reply all", func() bool { return p.Count("#replyText") == 1 })
	if !p.JS(`()=>document.querySelector('#composeTo').value==='support@example.org, lee@example.org' && document.querySelector('#composeCc').value==='clara@example.org'`).Bool() {
		t.Fatal("wrong reply recipients")
	}
	p.MustElement("#replyText").MustInput("See attached.")
	p.JS(`()=>{const dt=new DataTransfer();dt.items.add(new File(['%PDF-1.4 test'],'estimate.pdf',{type:'application/pdf'}));document.querySelector('#replyText').dispatchEvent(new DragEvent('drop',{bubbles:true,dataTransfer:dt}))}`)
	p.Wait("attachment saved", func() bool { return p.Count(".lb-file input[type=hidden]") == 1 && p.Count("[data-saved]") == 1 })
	p.Shot("reply")
	p.Click("[data-editor-close]")
	p.Wait("editor closes in place", func() bool { return p.Count("#replyBox") == 0 })
	p.Click("#replyAllButton")
	p.Wait("restored editor", func() bool { return p.Count(".lb-file input[type=hidden]") == 1 })
	p.JS(`()=>{const f=document.querySelector('#replyBox');f.elements.confirm_from.checked=true;const body=f.elements.body_text;body.focus();body.dispatchEvent(new KeyboardEvent('keydown',{key:'Enter',ctrlKey:true,bubbles:true,cancelable:true}))}`)
	p.Wait("inline send", func() bool { return p.Count("#replyBox") == 0 && p.Count("#outboundBarSlot .lb-outbound-queued") == 1 })
	ops, err := mail.Store().ListActiveOutbound(ctx, owner)
	if err != nil || len(ops) != 1 {
		t.Fatalf("queued %d sends: %v", len(ops), err)
	}
	p.Click("#outboundBarSlot .lb-outbound-queued button")
	p.Wait("undo opens restored draft", func() bool { return p.Count("#composeBox .lb-file") == 1 })
	p.MustSetViewport(320, 700, 1, true)
	p.Shot("mobile")
	if !p.JS(`()=>document.documentElement.scrollWidth<=innerWidth && document.querySelector('[data-send]').getBoundingClientRect().right<=innerWidth`).Bool() {
		t.Fatal("editor overflow at 320px")
	}
	p.Click("[name=confirm_from]")
	p.MustElement("[data-send]").MustClick()
	p.Wait("resend returns to the original mailbox", func() bool {
		return p.Count("#outboundBarSlot .lb-outbound-queued") == 1 && p.Count("#composeBox") == 0
	})
}

func TestComposeConflictAndKeyboard(t *testing.T) {
	p, mail, owner, acct := composeMailbox(t)
	ctx := t.Context()
	areas, err := mail.Addresses().EnsureDefaultAreas(ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	rule, err := mail.Addresses().UpsertRule(ctx, addresses.Rule{OwnerID: owner, AccountID: acct.ID, Pattern: "team@example.com", AreaID: areas[0].ID, SendPolicy: addresses.SendViaMailbox, Signature: "The team"})
	if err != nil {
		t.Fatal(err)
	}
	if err := mail.Store().SetAreaFrom(ctx, owner, areas[0].ID, rule.ID); err != nil {
		t.Fatal(err)
	}
	p.Goto("/compose?forward=original&area=" + areas[0].ID)
	if !p.JS(`()=>{const e=document.querySelector('#composeBox').elements;return e.from_address.value==='team@example.com' && e.signature.value==='The team' && e.subject.value==='Fwd: Estimate' && !e.to.value && !e.in_reply_to.value && e.quote.value.includes('Hello there')}`).Bool() {
		t.Fatal("wrong Area identity or forward contents")
	}
	p.MustElement("#composeTo").MustInput("sho")
	p.Wait("recent sender", func() bool { return p.Count("#toOptions [role=option]") == 1 })
	p.JS(`()=>{const input=document.querySelector('#composeTo');for(const key of ['ArrowDown','Enter'])input.dispatchEvent(new KeyboardEvent('keydown',{key,bubbles:true,cancelable:true}))}`)
	p.Wait("saved recipient", func() bool {
		return p.Count("[data-saved]") == 1 && p.JS(`()=>document.querySelector('#composeTo').value.startsWith('shop@example.org')`).Bool()
	})
	id := p.JS(`()=>document.querySelector('[name=draft_id]').value`).Str()
	q := p.NewTab().Goto("/compose?draft=" + id)
	p.MustElement("[name=body_text]").MustInput("first tab")
	p.Wait("first tab saved", func() bool { return p.Count("[data-saved]") == 1 })
	q.MustElement("[name=body_text]").MustInput("second tab")
	q.Wait("conflict", func() bool { return q.Count("[data-reload]") == 1 })
	q.MustElement("[name=copy]").MustClick()
	q.Wait("copy saved", func() bool {
		return q.Count("[data-saved]") == 1 && q.JS(`()=>document.querySelector('[name=draft_id]').value`).Str() != id
	})
	drafts, err := mail.Store().ListDrafts(ctx, owner)
	if err != nil || len(drafts) != 2 || drafts[0].BodyText != "second tab" || drafts[1].BodyText != "first tab" {
		t.Fatalf("conflict lost text: %+v %v", drafts, err)
	}
	q.JS(`()=>{const dt=new DataTransfer();dt.items.add(new File([new Uint8Array(16*1024*1024)],'oversize.pdf'));document.querySelector('[name=body_text]').dispatchEvent(new DragEvent('drop',{bubbles:true,dataTransfer:dt}))}`)
	if q.Count("[data-send]:disabled") != 1 || !q.Has("oversize.pdf exceeds") {
		t.Fatal("oversized file didn't block send")
	}
	q.MustElement("[data-pending] button:last-child").MustClick()
	if q.Count("[data-send]:disabled") != 0 || q.JS(`()=>document.querySelector('[name=body_text]').value`).Str() != "second tab" {
		t.Fatal("removing failed file lost edits")
	}
}

func TestComposeRemembersSentContacts(t *testing.T) {
	p, mail, owner, acct := composeMailbox(t)
	_, err := mail.Store().UpsertCachedMessage(t.Context(), storage.CachedMessage{OwnerID: owner, AccountID: acct.ID, LocalMsgID: "previous", View: "sent", IsSent: true, ToHeader: `"Chen, Maya" <work42@example.org>`, CcHeader: "Leo <club@example.net>"})
	if err != nil {
		t.Fatal(err)
	}
	p.Goto("/compose")
	p.Wait("recent Sent contacts offered before typing", func() bool { return p.Count("#toOptions [data-email]") == 2 })
	p.MustElement("#composeTo").MustInput("maya")
	p.Wait("matched by display name", func() bool { return p.Count("#toOptions [data-email]") == 1 })
	p.Click("#toOptions [role=option]")
	p.MustElement("#composeTo").MustInput("leo")
	p.Wait("second recipient", func() bool { return p.Count(`#toOptions [data-email="club@example.net"]`) == 1 })
	p.Click("#toOptions [role=option]")
	p.Wait("both contacts in saved draft", func() bool {
		return p.Count("[data-saved]") == 1 && p.JS(`()=>document.querySelector('#composeTo').value==='"Chen, Maya" <work42@example.org>, "Leo" <club@example.net>, '`).Bool()
	})
	p.Click(`[data-reveal="cc"]`)
	p.MustElement("#composeCc").MustInput("sho")
	p.Wait("incoming correspondent in Cc", func() bool { return p.Count(`#ccOptions [data-email="shop@example.org"]`) == 1 })
}

func TestComposeNativeDraft(t *testing.T) {
	p, mail, owner, _ := composeMailbox(t)
	if err := (proto.EmulationSetScriptExecutionDisabled{Value: true}).Call(p); err != nil {
		t.Fatal(err)
	}
	p.Goto("/compose")
	p.Click("#composeTo").Type("unfinished@")
	p.Click("[name=body_text]").Type("native editor")
	p.Click("[data-save]")
	p.Wait("native draft saved", func() bool { return p.Count("#composeBox") == 0 })
	drafts, err := mail.Store().ListDrafts(t.Context(), owner)
	if err != nil || len(drafts) != 1 || drafts[0].Editor.To != "unfinished@" || drafts[0].BodyText != "native editor" {
		t.Fatalf("native draft: %+v %v", drafts, err)
	}
}
