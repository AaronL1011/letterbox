package sender_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aaronl1011/letterbox/internal/mail/accounts"
	"github.com/aaronl1011/letterbox/internal/mail/addresses"
	"github.com/aaronl1011/letterbox/internal/mail/sender"
	"github.com/aaronl1011/letterbox/internal/mail/storage"
)

type stubTester struct{}

func (stubTester) Test(_ context.Context, _ accounts.Account, _ string) (accounts.ProbeResult, error) {
	return accounts.ProbeResult{SupportsIDLE: true, SupportsMOVE: true, ArchiveMailbox: "Archive", SentMailbox: "Sent"}, nil
}

type fakeTransport struct {
	mu       sync.Mutex
	smtpErr  error
	sentFrom []string
	sentRcpt [][]string
	sentUser []string
	sentRaw  [][]byte
	appended [][]byte
}

func (f *fakeTransport) SendSMTP(_ context.Context, cfg sender.SMTPConfig, from string, recipients []string, rawMIME []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sentFrom = append(f.sentFrom, from)
	f.sentRcpt = append(f.sentRcpt, append([]string(nil), recipients...))
	f.sentUser = append(f.sentUser, cfg.Username)
	f.sentRaw = append(f.sentRaw, append([]byte(nil), rawMIME...))
	return f.smtpErr
}

func (f *fakeTransport) AppendSent(_ context.Context, _ accounts.Account, _ string, rawMIME []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.appended = append(f.appended, append([]byte(nil), rawMIME...))
	return nil
}

func setupSenderHarness(t *testing.T) (*storage.Store, *accounts.Store, *addresses.Store, *sender.Manager, *fakeTransport, string, accounts.Account) {
	t.Helper()
	ctx := context.Background()
	st, err := storage.Open(ctx, t.TempDir(), []byte("01234567890123456789012345678901"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	addrs := addresses.NewStore(st)
	accts := accounts.NewStore(st, addrs)
	ownerID := "owner-1"

	areas, err := addrs.EnsureDefaultAreas(ctx, ownerID)
	if err != nil {
		t.Fatal(err)
	}
	probe, _ := (stubTester{}).Test(ctx, accounts.Account{}, "")
	acct, err := accts.Create(ctx, ownerID, accounts.CreateInput{
		PrimaryEmail:   "mail@aaronlewis.online",
		Password:       "pw-secret",
		IMAPHost:       "imap.migadu.com",
		IMAPPort:       993,
		IMAPTLS:        "tls",
		SMTPHost:       "smtp.migadu.com",
		SMTPPort:       465,
		SMTPTLS:        "tls",
		AppendSent:     true,
		ArchiveMailbox: "Archive",
		SentMailbox:    "Sent",
		AreaID:         areas[0].ID,
	}, probe)
	if err != nil {
		t.Fatal(err)
	}

	// Add wildcard subdomain rule (can send via mailbox) and receive-only read@ rule.
	if _, err := addrs.UpsertRule(ctx, addresses.Rule{
		OwnerID:            ownerID,
		AccountID:          acct.ID,
		Pattern:            "*@mail.aaronlewis.online",
		FriendlyName:       "Mail subdomain",
		AreaID:             areas[0].ID,
		DefaultDestination: addresses.DestInbox,
		SendPolicy:         addresses.SendViaMailbox,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := addrs.UpsertRule(ctx, addresses.Rule{
		OwnerID:            ownerID,
		AccountID:          acct.ID,
		Pattern:            "read@aaronlewis.online",
		FriendlyName:       "Reading",
		AreaID:             areas[0].ID,
		DefaultDestination: addresses.DestReading,
		SendPolicy:         addresses.SendDisabled,
	}); err != nil {
		t.Fatal(err)
	}

	tr := &fakeTransport{}
	mgr := sender.NewManager(st, accts, addrs, nil, nil)
	mgr.Transport = tr
	return st, accts, addrs, mgr, tr, ownerID, acct
}

func TestSenderWildcardSendAndAppendSent(t *testing.T) {
	ctx := context.Background()
	st, _, _, mgr, tr, ownerID, acct := setupSenderHarness(t)
	mgr.UndoWindow = 0

	var onSentCalled bool
	mgr.OnSent = func(o, a string) {
		if o == ownerID && a == acct.ID {
			onSentCalled = true
		}
	}

	op, err := mgr.QueueSend(ctx, ownerID, sender.SendInput{
		FromAddress: "airbnb@mail.aaronlewis.online",
		ToRaw:       "Host <host@example.org>",
		CcRaw:       "partner@example.org",
		BccRaw:      "secret@example.org",
		Subject:     "Re: Cabin check-in",
		BodyText:    "See you Friday afternoon!",
		InReplyTo:   "<orig@example.org>",
	})
	if err != nil {
		t.Fatalf("QueueSend: %v", err)
	}

	did, err := mgr.ProcessDueOnce(ctx)
	if err != nil || !did {
		t.Fatalf("ProcessDueOnce did=%v err=%v", did, err)
	}

	got, err := st.GetOutbound(ctx, ownerID, op.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "sent" || got.SentAppendState != "done" {
		t.Fatalf("unexpected outbound status: %+v", got)
	}
	if !onSentCalled {
		t.Fatal("expected OnSent callback to fire")
	}

	if len(tr.sentFrom) != 1 || tr.sentFrom[0] != "airbnb@mail.aaronlewis.online" {
		t.Fatalf("sentFrom = %v, want [airbnb@mail.aaronlewis.online]", tr.sentFrom)
	}
	if tr.sentUser[0] != "mail@aaronlewis.online" {
		t.Fatalf("SMTP auth username = %q, want parent mailbox mail@aaronlewis.online", tr.sentUser[0])
	}
	if len(tr.sentRcpt[0]) != 3 {
		t.Fatalf("RCPT TO should include To+Cc+Bcc, got %v", tr.sentRcpt[0])
	}
	rawStr := string(tr.sentRaw[0])
	if strings.Contains(rawStr, "secret@example.org") {
		t.Fatalf("Bcc leaked into MIME headers:\n%s", rawStr)
	}
	if !strings.Contains(rawStr, "In-Reply-To: <orig@example.org>") {
		t.Fatalf("missing In-Reply-To header:\n%s", rawStr)
	}
	if len(tr.appended) != 1 {
		t.Fatalf("expected 1 Sent IMAP APPEND, got %d", len(tr.appended))
	}
}

func TestSenderUndoRestoresDraftBeforeSubmission(t *testing.T) {
	ctx := context.Background()
	st, _, _, mgr, tr, ownerID, _ := setupSenderHarness(t)
	mgr.UndoWindow = 30 * time.Second

	op, err := mgr.QueueSend(ctx, ownerID, sender.SendInput{
		DraftID:     "drf-keep",
		FromAddress: "mail@aaronlewis.online",
		ToRaw:       "friend@example.org",
		BccRaw:      "hidden@example.org",
		Subject:     "Wait a second",
		BodyText:    "Hold on, forgot the attachment!",
	})
	if err != nil {
		t.Fatal(err)
	}

	// ProcessDueOnce must NOT send while inside the undo window.
	if did, err := mgr.ProcessDueOnce(ctx); err != nil || did {
		t.Fatalf("should not send during undo window: did=%v err=%v", did, err)
	}

	draft, cancelled, err := mgr.Cancel(ctx, ownerID, op.ID)
	if err != nil || !cancelled {
		t.Fatalf("Cancel: cancelled=%v err=%v", cancelled, err)
	}
	if draft.ID != "drf-keep" || !strings.Contains(draft.BodyText, "forgot the attachment") || !strings.Contains(draft.BccJSON, "hidden@example.org") {
		t.Fatalf("restored draft mismatch: %+v", draft)
	}
	persisted, err := st.GetDraft(ctx, ownerID, "drf-keep")
	if err != nil || persisted.Subject != "Wait a second" {
		t.Fatalf("draft not persisted on undo: %+v err=%v", persisted, err)
	}
	if len(tr.sentFrom) != 0 {
		t.Fatalf("SMTP must never run after Undo, got %v", tr.sentFrom)
	}
}

func TestSenderRejectsReceiveOnlyAndNeverSilentlyFallsBackOnSMTP553(t *testing.T) {
	ctx := context.Background()
	st, _, _, mgr, tr, ownerID, _ := setupSenderHarness(t)
	mgr.UndoWindow = 0

	// 1. Receive-only address rejected before queueing.
	if _, err := mgr.QueueSend(ctx, ownerID, sender.SendInput{
		FromAddress: "read@aaronlewis.online",
		ToRaw:       "editor@example.org",
		Subject:     "Reply",
		BodyText:    "Hi",
	}); err == nil || !strings.Contains(err.Error(), "receive-only") {
		t.Fatalf("expected receive-only refusal, got %v", err)
	}

	// 2. SMTP 553 rejection marks failed with exact error, NEVER retries with primary email, and restores draft.
	tr.smtpErr = errors.New("553 5.7.1 Sender address rejected: not owned by user")
	op, err := mgr.QueueSend(ctx, ownerID, sender.SendInput{
		DraftID:     "drf-553",
		FromAddress: "airbnb@mail.aaronlewis.online",
		ToRaw:       "host@example.org",
		Subject:     "Booking",
		BodyText:    "Important message text",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.ProcessDueOnce(ctx); err != nil {
		t.Fatal(err)
	}

	got, err := st.GetOutbound(ctx, ownerID, op.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "failed" || !strings.Contains(got.LastError, "553 5.7.1") {
		t.Fatalf("expected failed with exact SMTP error, got %+v", got)
	}
	if len(tr.sentFrom) != 1 || tr.sentFrom[0] != "airbnb@mail.aaronlewis.online" {
		t.Fatalf("must never silently retry with fallback From; sentFrom=%v", tr.sentFrom)
	}
	draft, err := st.GetDraft(ctx, ownerID, "drf-553")
	if err != nil || !strings.Contains(draft.BodyText, "Important message text") {
		t.Fatalf("draft must be restored on SMTP failure: %+v err=%v", draft, err)
	}
}
