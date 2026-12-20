package webmail

import (
	"testing"

	"github.com/aaronl1011/letterbox/internal/mail/accounts"
	"github.com/aaronl1011/letterbox/internal/mail/addresses"
	"github.com/aaronl1011/letterbox/internal/mail/sender"
	"github.com/aaronl1011/letterbox/internal/mail/storage"
)

func TestReplyRecipients(t *testing.T) {
	ids := sender.Identities{
		Accounts: []accounts.Account{{ID: "a1", PrimaryEmail: "me@example.com"}},
		Rules:    []addresses.Rule{{Pattern: "shop@me.example", MatchKind: addresses.MatchExact}, {Pattern: "*@me.example", MatchKind: addresses.MatchWildcardDomain}},
	}
	msg := storage.CachedMessage{
		SenderEmail:   "Lee@Example.org",
		DeliveredTo:   "orders@me.example",
		ReplyToHeader: "Support <support@example.org>",
		ToHeader:      "orders@me.example, me@example.com, clara@example.org",
		CcHeader:      "shop@me.example, sam@example.org, clara@example.org, other@me.example",
	}
	to, cc, more := replyRecipients(msg, ids, false)
	if to != "support@example.org" || cc != "" || !more {
		t.Fatalf("reply = %q %q more=%v", to, cc, more)
	}
	to, cc, _ = replyRecipients(msg, ids, true)
	// Own addresses are removed, roles are kept, and a wildcard does not hide other people at that domain.
	if to != "support@example.org, clara@example.org" || cc != "sam@example.org, other@me.example" {
		t.Fatalf("reply all = %q / %q", to, cc)
	}

	msg.ReplyToHeader, msg.ToHeader, msg.CcHeader = "", "orders@me.example", ""
	to, _, more = replyRecipients(msg, ids, false)
	if to != "lee@example.org" || more {
		t.Fatalf("plain reply = %q more=%v", to, more)
	}
}
