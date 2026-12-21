package syncer

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/aaronl1011/letterbox/internal/mail/accounts"
	"github.com/aaronl1011/letterbox/internal/mail/addresses"
	"github.com/aaronl1011/letterbox/internal/mail/storage"
)

type mailboxFixture struct {
	t                    *testing.T
	mgr                  *Manager
	acct                 accounts.Account
	rule                 addresses.Rule
	session              *fakeSession
	inbox, archive, sent *fakeMailbox
	id                   string
}

func testLetter(uid uint32, id string) RemoteMessage {
	return RemoteMessage{UID: uid, Raw: []byte(fmt.Sprintf("Delivered-To: mail@example.com\r\nFrom: mail@example.com\r\nTo: read@example.com\r\nMessage-ID: <%s@example.com>\r\nSubject: %s\r\n\r\nbody", id, id))}
}

func newMailboxFixture(t *testing.T) *mailboxFixture {
	t.Helper()
	f := &mailboxFixture{t: t}
	ctx := t.Context()
	st, err := storage.Open(ctx, t.TempDir(), []byte("01234567890123456789012345678901"))
	f.check(err)
	t.Cleanup(func() { _ = st.Close() })
	rules := addresses.NewStore(st)
	accts := accounts.NewStore(st, rules)
	areas, err := rules.EnsureDefaultAreas(ctx, "owner")
	f.check(err)
	f.acct, err = accts.Create(ctx, "owner", accounts.CreateInput{
		PrimaryEmail: "mail@example.com", Password: "test", AreaID: areas[0].ID,
		IMAPHost: "imap.example.com", IMAPPort: 993, SMTPHost: "smtp.example.com", SMTPPort: 465,
		ArchiveMailbox: "Archive", SentMailbox: "Sent",
	}, accounts.ProbeResult{})
	f.check(err)
	f.rule, err = rules.UpsertRule(ctx, addresses.Rule{OwnerID: "owner", AccountID: f.acct.ID, Pattern: "read@example.com", AreaID: areas[0].ID, DefaultDestination: addresses.DestReading})
	f.check(err)
	f.inbox = &fakeMailbox{uidValidity: 10, msgs: map[uint32]RemoteMessage{1: testLetter(1, "original")}}
	f.archive = &fakeMailbox{uidValidity: 20, msgs: map[uint32]RemoteMessage{}}
	f.sent = &fakeMailbox{uidValidity: 30, msgs: map[uint32]RemoteMessage{}}
	f.session = &fakeSession{data: &fakeAccountData{boxes: map[string]*fakeMailbox{"INBOX": f.inbox, "Archive": f.archive, "Sent": f.sent}}}
	f.mgr = NewManager(st, accts, rules, nil, nil, nil)
	t.Cleanup(f.mgr.StopAll)
	f.sync()
	f.id = f.one("reading").LocalMsgID
	return f
}

func (f *mailboxFixture) check(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *mailboxFixture) sync() {
	f.t.Helper()
	_, err := f.mgr.syncWithSession(f.t.Context(), f.acct, f.session)
	f.check(err)
}

func (f *mailboxFixture) one(view string) storage.CachedMessage {
	f.t.Helper()
	ms, err := f.mgr.store.ListMessages(f.t.Context(), "owner", view, "all", "")
	f.check(err)
	if len(ms) != 1 {
		f.t.Fatalf("want one message in %s, got %d", view, len(ms))
	}
	return ms[0]
}

func TestPendingIntentAndUIDGeneration(t *testing.T) {
	t.Run("archive then immediate undo and mark read", func(t *testing.T) {
		f := newMailboxFixture(t)
		f.check(f.mgr.ArchiveMessage(t.Context(), "owner", f.id))
		f.check(f.mgr.MarkUnread(t.Context(), "owner", f.id, false))
		f.check(f.mgr.UnarchiveMessage(t.Context(), "owner", f.id))
		f.sync()
		if len(f.archive.msgs) != 0 || !hasFlag(f.inbox.msgs[1].Flags, `\Seen`) || f.one("reading").LocalMsgID != f.id {
			t.Fatal("undo must supersede only the move, not the flag change")
		}
	})
	t.Run("UID reused by replacement", func(t *testing.T) {
		f := newMailboxFixture(t)
		f.check(f.mgr.MarkUnread(t.Context(), "owner", f.id, false))
		f.inbox.uidValidity++
		f.inbox.msgs[1] = testLetter(1, "replacement")
		f.inbox.msgs[2] = testLetter(2, "original")
		f.sync()
		if len(f.inbox.msgs[1].Flags) != 0 {
			t.Fatal("marked a different message read")
		}
		if _, ok, err := f.mgr.store.NextRemoteRetry(t.Context(), f.acct.ID); err != nil || !ok {
			t.Fatalf("lost retry: %v", err)
		}
		// A newer user intent replaces the stale delayed retry, even after remapping.
		f.check(f.mgr.MarkUnread(t.Context(), "owner", f.id, true))
		f.sync()
		pending, err := f.mgr.store.ListPendingRemoteMutations(t.Context(), f.acct.ID, time.Now().Add(time.Hour))
		f.check(err)
		if len(pending) != 0 || len(f.inbox.msgs[2].Flags) != 0 {
			t.Fatal("stale flag retry survived")
		}
	})
	t.Run("empty replacement generation", func(t *testing.T) {
		f := newMailboxFixture(t)
		f.inbox.uidValidity++
		delete(f.inbox.msgs, 1)
		f.sync()
		ms, err := f.mgr.store.ListMessages(t.Context(), "owner", "reading", "all", "")
		f.check(err)
		if len(ms) != 0 {
			t.Fatal("orphan left after UIDVALIDITY reset")
		}
	})
	t.Run("another client moved the message before flag write", func(t *testing.T) {
		f := newMailboxFixture(t)
		f.check(f.mgr.MarkUnread(t.Context(), "owner", f.id, false))
		f.check(f.session.MoveMessage(t.Context(), "INBOX", 10, 1, "Archive", true))
		f.sync()
		if moved := f.one("archive"); moved.LocalMsgID != f.id || moved.Unread {
			t.Fatal("lost identity or pending flag on remote move")
		}
		if _, pending, err := f.mgr.store.NextRemoteRetry(t.Context(), f.acct.ID); err != nil || !pending {
			t.Fatalf("flag change was silently acknowledged: %v", err)
		}
	})
}

func TestWildcardAfterDeliveryToPrimaryMailbox(t *testing.T) {
	f := newMailboxFixture(t)
	ctx := t.Context()
	// The provider expanded the alias before stamping Delivered-To.
	f.inbox.msgs[2] = RemoteMessage{UID: 2, Raw: []byte("Delivered-To: mail@example.com\r\n" +
		"From: sender@example.org\r\nTo: audiowizard@mail.example.com\r\n" +
		"Message-ID: <wildcard@example.org>\r\nSubject: Test\r\n\r\nbody")}
	f.sync()
	before := f.one("inbox")
	if before.DeliveredTo != f.acct.PrimaryEmail || !before.Unread {
		t.Fatalf("before wildcard: delivered to %q, unread=%v", before.DeliveredTo, before.Unread)
	}

	rule, err := f.mgr.addrs.UpsertRule(ctx, addresses.Rule{
		OwnerID: f.acct.OwnerID, AccountID: f.acct.ID, AreaID: f.rule.AreaID,
		Pattern: "*@mail.example.com", DefaultDestination: addresses.DestInbox,
	})
	f.check(err)
	_, err = f.mgr.ReattributeAccount(ctx, f.acct.OwnerID, f.acct.ID)
	f.check(err)
	after := f.one("inbox")
	if after.LocalMsgID != before.LocalMsgID || !after.Unread || after.MatchedRuleID != rule.ID ||
		after.DeliveredTo != "audiowizard@mail.example.com" || after.AttributionConfidence != addresses.ConfidenceHeaderInferred {
		t.Fatalf("after wildcard: id=%q unread=%v rule=%q recipient=%q confidence=%q",
			after.LocalMsgID, after.Unread, after.MatchedRuleID, after.DeliveredTo, after.AttributionConfidence)
	}
}

func TestDistinctCopiesAndRouting(t *testing.T) {
	f := newMailboxFixture(t)
	f.sent.msgs[7] = testLetter(7, "original")
	f.archive.msgs[8] = testLetter(8, "original")
	f.sync()
	incoming, sent, archived := f.one("reading"), f.one("sent"), f.one("archive")
	if incoming.LocalMsgID != f.id || incoming.IsSent || !sent.IsSent || sent.LocalMsgID == f.id || archived.LocalMsgID == f.id || sent.LocalMsgID == archived.LocalMsgID {
		t.Fatal("shared Message-ID collapsed independent live copies")
	}
	f.check(f.mgr.MarkUnread(t.Context(), "owner", f.id, false))
	f.sync()
	if !hasFlag(f.inbox.msgs[1].Flags, `\Seen`) || len(f.sent.msgs[7].Flags) != 0 || len(f.archive.msgs[8].Flags) != 0 {
		t.Fatal("flag written to wrong copy")
	}
	for _, muted := range []bool{true, false} {
		f.rule.SuppressInbox = muted
		_, err := f.mgr.addrs.UpsertRule(t.Context(), f.rule)
		f.check(err)
		_, err = f.mgr.ReattributeAccount(t.Context(), "owner", f.acct.ID)
		f.check(err)
		m, err := f.mgr.store.GetMessage(t.Context(), "owner", f.id)
		f.check(err)
		if (m.View == "archive") != muted {
			t.Fatalf("mute=%v: view=%s", muted, m.View)
		}
	}
	if f.one("archive").LocalMsgID != archived.LocalMsgID || f.one("reading").LocalMsgID != f.id {
		t.Fatal("rule change lost physical location")
	}
	f.check(f.mgr.store.UpsertSenderDecision(t.Context(), "owner", "read@example.com", "mail@example.com", "inbox"))
	_, err := f.mgr.ReattributeAccount(t.Context(), "owner", f.acct.ID)
	f.check(err)
	if f.one("inbox").LocalMsgID != f.id {
		t.Fatal("address default beat explicit sender decision")
	}
}

type editDuringFetch struct {
	*fakeSession
	edit func()
}

func (s editDuringFetch) FetchMessages(ctx context.Context, uids []uint32) ([]RemoteMessage, error) {
	s.edit()
	return s.fakeSession.FetchMessages(ctx, uids)
}

func TestRuleEditedWhileMessagesAreDownloading(t *testing.T) {
	f := newMailboxFixture(t)
	f.inbox.msgs[2] = testLetter(2, "arriving")
	sess := editDuringFetch{f.session, func() {
		f.rule.DefaultDestination = addresses.DestReceipts
		_, err := f.mgr.addrs.UpsertRule(t.Context(), f.rule)
		f.check(err)
		_, err = f.mgr.ReattributeAccount(t.Context(), "owner", f.acct.ID)
		f.check(err)
	}}
	_, err := f.mgr.syncWithSession(t.Context(), f.acct, sess)
	f.check(err)
	ms, err := f.mgr.store.ListMessages(t.Context(), "owner", "receipts", "all", "")
	f.check(err)
	if len(ms) != 2 {
		t.Fatalf("rule change applied to %d of 2 messages", len(ms))
	}
}

type interruptedFetch struct{ *fakeSession }

func (interruptedFetch) FetchMessages(context.Context, []uint32) ([]RemoteMessage, error) {
	return nil, errors.New("disconnected")
}

func TestPartialSyncAdvancesRevisionOnlyForCommittedChanges(t *testing.T) {
	f := newMailboxFixture(t)
	revision := func() uint64 { rev, err := f.mgr.store.CacheRevision(t.Context(), "owner"); f.check(err); return rev }
	before := revision()
	delete(f.inbox.msgs, 1)
	f.inbox.msgs[2] = testLetter(2, "arrived")
	if _, err := f.mgr.syncWithSession(t.Context(), f.acct, interruptedFetch{f.session}); err == nil {
		t.Fatal("expected injected fetch error")
	}
	after := revision()
	if after <= before {
		t.Fatal("expunge committed without advancing cursor")
	}
	delete(f.inbox.msgs, 2)
	f.sync()
	if revision() != after {
		t.Fatal("empty follow-up sync advanced the cursor")
	}
}
