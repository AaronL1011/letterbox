package syncer

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/aaronl1011/letterbox/internal/mail/addresses"
	"github.com/aaronl1011/letterbox/internal/mail/storage"
)

// ComputeDeferUntil translates a calm Later preset ("tomorrow", "monday", "later_today", "none")
// into a durable UTC RFC3339 timestamp (or "" for no timer) and a human-readable reminder label.
func ComputeDeferUntil(preset string, now time.Time) (deferUntil, deferLabel string) {
	loc := now.Location()
	switch strings.ToLower(strings.TrimSpace(preset)) {
	case "tomorrow", "tomorrow_morning":
		next := time.Date(now.Year(), now.Month(), now.Day()+1, 9, 0, 0, 0, loc)
		return next.UTC().Format(time.RFC3339), "Tomorrow morning"
	case "monday", "monday_morning":
		daysUntilMon := (int(time.Monday) - int(now.Weekday()) + 7) % 7
		if daysUntilMon == 0 {
			daysUntilMon = 7
		}
		next := time.Date(now.Year(), now.Month(), now.Day()+daysUntilMon, 9, 0, 0, 0, loc)
		return next.UTC().Format(time.RFC3339), "Monday morning"
	case "later_today":
		next := now.Add(4 * time.Hour)
		return next.UTC().Format(time.RFC3339), "Later today"
	default:
		return "", "When I have time"
	}
}

// DeferMessage moves localMsgID into Later with a durable return timer (surviving restarts)
// without touching upstream IMAP folders.
func (m *Manager) DeferMessage(ctx context.Context, ownerID, localMsgID, preset string, now time.Time) (prevView, deferLabel string, err error) {
	msg, err := m.store.GetMessage(ctx, ownerID, localMsgID)
	if err != nil {
		return "", "", err
	}
	deferUntil, label := ComputeDeferUntil(preset, now)
	rev, err := m.store.SetLaterOverride(ctx, ownerID, localMsgID, deferUntil, label)
	if err != nil {
		return "", "", err
	}
	m.publishRev(ownerID, msg.AccountID, rev, []string{msg.View, "later"})
	return msg.View, label, nil
}

// UndeferMessage moves a Later message back to destView (default "inbox"), clearing its durable timer.
func (m *Manager) UndeferMessage(ctx context.Context, ownerID, localMsgID, destView string) error {
	msg, err := m.store.GetMessage(ctx, ownerID, localMsgID)
	if err != nil {
		return err
	}
	if destView == "" {
		destView = "inbox"
	}
	rev, err := m.store.ClearLaterOverride(ctx, ownerID, localMsgID, destView)
	if err != nil {
		return err
	}
	m.publishRev(ownerID, msg.AccountID, rev, []string{msg.View, destView})
	return nil
}

// ProcessDueLater returns any Later messages whose durable defer_until <= now back to Inbox
// and publishes SSE invalidations so open browser tabs update live.
func (m *Manager) ProcessDueLater(ctx context.Context, now time.Time) (int, error) {
	returned, err := m.store.ProcessDueLaterReminders(ctx, now)
	if err != nil || len(returned) == 0 {
		return 0, err
	}
	for _, r := range returned {
		m.publishRev(r.OwnerID, r.AccountID, r.Revision, []string{"later", "inbox"})
	}
	return len(returned), nil
}

// MoveMessageView moves a message passively between local views (inbox | reading | receipts)
// via durable workflow_overrides without modifying upstream IMAP folders. Used for Undo too.
func (m *Manager) MoveMessageView(ctx context.Context, ownerID, localMsgID, destView string) (prevView string, err error) {
	msg, err := m.store.GetMessage(ctx, ownerID, localMsgID)
	if err != nil {
		return "", err
	}
	switch destView {
	case "inbox", "reading", "receipts":
	default:
		return "", fmt.Errorf("unsupported local view %q", destView)
	}
	rev, err := m.store.ClearLaterOverride(ctx, ownerID, localMsgID, destView)
	if err != nil {
		return "", err
	}
	m.publishRev(ownerID, msg.AccountID, rev, []string{msg.View, destView})
	return msg.View, nil
}

// ReviewNewSender resolves a pending New-senders screening item for (sender_email, delivered_to)
// into destView ("inbox" | "reading" | "receipts" | "archive"). Future messages from that sender
// to that exact delivered_to address route automatically; other addresses are unaffected.
func (m *Manager) ReviewNewSender(ctx context.Context, ownerID, localMsgID, destView string) (storage.CachedMessage, error) {
	msg, rev, err := m.store.ResolveScreeningDecision(ctx, ownerID, localMsgID, destView)
	if err != nil {
		return storage.CachedMessage{}, err
	}
	m.publishRev(ownerID, msg.AccountID, rev, []string{"screening", destView})
	return msg, nil
}

// UndoReviewNewSender reverts a New-senders screening decision, restoring the message to the
// New senders queue and deleting its scoped sender_decisions record.
func (m *Manager) UndoReviewNewSender(ctx context.Context, ownerID, localMsgID string) (storage.CachedMessage, error) {
	msg, rev, err := m.store.UndoScreeningDecision(ctx, ownerID, localMsgID)
	if err != nil {
		return storage.CachedMessage{}, err
	}
	m.publishRev(ownerID, msg.AccountID, rev, []string{"screening", msg.View})
	return msg, nil
}

// MuteDeliveredAddress creates (or updates) a sparse exact-match override for deliveredTo with
// suppress_inbox = true ("Keep new mail out of my inbox") and re-attributes the account locally
// without deleting or moving any upstream IMAP messages.
func (m *Manager) MuteDeliveredAddress(ctx context.Context, ownerID, accountID, deliveredTo string) (addresses.Rule, int, error) {
	addr := strings.ToLower(strings.TrimSpace(deliveredTo))
	if addr == "" || !strings.Contains(addr, "@") {
		return addresses.Rule{}, 0, fmt.Errorf("invalid address %q", deliveredTo)
	}
	acct, err := m.accts.Get(ctx, ownerID, accountID)
	if err != nil {
		return addresses.Rule{}, 0, err
	}
	rules, err := m.addrs.ListRulesByAccount(ctx, ownerID, accountID)
	if err != nil {
		return addresses.Rule{}, 0, err
	}
	matched, ok := addresses.ResolveRule(rules, accountID, acct.PrimaryEmail, addr)

	localPart, _, _ := strings.Cut(addr, "@")
	friendly := addr
	if localPart != "" {
		friendly = strings.ToUpper(localPart[:1]) + localPart[1:]
	}

	rule := addresses.Rule{
		OwnerID:            ownerID,
		AccountID:          accountID,
		MatchKind:          addresses.MatchExact,
		Pattern:            addr,
		IsOverride:         true,
		FriendlyName:       friendly,
		AreaID:             matched.AreaID,
		DefaultDestination: addresses.DestInbox,
		SuppressInbox:      true,
		ScreenNewSenders:   false,
		SendPolicy:         addresses.SendDisabled,
	}
	if ok {
		rule.SenderName = matched.SenderName
		if matched.MatchKind == addresses.MatchExact && strings.EqualFold(matched.Pattern, addr) {
			rule.ID = matched.ID
			rule.IsOverride = matched.IsOverride
			rule.FriendlyName = matched.FriendlyName
			rule.DefaultDestination = matched.DefaultDestination
			rule.SendPolicy = matched.SendPolicy
			rule.SendSecretRef = matched.SendSecretRef
			rule.FallbackSendAddressID = matched.FallbackSendAddressID
		} else if matched.SendPolicy != "" {
			rule.SendPolicy = matched.SendPolicy
		}
	}
	if rule.AreaID == "" {
		areas, _ := m.addrs.EnsureDefaultAreas(ctx, ownerID)
		if len(areas) > 0 {
			rule.AreaID = areas[0].ID
		}
	}
	saved, err := m.addrs.UpsertRule(ctx, rule)
	if err != nil {
		return addresses.Rule{}, 0, err
	}
	updated, err := m.ReattributeAccount(ctx, ownerID, accountID)
	return saved, updated, err
}

// SetMessageRemoteImages toggles the durable per-message remote-image opt-in.
func (m *Manager) SetMessageRemoteImages(ctx context.Context, ownerID, localMsgID string, allow bool) error {
	if _, err := m.store.GetMessage(ctx, ownerID, localMsgID); err != nil {
		return err
	}
	return m.store.SetMessageRemoteImages(ctx, ownerID, localMsgID, allow)
}
