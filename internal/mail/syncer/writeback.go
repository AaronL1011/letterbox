package syncer

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aaronl1011/letterbox/internal/mail/accounts"
	"github.com/aaronl1011/letterbox/internal/mail/live"
	"github.com/aaronl1011/letterbox/internal/mail/storage"
)

const maxWritebackAttempts = 6

// MarkUnread optimistically updates a message's unread state in mailcache.db,
// enqueues a durable remote_mutation (mark_read / mark_unread), publishes SSE,
// and wakes the account's IMAP worker.
func (m *Manager) MarkUnread(ctx context.Context, ownerID, localMsgID string, unread bool) error {
	msg, err := m.store.GetMessage(ctx, ownerID, localMsgID)
	if err != nil {
		return err
	}
	rev, err := m.store.UpdateMessageUnread(ctx, ownerID, localMsgID, unread)
	if err != nil {
		return err
	}
	op := "mark_read"
	if unread {
		op = "mark_unread"
	}
	if err := m.store.EnqueueRemoteMutation(ctx, storage.RemoteMutation{
		ID:         newID("mut"),
		OwnerID:    ownerID,
		AccountID:  msg.AccountID,
		LocalMsgID: localMsgID,
		Op:         op,
	}); err != nil {
		return err
	}
	m.publishRev(ownerID, msg.AccountID, rev, []string{msg.View})
	m.TriggerSync(msg.AccountID)
	return nil
}

// ArchiveMessage optimistically moves a message into Archive locally, records a durable
// workflow_override so cache rebuilds preserve it, enqueues an IMAP INBOX -> Archive
// writeback (never targeting Trash/Spam), publishes SSE, and wakes the account worker.
func (m *Manager) ArchiveMessage(ctx context.Context, ownerID, localMsgID string) error {
	msg, err := m.store.GetMessage(ctx, ownerID, localMsgID)
	if err != nil {
		return err
	}
	acct, err := m.accts.Get(ctx, ownerID, msg.AccountID)
	if err != nil {
		return err
	}
	dest := acct.ArchiveMailbox
	if dest == "" {
		dest = "Archive"
	}
	if IsUnsafeAutoPurgeMailbox(dest) {
		return fmt.Errorf("archive mailbox %q is an unsafe auto-purge folder; change Archive folder in setup", dest)
	}

	if err := m.store.SetWorkflowOverride(ctx, ownerID, localMsgID, "archive"); err != nil {
		return err
	}
	rev, err := m.store.UpdateMessageView(ctx, ownerID, localMsgID, "archive")
	if err != nil {
		return err
	}
	if err := m.store.EnqueueRemoteMutation(ctx, storage.RemoteMutation{
		ID:         newID("mut"),
		OwnerID:    ownerID,
		AccountID:  msg.AccountID,
		LocalMsgID: localMsgID,
		Op:         "archive",
	}); err != nil {
		return err
	}
	m.publishRev(ownerID, msg.AccountID, rev, []string{msg.View, "archive"})
	m.TriggerSync(msg.AccountID)
	return nil
}

// UnarchiveMessage moves an archived message back to its inbox/rule view locally,
// clears the durable archive override, enqueues an IMAP Archive -> INBOX move,
// publishes SSE, and wakes the account worker.
func (m *Manager) UnarchiveMessage(ctx context.Context, ownerID, localMsgID string) error {
	msg, err := m.store.GetMessage(ctx, ownerID, localMsgID)
	if err != nil {
		return err
	}
	if err := m.store.ClearWorkflowOverride(ctx, ownerID, localMsgID); err != nil {
		return err
	}
	destView := "inbox"
	if msg.MatchedRuleID != "" {
		if rule, rErr := m.addrs.GetRule(ctx, ownerID, msg.MatchedRuleID); rErr == nil && rule.DefaultDestination != "" && !rule.SuppressInbox {
			destView = rule.DefaultDestination
		}
	}
	rev, err := m.store.UpdateMessageView(ctx, ownerID, localMsgID, destView)
	if err != nil {
		return err
	}
	if err := m.store.EnqueueRemoteMutation(ctx, storage.RemoteMutation{
		ID:         newID("mut"),
		OwnerID:    ownerID,
		AccountID:  msg.AccountID,
		LocalMsgID: localMsgID,
		Op:         "unarchive",
	}); err != nil {
		return err
	}
	m.publishRev(ownerID, msg.AccountID, rev, []string{"archive", destView})
	m.TriggerSync(msg.AccountID)
	return nil
}

// KeepForReading moves a message into the local Reading view via durable workflow_overrides
// without touching upstream IMAP folders (passive on IMAP arrival/organization).
func (m *Manager) KeepForReading(ctx context.Context, ownerID, localMsgID string) error {
	msg, err := m.store.GetMessage(ctx, ownerID, localMsgID)
	if err != nil {
		return err
	}
	if err := m.store.SetWorkflowOverride(ctx, ownerID, localMsgID, "reading"); err != nil {
		return err
	}
	rev, err := m.store.UpdateMessageView(ctx, ownerID, localMsgID, "reading")
	if err != nil {
		return err
	}
	m.publishRev(ownerID, msg.AccountID, rev, []string{msg.View, "reading"})
	return nil
}

// drainRemoteMutations executes pending durable IMAP writebacks for acct before a sync pass.
func (m *Manager) drainRemoteMutations(ctx context.Context, acct accounts.Account, sess Session) int {
	ws, ok := sess.(WriteSession)
	if !ok {
		return 0
	}
	muts, err := m.store.ListPendingRemoteMutations(ctx, acct.ID, time.Now())
	if err != nil || len(muts) == 0 {
		return 0
	}

	applied := 0
	for _, mut := range muts {
		if ctx.Err() != nil {
			break
		}
		err := m.applyOneMutation(ctx, acct, ws, mut)
		if err == nil {
			_ = m.store.MarkRemoteMutationDone(ctx, mut.ID)
			applied++
			continue
		}
		var perm permanentMutationError
		if errors.As(err, &perm) || mut.Attempts+1 >= maxWritebackAttempts {
			m.log.Warn("syncer: remote mutation failed permanently", "op", mut.Op, "msg", mut.LocalMsgID, "err", err)
			_ = m.store.MarkRemoteMutationFailed(ctx, mut.ID, err.Error())
			continue
		}
		backoff := time.Duration(1<<min(mut.Attempts, 5)) * 5 * time.Second
		m.log.Warn("syncer: remote mutation retry scheduled", "op", mut.Op, "msg", mut.LocalMsgID, "retry_in", backoff, "err", err)
		_ = m.store.MarkRemoteMutationRetry(ctx, mut.ID, err.Error(), time.Now().Add(backoff))
	}
	return applied
}

type permanentMutationError struct{ err error }

func (e permanentMutationError) Error() string { return e.err.Error() }
func (e permanentMutationError) Unwrap() error { return e.err }

func (m *Manager) applyOneMutation(ctx context.Context, acct accounts.Account, ws WriteSession, mut storage.RemoteMutation) error {
	rec, err := m.store.LookupIdentityByLocalID(ctx, mut.OwnerID, mut.LocalMsgID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return permanentMutationError{errors.New("message identity not found in ledger")}
		}
		return err
	}
	if rec.UID <= 0 {
		return permanentMutationError{errors.New("invalid remote UID")}
	}

	switch mut.Op {
	case "mark_read":
		return ws.SetSeen(ctx, rec.MailboxName, uint32(rec.UID), true)
	case "mark_unread":
		return ws.SetSeen(ctx, rec.MailboxName, uint32(rec.UID), false)
	case "archive":
		dest := acct.ArchiveMailbox
		if dest == "" {
			dest = "Archive"
		}
		if IsUnsafeAutoPurgeMailbox(dest) {
			return permanentMutationError{fmt.Errorf("refusing auto-purge destination %q", dest)}
		}
		if strings.EqualFold(rec.MailboxName, dest) {
			return nil // already in Archive
		}
		return ws.MoveMessage(ctx, rec.MailboxName, uint32(rec.UID), dest, acct.SupportsMOVE)
	case "unarchive":
		if strings.EqualFold(rec.MailboxName, "INBOX") {
			return nil // already in INBOX
		}
		return ws.MoveMessage(ctx, rec.MailboxName, uint32(rec.UID), "INBOX", acct.SupportsMOVE)
	default:
		return permanentMutationError{fmt.Errorf("unknown remote mutation op %q", mut.Op)}
	}
}

func (m *Manager) publishRev(ownerID, accountID string, rev uint64, views []string) {
	if m.broker != nil {
		_ = m.broker.Publish(live.Signal{
			OwnerID:   ownerID,
			AccountID: accountID,
			Revision:  rev,
			Views:     views,
		})
	}
}
