package addresses

import (
	"testing"

	"github.com/aaronl1011/letterbox/internal/mail/mimeparse"
)

func migaduRules() []Rule {
	return []Rule{
		{ID: "r_work", AccountID: "acct_work", MatchKind: MatchExact, Pattern: "work@example.com", AreaID: "area_work", DefaultDestination: DestInbox, SendPolicy: SendViaMailbox},
		{ID: "r_dev", AccountID: "acct_work", MatchKind: MatchExact, Pattern: "dev@example.com", AreaID: "area_work", DefaultDestination: DestInbox, SendPolicy: SendViaIdentity},
		{ID: "r_mail", AccountID: "acct_personal", MatchKind: MatchExact, Pattern: "mail@example.com", AreaID: "area_personal", DefaultDestination: DestInbox, SendPolicy: SendViaMailbox},
		{ID: "r_read", AccountID: "acct_personal", MatchKind: MatchExact, Pattern: "read@example.com", AreaID: "area_personal", DefaultDestination: DestReading, SendPolicy: SendDisabled, FallbackSendAddressID: "r_mail"},
		{ID: "r_shop", AccountID: "acct_personal", MatchKind: MatchExact, Pattern: "shopping@example.com", AreaID: "area_personal", DefaultDestination: DestReceipts, SendPolicy: SendDisabled, FallbackSendAddressID: "r_mail"},
		{ID: "r_wild", AccountID: "acct_personal", MatchKind: MatchWildcardDomain, Pattern: "*@mail.example.com", AreaID: "area_personal", DefaultDestination: DestInbox, SendPolicy: SendViaMailbox},
		{ID: "r_override", AccountID: "acct_personal", MatchKind: MatchExact, Pattern: "noisy@mail.example.com", IsOverride: true, AreaID: "area_personal", DefaultDestination: DestInbox, SuppressInbox: true, SendPolicy: SendViaMailbox},
	}
}

func TestMigaduMailboxScopedAttribution(t *testing.T) {
	rules := migaduRules()

	t.Run("wildcard subdomain via Delivered-To", func(t *testing.T) {
		p := mimeparse.Parsed{
			DeliveryEvidence: []mimeparse.EvidenceHeader{{Header: "Delivered-To", Email: "travel@mail.example.com"}},
			To:               []mimeparse.Address{{Email: "travel@mail.example.com"}},
		}
		attr := AttributeInbound(rules, "acct_personal", "mail@example.com", p)
		if attr.Confidence != ConfidenceVerifiedEnvelope || attr.Rule.ID != "r_wild" || attr.DeliveredTo != "travel@mail.example.com" {
			t.Fatalf("unexpected attribution: %+v", attr)
		}
		reply := ResolveReplyIdentity(rules, attr, "mail@example.com")
		if reply.FromAddress != "travel@mail.example.com" || reply.NeedsConfirmation {
			t.Fatalf("wildcard reply should auto-select travel@: %+v", reply)
		}
	})

	t.Run("sparse override beats wildcard", func(t *testing.T) {
		p := mimeparse.Parsed{
			DeliveryEvidence: []mimeparse.EvidenceHeader{{Header: "Delivered-To", Email: "noisy@mail.example.com"}},
		}
		attr := AttributeInbound(rules, "acct_personal", "mail@example.com", p)
		if attr.Rule.ID != "r_override" || !attr.Rule.SuppressInbox {
			t.Fatalf("expected sparse override to win over wildcard: %+v", attr)
		}
	})

	t.Run("receive-only alias routes to Reading and falls back on reply", func(t *testing.T) {
		p := mimeparse.Parsed{
			DeliveryEvidence: []mimeparse.EvidenceHeader{{Header: "Delivered-To", Email: "read@example.com"}},
			To:               []mimeparse.Address{{Email: "list@newsletter.example"}},
		}
		attr := AttributeInbound(rules, "acct_personal", "mail@example.com", p)
		if attr.Rule.ID != "r_read" || attr.Rule.DefaultDestination != DestReading {
			t.Fatalf("expected read@ -> Reading: %+v", attr)
		}
		reply := ResolveReplyIdentity(rules, attr, "mail@example.com")
		if reply.FromAddress != "mail@example.com" || reply.FallbackNotice == "" {
			t.Fatalf("expected fallback to mail@ with notice: %+v", reply)
		}
	})

	t.Run("forwarding preserves the original envelope alias over the final mailbox and visible recipients", func(t *testing.T) {
		p := mimeparse.Parsed{
			DeliveryEvidence: []mimeparse.EvidenceHeader{
				{Header: "Delivered-To", Email: "mail@example.com"},
				{Header: "X-Original-To", Email: "read@example.com"},
			},
			To: []mimeparse.Address{{Email: "shopping@example.com"}},
		}
		attr := AttributeInbound(rules, "acct_personal", "mail@example.com", p)
		if attr.DeliveredTo != "read@example.com" || attr.Confidence != ConfidenceVerifiedEnvelope || attr.Evidence != "X-Original-To: read@example.com" {
			t.Fatalf("expected original envelope alias: %+v", attr)
		}
	})

	t.Run("primary delivery with one distinct alias in this mailbox", func(t *testing.T) {
		p := mimeparse.Parsed{
			DeliveryEvidence: []mimeparse.EvidenceHeader{{Header: "Delivered-To", Email: "mail@example.com"}},
			To:               []mimeparse.Address{{Email: "dev@example.com"}},
			Cc:               []mimeparse.Address{{Email: "read@example.com"}},
		}
		attr := AttributeInbound(rules, "acct_personal", "mail@example.com", p)
		if attr.DeliveredTo != "read@example.com" || attr.Rule.ID != "r_read" || attr.Confidence != ConfidenceHeaderInferred || attr.Evidence != "Cc: read@example.com" {
			t.Fatalf("expected inferred receive-only alias: %+v", attr)
		}
	})

	t.Run("primary envelope stands when visible recipients are inconclusive", func(t *testing.T) {
		for _, recipients := range [][]mimeparse.Address{
			{{Email: "dev@example.com"}},
			{{Email: "mail@example.com"}},
			{{Email: "mail@example.com"}, {Email: "read@example.com"}},
			{{Email: "read@example.com"}, {Email: "shopping@example.com"}},
		} {
			p := mimeparse.Parsed{
				DeliveryEvidence: []mimeparse.EvidenceHeader{{Header: "Delivered-To", Email: "mail@example.com"}},
				To:               recipients,
			}
			attr := AttributeInbound(rules, "acct_personal", "mail@example.com", p)
			if attr.Rule.ID != "r_mail" || attr.Confidence != ConfidenceVerifiedEnvelope || attr.Evidence != "Delivered-To: mail@example.com" {
				t.Errorf("recipients %v: expected primary delivery, got %+v", recipients, attr)
			}
		}
	})

	t.Run("cross-mailbox email attributes strictly to receiving account", func(t *testing.T) {
		// Same email delivered to both work@ and mail@ with both in To:.
		p := mimeparse.Parsed{
			To: []mimeparse.Address{
				{Email: "work@example.com"},
				{Email: "mail@example.com"},
			},
		}
		workAttr := AttributeInbound(rules, "acct_work", "work@example.com", p)
		personalAttr := AttributeInbound(rules, "acct_personal", "mail@example.com", p)
		if workAttr.Rule.AreaID != "area_work" || workAttr.DeliveredTo != "work@example.com" {
			t.Fatalf("work copy misattributed: %+v", workAttr)
		}
		if personalAttr.Rule.AreaID != "area_personal" || personalAttr.DeliveredTo != "mail@example.com" {
			t.Fatalf("personal copy misattributed: %+v", personalAttr)
		}
	})

	t.Run("sent mail attributes off From", func(t *testing.T) {
		p := mimeparse.Parsed{
			From: mimeparse.Address{Email: "travel@mail.example.com"},
			To:   []mimeparse.Address{mimeparse.Address{Email: "host@example.com"}},
		}
		attr := AttributeSent(rules, "acct_personal", "mail@example.com", p)
		if attr.Rule.ID != "r_wild" || attr.DeliveredTo != "travel@mail.example.com" {
			t.Fatalf("sent mail should attribute off From: %+v", attr)
		}
	})

	t.Run("bcc without envelope header marks ambiguous", func(t *testing.T) {
		p := mimeparse.Parsed{
			To: []mimeparse.Address{{Email: "someone-else@example.com"}},
		}
		attr := AttributeInbound(rules, "acct_work", "work@example.com", p)
		if attr.Confidence != ConfidenceAmbiguous || attr.DeliveredTo != "work@example.com" {
			t.Fatalf("expected ambiguous primary fallback: %+v", attr)
		}
	})
}
