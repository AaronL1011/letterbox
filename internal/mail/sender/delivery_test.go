package sender_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/aaronl1011/letterbox/internal/mail/accounts"
	"github.com/aaronl1011/letterbox/internal/mail/addresses"
	"github.com/aaronl1011/letterbox/internal/mail/sender"
	"github.com/aaronl1011/letterbox/internal/mail/storage"
)

func TestUnknownSMTPResultIsNotRetried(t *testing.T) {
	for _, interrupted := range []bool{true, false} {
		name := "lost DATA response"
		if interrupted {
			name = "restart after claim"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			st, accts, rules, mgr, tr, owner, acct := setupSenderHarness(t)
			mgr.SetTransport(tr, 0)
			op, err := mgr.QueueSend(ctx, owner, sender.SendInput{FromAddress: acct.PrimaryEmail, ToRaw: "person@example.org", BodyText: "hello"})
			if err != nil {
				t.Fatal(err)
			}
			wantCalls := 1
			if interrupted {
				if _, ok, err := st.ClaimDueOutbound(ctx, time.Now().Add(time.Minute)); !ok || err != nil {
					t.Fatalf("claim: %v", err)
				}
				wantCalls = 0
			} else {
				tr.smtpErr = sender.ErrDeliveryUncertain
				if _, err := mgr.ProcessDueOnce(ctx); err != nil {
					t.Fatal(err)
				}
			}
			fresh := sender.NewManager(st, accts, rules, nil, nil)
			fresh.SetTransport(tr, 0)
			if did, err := fresh.ProcessDueOnce(ctx); did || err != nil {
				t.Fatalf("unexpected work after restart: %v, %v", did, err)
			}
			active, err := st.ListActiveOutbound(ctx, owner)
			if err != nil || len(active) != 1 || active[0].Status != "uncertain" || active[0].ID != op.ID {
				t.Fatalf("missing uncertainty notification: %v", err)
			}
			if len(tr.sentRaw) != wantCalls || len(tr.appended) != 0 {
				t.Fatal("unexpected SMTP retry or Sent copy")
			}
			if _, err := st.GetDraft(ctx, owner, op.DraftID); !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("uncertain submission offered for resend: %v", err)
			}
		})
	}
}

type flakyAppend struct {
	*fakeTransport
	st          *storage.Store
	owner, opID string
	attempts    int
	t           *testing.T
}

func (f *flakyAppend) AppendSent(ctx context.Context, acct accounts.Account, password string, raw []byte) error {
	f.attempts++
	op, err := f.st.GetOutbound(ctx, f.owner, f.opID)
	if err != nil || op.Status != "sent" {
		f.t.Fatalf("SMTP acceptance not committed before APPEND: %v", err)
	}
	if password != "pw-secret" {
		f.t.Fatal("APPEND did not authenticate as the mailbox")
	}
	if f.attempts == 1 {
		return errors.New("temporary IMAP failure")
	}
	return f.fakeTransport.AppendSent(ctx, acct, password, raw)
}

func TestSentRetryAfterRestartDoesNotRepeatSMTP(t *testing.T) {
	ctx := t.Context()
	st, accts, rules, mgr, tr, owner, acct := setupSenderHarness(t)
	flaky := &flakyAppend{fakeTransport: tr, st: st, owner: owner, t: t}
	mgr.SetTransport(flaky, 0)
	rule, err := rules.UpsertRule(ctx, addresses.Rule{OwnerID: owner, AccountID: acct.ID, Pattern: "dev@example.com", SendPolicy: addresses.SendViaIdentity})
	if err != nil {
		t.Fatal(err)
	}
	in := sender.SendInput{FromAddress: rule.Pattern, ToRaw: "person@example.org", BodyText: "hello"}
	if _, err := mgr.QueueSend(ctx, owner, in); err == nil {
		t.Fatal("unconfigured identity fell back to mailbox")
	}
	rule.SendSecretRef, err = st.Secrets.Put(ctx, owner, "smtp", "dev", []byte("test-identity"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rules.UpsertRule(ctx, rule); err != nil {
		t.Fatal(err)
	}
	op, err := mgr.QueueSend(ctx, owner, in)
	if err != nil {
		t.Fatal(err)
	}
	flaky.opID = op.ID
	if _, err := mgr.ProcessDueOnce(ctx); err != nil {
		t.Fatal(err)
	}
	active, err := st.ListActiveOutbound(ctx, owner)
	if err != nil || len(active) != 1 || active[0].SentAppendState != "failed" {
		t.Fatalf("missing Sent warning: %v", err)
	}
	if did, err := mgr.ProcessDueOnce(ctx); did || err != nil {
		t.Fatal("must back off before retrying APPEND")
	}
	if err := st.Durable.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE outbound_operations SET append_after = 0 WHERE id = ?`, op.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	fresh := sender.NewManager(st, accts, rules, nil, nil)
	fresh.SetTransport(flaky, 0)
	if did, err := fresh.ProcessDueOnce(ctx); !did || err != nil {
		t.Fatalf("retry: %v", err)
	}
	got, err := st.GetOutbound(ctx, owner, op.ID)
	if err != nil || got.SentAppendState != "done" || got.LastError != "" {
		t.Fatalf("APPEND did not recover: %v", err)
	}
	if len(tr.sentUser) != 1 || tr.sentUser[0] != rule.Pattern || flaky.attempts != 2 || len(tr.appended) != 1 || string(tr.appended[0]) != string(tr.sentRaw[0]) {
		t.Fatal("wrong identity, duplicate SMTP, or different frozen Sent copy")
	}
}

func TestReplyDraftSnapshot(t *testing.T) {
	for _, cancel := range []bool{true, false} {
		ctx := t.Context()
		st, _, _, mgr, tr, owner, acct := setupSenderHarness(t)
		mgr.SetTransport(tr, 0)
		in := sender.SendInput{DraftID: "d1", FromAddress: acct.PrimaryEmail, ToRaw: "person@example.org", BccRaw: "copy@example.org", Subject: "Re: test", BodyText: "  hi\n\n", ReplyToMsgID: "local-parent", InReplyTo: "parent@example.org", ReferencesHdr: "root@example.org parent@example.org"}
		if err := st.SaveDraft(ctx, storage.Draft{ID: in.DraftID, OwnerID: owner, BodyText: "older version"}); err != nil {
			t.Fatal(err)
		}
		op, err := mgr.QueueSend(ctx, owner, in)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.GetDraft(ctx, owner, in.DraftID); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("active draft still visible: %v", err)
		}
		if cancel {
			if _, ok, err := mgr.Cancel(ctx, owner, op.ID); !ok || err != nil {
				t.Fatalf("cancel: %v", err)
			}
		} else {
			tr.smtpErr = errors.New("553 rejected")
			if _, err := mgr.ProcessDueOnce(ctx); err != nil {
				t.Fatal(err)
			}
		}
		d, found, err := st.GetReplyDraft(ctx, owner, in.ReplyToMsgID)
		if err != nil || !found || d.ID != in.DraftID || d.BodyText != in.BodyText || d.InReplyTo != in.InReplyTo || d.ReferencesHdr != in.ReferencesHdr || d.BccJSON != `["copy@example.org"]` {
			t.Fatalf("cancel=%t, reply not restored exactly: %+v err=%v", cancel, d, err)
		}
	}
}
