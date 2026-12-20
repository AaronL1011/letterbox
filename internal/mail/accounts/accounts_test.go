package accounts

import (
	"context"
	"errors"
	"testing"

	"github.com/aaronl1011/letterbox/internal/mail/addresses"
	"github.com/aaronl1011/letterbox/internal/mail/storage"
)

type reconnectProbe struct{}

func (reconnectProbe) Test(_ context.Context, _ Account, password string) (ProbeResult, error) {
	if password != "replacement" {
		return ProbeResult{}, errors.New("invalid password")
	}
	return ProbeResult{SupportsIDLE: true}, nil
}

func TestAccountCreateEncryptsSecretAndSeedsPrimaryRule(t *testing.T) {
	ctx := context.Background()
	st, err := storage.Open(ctx, t.TempDir(), []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	addrStore := addresses.NewStore(st)
	acctStore := NewStore(st, addrStore)

	areas, err := addrStore.EnsureDefaultAreas(ctx, "owner-1")
	if err != nil {
		t.Fatal(err)
	}

	acct, err := acctStore.Create(ctx, "owner-1", CreateInput{
		Name:           "Personal",
		PrimaryEmail:   "mail@example.com",
		Password:       "super-secret-migadu-pass",
		IMAPHost:       "imap.migadu.com",
		IMAPPort:       993,
		IMAPTLS:        "tls",
		SMTPHost:       "smtp.migadu.com",
		SMTPPort:       465,
		SMTPTLS:        "tls",
		AppendSent:     true,
		ArchiveMailbox: "Archive",
		SentMailbox:    "Sent",
		ProviderHint:   "Migadu",
		AreaID:         areas[0].ID,
	}, ProbeResult{SupportsIDLE: true, SupportsMOVE: true, ArchiveMailbox: "Archive", SentMailbox: "Sent"})
	if err != nil {
		t.Fatal(err)
	}

	// Secret must decrypt for owner-1 and fail for owner-2.
	pw, err := acctStore.Password(ctx, "owner-1", acct.SecretRef)
	if err != nil || pw != "super-secret-migadu-pass" {
		t.Fatalf("password mismatch: %q err=%v", pw, err)
	}
	if _, err := acctStore.Password(ctx, "owner-2", acct.SecretRef); err == nil {
		t.Fatal("cross-owner secret read should fail")
	}

	// Primary address rule must exist and be bound to this account.
	rules, err := addrStore.ListRulesByAccount(ctx, "owner-1", acct.ID)
	if err != nil || len(rules) != 1 || rules[0].Pattern != "mail@example.com" || rules[0].SendPolicy != addresses.SendViaMailbox {
		t.Fatalf("unexpected seeded rules: %+v err=%v", rules, err)
	}

	if _, err := acctStore.Reconnect(ctx, "owner-1", acct.ID, "invalid", reconnectProbe{}); err == nil {
		t.Fatal("failed probe accepted")
	}
	if current, err := acctStore.Get(ctx, "owner-1", acct.ID); err != nil || current.SecretRef != acct.SecretRef {
		t.Fatalf("failed reconnect changed account: %v", err)
	}
	if got, err := acctStore.Password(ctx, "owner-1", acct.SecretRef); err != nil || got != pw {
		t.Fatal("failed reconnect lost previous password")
	}
	previous := acct.SecretRef
	acct, err = acctStore.Reconnect(ctx, "owner-1", acct.ID, "replacement", reconnectProbe{})
	if err != nil || acct.ID != rules[0].AccountID || acct.SecretRef == previous || acct.Status != "active" {
		t.Fatalf("reconnect did not preserve account: %v", err)
	}
	if got, err := acctStore.Password(ctx, "owner-1", acct.SecretRef); err != nil || got != "replacement" {
		t.Fatal("replacement credential missing")
	}
	if _, err := acctStore.Password(ctx, "owner-1", previous); err == nil {
		t.Fatal("previous password not retired")
	}
	if current, err := addrStore.ListRulesByAccount(ctx, "owner-1", acct.ID); err != nil || len(current) != 1 || current[0].ID != rules[0].ID {
		t.Fatal("reconnect lost address rules")
	}

	// Delete cleans up secret and rules.
	if err := acctStore.Delete(ctx, "owner-1", acct.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := acctStore.Password(ctx, "owner-1", acct.SecretRef); err == nil {
		t.Fatal("secret should be deleted with account")
	}
}
