package syncer

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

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
	defer m.TriggerSync(msg.AccountID)
	rev, err := m.store.UpdateMessageUnread(ctx, ownerID, localMsgID, unread)
	if err != nil {
		return err
	}
	m.publishRev(ownerID, msg.AccountID, rev, []string{msg.View})
	return nil
}

// ArchiveMessage optimistically moves a message into Archive locally, records a durable
// workflow_override so cache rebuilds preserve it, enqueues a source -> Archive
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

	if err := m.store.EnqueueRemoteMutation(ctx, storage.RemoteMutation{
		ID:         newID("mut"),
		OwnerID:    ownerID,
		AccountID:  msg.AccountID,
		LocalMsgID: localMsgID,
		Op:         "archive",
	}); err != nil {
		return err
	}
	defer m.TriggerSync(msg.AccountID)
	rev, err := m.store.UpdateMessageView(ctx, ownerID, localMsgID, "archive")
	if err != nil {
		return err
	}
	m.publishRev(ownerID, msg.AccountID, rev, []string{msg.View, "archive"})
	return nil
}

// UnarchiveMessage restores the original source unless the owner explicitly
// requests INBOX after a folder disappeared or was replaced.
func (m *Manager) UnarchiveMessage(ctx context.Context, ownerID, localMsgID string) error {
	return m.RestoreMessage(ctx, ownerID, localMsgID, false)
}

const restoreInboxPayload = `{"destination":"INBOX"}`

func (m *Manager) RestoreMessage(ctx context.Context, ownerID, localMsgID string, inbox bool) error {
	msg, err := m.store.GetMessage(ctx, ownerID, localMsgID)
	if err != nil {
		return err
	}
	payload := ""
	if inbox {
		payload = restoreInboxPayload
	} else if unavailable, err := m.RestoreUnavailable(ctx, ownerID, msg.AccountID, localMsgID); err != nil {
		return err
	} else if unavailable {
		return errors.New("original folder unavailable; open Archive to restore to INBOX instead")
	}
	destView := "inbox"
	if msg.MatchedRuleID != "" {
		if rule, rErr := m.addrs.GetRule(ctx, ownerID, msg.MatchedRuleID); rErr == nil && rule.DefaultDestination != "" && !rule.SuppressInbox {
			destView = rule.DefaultDestination
		}
	}
	if dec, found, err := m.store.GetSenderDecision(ctx, ownerID, msg.DeliveredTo, msg.SenderEmail); err == nil && found && dec.Destination != "archive" {
		destView = dec.Destination
	}
	if err := m.store.EnqueueRemoteMutation(ctx, storage.RemoteMutation{
		ID:          newID("mut"),
		OwnerID:     ownerID,
		AccountID:   msg.AccountID,
		LocalMsgID:  localMsgID,
		Op:          "unarchive",
		PayloadJSON: payload,
	}); err != nil {
		return err
	}
	defer m.TriggerSync(msg.AccountID)
	rev, err := m.store.UpdateMessageView(ctx, ownerID, localMsgID, destView)
	if err != nil {
		return err
	}
	m.publishRev(ownerID, msg.AccountID, rev, []string{"archive", destView})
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

// Validate writes against this pass's inventory. A move invalidates the
// inventory even when the server's final acknowledgement is lost.
func (p *syncPass) drainRemoteMutations(ctx context.Context, sess Session) (bool, error) {
	ws, ok := sess.(WriteSession)
	if !ok {
		return false, nil
	}
	m := p.manager
	muts, err := m.store.ListPendingRemoteMutations(ctx, p.account.ID, time.Now())
	if err != nil {
		return false, err
	}
	rescan := false
	for _, mut := range muts {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if mut.Op == "archive" || mut.Op == "unarchive" {
			rescan = true
		}
		err := p.applyOneMutation(ctx, ws, mut)
		if err == nil {
			if err := m.store.MarkRemoteMutationDone(ctx, mut.ID); err != nil {
				return false, err
			}
			continue
		}
		var perm permanentMutationError
		if errors.As(err, &perm) || mut.Attempts+1 >= maxWritebackAttempts {
			m.log.Warn("syncer: remote mutation failed permanently", "op", mut.Op, "msg", mut.LocalMsgID, "err", err)
			if err := m.store.MarkRemoteMutationFailed(ctx, mut.ID, err.Error()); err != nil {
				return false, err
			}
			// The original destination can disappear between clicking Undo
			// and the worker waking. Put the still-archived copy back where
			// the owner can explicitly choose INBOX instead.
			if mut.Op == "unarchive" && errors.Is(err, errRestoreUnavailable) {
				rev, updateErr := m.store.UpdateMessageView(ctx, mut.OwnerID, mut.LocalMsgID, "archive")
				if updateErr != nil {
					return false, updateErr
				}
				p.revision = rev
			}
			continue
		}
		backoff := time.Duration(1<<min(mut.Attempts, 5)) * 5 * time.Second
		m.log.Warn("syncer: remote mutation retry scheduled", "op", mut.Op, "msg", mut.LocalMsgID, "retry_in", backoff, "err", err)
		if err := m.store.MarkRemoteMutationRetry(ctx, mut.ID, err.Error(), time.Now().Add(backoff)); err != nil {
			return false, err
		}
	}
	return rescan, nil
}

var errRestoreUnavailable = errors.New("original alias folder unavailable")

type permanentMutationError struct{ err error }

func (e permanentMutationError) Error() string { return e.err.Error() }
func (e permanentMutationError) Unwrap() error { return e.err }

func (p *syncPass) applyOneMutation(ctx context.Context, ws WriteSession, mut storage.RemoteMutation) error {
	acct := p.account
	rec, err := p.manager.store.LookupIdentityByLocalID(ctx, mut.OwnerID, mut.LocalMsgID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return permanentMutationError{errors.New("message identity not found in ledger")}
		}
		return err
	}
	if mut.OwnerID != acct.OwnerID || rec.AccountID != acct.ID || rec.UIDValidity <= 0 || rec.UID <= 0 {
		return permanentMutationError{errors.New("invalid remote UID")}
	}

	observed, ok := p.folders[rec.MailboxName]
	if !ok || int64(observed.meta.UIDValidity) != rec.UIDValidity {
		return errUIDValidityChanged
	}
	if _, present := slices.BinarySearch(observed.uids, uint32(rec.UID)); !present {
		return errors.New("message moved or expunged; reconcile before writeback")
	}
	switch mut.Op {
	case "mark_read", "mark_unread":
		return ws.SetSeen(ctx, rec.MailboxName, uint32(rec.UIDValidity), uint32(rec.UID), mut.Op == "mark_read")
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
		return ws.MoveMessage(ctx, rec.MailboxName, uint32(rec.UIDValidity), uint32(rec.UID), dest, acct.SupportsMOVE)
	case "unarchive":
		// A superseded archive intent or a local-only mute has nothing
		// upstream to move. Never pull a live copy out of another folder.
		if rec.MailboxName != acct.ArchiveMailbox {
			return nil
		}
		dest := "INBOX"
		if mut.PayloadJSON != restoreInboxPayload {
			name, validity, err := p.manager.aliasReturn(ctx, acct, mut.LocalMsgID)
			if err != nil {
				return err
			}
			if name != "" {
				to, ok := p.folders[name]
				if p.aliasReport != nil && p.aliasReport.ListFailed {
					return errRestoreUnavailable
				}
				if p.aliasReport == nil || !p.aliasReport.Folders[name].active() || IsUnsafeAutoPurgeMailbox(name) || (ok && to.meta.UIDValidity != validity) {
					return permanentMutationError{errRestoreUnavailable}
				}
				fs, capable := ws.(FolderSession)
				if !ok || !capable {
					return errRestoreUnavailable
				}
				// A second client might have replaced the destination since LIST.
				current, err := fs.FolderStatus(ctx, name)
				if err != nil || current.Validity != validity {
					p.aliasReport.Folders[name].failed()
					return errRestoreUnavailable
				}
				dest = name
			}
		}
		return ws.MoveMessage(ctx, rec.MailboxName, uint32(rec.UIDValidity), uint32(rec.UID), dest, acct.SupportsMOVE)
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
