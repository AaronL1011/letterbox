package addresses

import (
	"testing"

	"github.com/aaronl1011/letterbox/internal/mail/mimeparse"
)

func migaduRules() []Rule {
	return []Rule{
		{ID: "r_work", AccountID: "acct_work", MatchKind: MatchExact, Pattern: "work@aaronlewis.online", AreaID: "area_work", DefaultDestination: DestInbox, SendPolicy: SendViaMailbox},
		{ID: "r_dev", AccountID: "acct_work", MatchKind: MatchExact, Pattern: "dev@aaronlewis.online", AreaID: "area_work", DefaultDestination: DestInbox, SendPolicy: SendViaIdentity},
		{ID: "r_mail", AccountID: "acct_personal", MatchKind: MatchExact, Pattern: "mail@aaronlewis.online", AreaID: "area_personal", DefaultDestination: DestInbox, SendPolicy: SendViaMailbox},
		{ID: "r_read", AccountID: "acct_personal", MatchKind: MatchExact, Pattern: "read@aaronlewis.online", AreaID: "area_personal", DefaultDestination: DestReading, SendPolicy: SendDisabled, FallbackSendAddressID: "r_mail"},
		{ID: "r_shop", AccountID: "acct_personal", MatchKind: MatchExact, Pattern: "shopping@aaronlewis.online", AreaID: "area_personal", DefaultDestination: DestReceipts, SendPolicy: SendDisabled, FallbackSendAddressID: "r_mail"},
		{ID: "r_wild", AccountID: "acct_personal", MatchKind: MatchWildcardDomain, Pattern: "*@mail.aaronlewis.online", AreaID: "area_personal", DefaultDestination: DestInbox, SendPolicy: SendViaMailbox},
		{ID: "r_override", AccountID: "acct_personal", MatchKind: MatchExact, Pattern: "noisy@mail.aaronlewis.online", IsOverride: true, AreaID: "area_personal", DefaultDestination: DestInbox, SuppressInbox: true, SendPolicy: SendViaMailbox},
	}
}

func TestMigaduMailboxScopedAttribution(t *testing.T) {
	rules := migaduRules()

	t.Run("wildcard subdomain via Delivered-To", func(t *testing.T) {
		p := mimeparse.Parsed{
			DeliveryEvidence: []mimeparse.EvidenceHeader{{Header: "Delivered-To", Email: "airbnb@mail.aaronlewis.online"}},
			To:               []mimeparse.Address{{Email: "airbnb@mail.aaronlewis.online"}},
		}
		attr := AttributeInbound(rules, "acct_personal", "mail@aaronlewis.online", p)
		if attr.Confidence != ConfidenceVerifiedEnvelope || attr.Rule.ID != "r_wild" || attr.DeliveredTo != "airbnb@mail.aaronlewis.online" {
			t.Fatalf("unexpected attribution: %+v", attr)
		}
		reply := ResolveReplyIdentity(rules, attr, "mail@aaronlewis.online")
		if reply.FromAddress != "airbnb@mail.aaronlewis.online" || reply.NeedsConfirmation {
			t.Fatalf("wildcard reply should auto-select airbnb@: %+v", reply)
		}
	})

	t.Run("sparse override beats wildcard", func(t *testing.T) {
		p := mimeparse.Parsed{
			DeliveryEvidence: []mimeparse.EvidenceHeader{{Header: "Delivered-To", Email: "noisy@mail.aaronlewis.online"}},
		}
		attr := AttributeInbound(rules, "acct_personal", "mail@aaronlewis.online", p)
		if attr.Rule.ID != "r_override" || !attr.Rule.SuppressInbox {
			t.Fatalf("expected sparse override to win over wildcard: %+v", attr)
		}
	})

	t.Run("receive-only alias routes to Reading and falls back on reply", func(t *testing.T) {
		p := mimeparse.Parsed{
			DeliveryEvidence: []mimeparse.EvidenceHeader{{Header: "Delivered-To", Email: "read@aaronlewis.online"}},
			To:               []mimeparse.Address{{Email: "list@newsletter.example"}},
		}
		attr := AttributeInbound(rules, "acct_personal", "mail@aaronlewis.online", p)
		if attr.Rule.ID != "r_read" || attr.Rule.DefaultDestination != DestReading {
			t.Fatalf("expected read@ -> Reading: %+v", attr)
		}
		reply := ResolveReplyIdentity(rules, attr, "mail@aaronlewis.online")
		if reply.FromAddress != "mail@aaronlewis.online" || reply.FallbackNotice == "" {
			t.Fatalf("expected fallback to mail@ with notice: %+v", reply)
		}
	})

	t.Run("cross-mailbox email attributes strictly to receiving account", func(t *testing.T) {
		// Same email delivered to both work@ and mail@ with both in To:.
		p := mimeparse.Parsed{
			To: []mimeparse.Address{
				{Email: "work@aaronlewis.online"},
				{Email: "mail@aaronlewis.online"},
			},
		}
		workAttr := AttributeInbound(rules, "acct_work", "work@aaronlewis.online", p)
		personalAttr := AttributeInbound(rules, "acct_personal", "mail@aaronlewis.online", p)
		if workAttr.Rule.AreaID != "area_work" || workAttr.DeliveredTo != "work@aaronlewis.online" {
			t.Fatalf("work copy misattributed: %+v", workAttr)
		}
		if personalAttr.Rule.AreaID != "area_personal" || personalAttr.DeliveredTo != "mail@aaronlewis.online" {
			t.Fatalf("personal copy misattributed: %+v", personalAttr)
		}
	})

	t.Run("sent mail attributes off From", func(t *testing.T) {
		p := mimeparse.Parsed{
			From: mimeparse.Address{Email: "airbnb@mail.aaronlewis.online"},
			To:   []mimeparse.Address{mimeparse.Address{Email: "host@example.com"}},
		}
		attr := AttributeSent(rules, "acct_personal", "mail@aaronlewis.online", p)
		if attr.Rule.ID != "r_wild" || attr.DeliveredTo != "airbnb@mail.aaronlewis.online" {
			t.Fatalf("sent mail should attribute off From: %+v", attr)
		}
	})

	t.Run("bcc without envelope header marks ambiguous", func(t *testing.T) {
		p := mimeparse.Parsed{
			To: []mimeparse.Address{{Email: "someone-else@example.com"}},
		}
		attr := AttributeInbound(rules, "acct_work", "work@aaronlewis.online", p)
		if attr.Confidence != ConfidenceAmbiguous || attr.DeliveredTo != "work@aaronlewis.online" {
			t.Fatalf("expected ambiguous primary fallback: %+v", attr)
		}
	})
}
