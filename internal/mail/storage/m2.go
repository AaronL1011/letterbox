package storage

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// ListDrafts returns all saved drafts for ownerID, newest first.
func (s *Store) ListDrafts(ctx context.Context, ownerID string) ([]Draft, error) {
	var out []Draft
	err := s.Durable.Read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT id, owner_id, account_id, from_address, to_json, cc_json, bcc_json,
			       subject, body_text, reply_to_msg_id, in_reply_to, references_hdr, revision, updated_at, editor
			FROM drafts WHERE owner_id = ?
			ORDER BY updated_at DESC LIMIT 100`, ownerID)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var d Draft
			if err := rows.Scan(
				&d.ID, &d.OwnerID, &d.AccountID, &d.FromAddress, &d.ToJSON, &d.CcJSON, &d.BccJSON,
				&d.Subject, &d.BodyText, &d.ReplyToMsgID, &d.InReplyTo, &d.ReferencesHdr, &d.Revision, &d.UpdatedAt, &d.Editor,
			); err != nil {
				return err
			}
			out = append(out, d)
		}
		return rows.Err()
	})
	return out, err
}

// GetReplyDraft returns the most recent saved reply draft for a specific message, if any.
func (s *Store) GetReplyDraft(ctx context.Context, ownerID, replyToMsgID string) (Draft, bool, error) {
	var d Draft
	var found bool
	err := s.Durable.Read(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `
			SELECT id, owner_id, account_id, from_address, to_json, cc_json, bcc_json,
			       subject, body_text, reply_to_msg_id, in_reply_to, references_hdr, revision, updated_at, editor
			FROM drafts WHERE owner_id = ? AND reply_to_msg_id = ?
			ORDER BY updated_at DESC LIMIT 1`, ownerID, replyToMsgID).
			Scan(&d.ID, &d.OwnerID, &d.AccountID, &d.FromAddress, &d.ToJSON, &d.CcJSON, &d.BccJSON,
				&d.Subject, &d.BodyText, &d.ReplyToMsgID, &d.InReplyTo, &d.ReferencesHdr, &d.Revision, &d.UpdatedAt, &d.Editor)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		return nil
	})
	return d, found, err
}

// DeleteDraft deletes a draft scoped strictly to ownerID.
func (s *Store) DeleteDraft(ctx context.Context, ownerID, id string) error {
	return s.DiscardDraft(ctx, ownerID, id, nil)
}

// CountDrafts returns the number of durable drafts owned by ownerID.
func (s *Store) CountDrafts(ctx context.Context, ownerID string) (int, error) {
	var n int
	err := s.Durable.Read(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM drafts WHERE owner_id = ?`, ownerID).Scan(&n)
	})
	return n, err
}

// OutboundOp represents one queued, in-flight, sent, cancelled, or failed SMTP submission.
type OutboundOp struct {
	ExpectedRevision *int64
	Files            []AttachmentMeta
	ID               string
	OwnerID          string
	DraftID          string
	AccountID        string
	FromAddress      string
	SendSecretRef    string
	SendUsername     string
	RFCMessageID     string
	MimeBlobKey      string
	RcptJSON         string
	ToDisplay        string
	Subject          string
	Status           string // queued | sending | sent | cancelled | failed | uncertain
	SendAfter        string
	SentAppendState  string // pending | done | skipped | failed
	DraftSnapshot    string
	AppendAttempts   int
	LastError        string
	CreatedAt        string
	UpdatedAt        string
}

const outboundSelectCols = `
	id, owner_id, draft_id, account_id, from_address, send_secret_ref, send_username,
	rfc_message_id, mime_blob_key, rcpt_json, to_display, subject,
	status, send_after, sent_append_state, last_error, created_at, updated_at, draft_snapshot, append_attempts`

func scanOutboundRow(s rowScanner) (OutboundOp, error) {
	var o OutboundOp
	err := s.Scan(
		&o.ID, &o.OwnerID, &o.DraftID, &o.AccountID, &o.FromAddress, &o.SendSecretRef, &o.SendUsername,
		&o.RFCMessageID, &o.MimeBlobKey, &o.RcptJSON, &o.ToDisplay, &o.Subject,
		&o.Status, &o.SendAfter, &o.SentAppendState, &o.LastError, &o.CreatedAt, &o.UpdatedAt, &o.DraftSnapshot, &o.AppendAttempts,
	)
	return o, err
}

// EnqueueOutbound inserts a new durable outbound operation in status = 'queued'.
func (s *Store) EnqueueOutbound(ctx context.Context, op OutboundOp) error {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if op.Status == "" {
		op.Status = "queued"
	}
	if op.SentAppendState == "" {
		op.SentAppendState = "pending"
	}
	if op.RcptJSON == "" {
		op.RcptJSON = "[]"
	}
	return s.Durable.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO outbound_operations (
				id, owner_id, draft_id, account_id, from_address, send_secret_ref, send_username,
				rfc_message_id, mime_blob_key, rcpt_json, to_display, subject,
				status, send_after, sent_append_state, last_error, created_at, updated_at, draft_snapshot
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			op.ID, op.OwnerID, op.DraftID, op.AccountID, op.FromAddress, op.SendSecretRef, op.SendUsername,
			op.RFCMessageID, op.MimeBlobKey, op.RcptJSON, op.ToDisplay, op.Subject,
			op.Status, op.SendAfter, op.SentAppendState, op.LastError, now, now, op.DraftSnapshot)
		if err != nil || op.DraftSnapshot == "" {
			return err
		}
		if err := pinFiles(ctx, tx, op.OwnerID, op.Files); err != nil {
			return err
		}
		return closeDraft(ctx, tx, op.OwnerID, op.DraftID, op.ExpectedRevision)
	})
}

// CancelOutbound atomically transitions a queued outbound op to 'cancelled' before SMTP submission.
// Returns (op, true, nil) if cancelled; (op, false, nil) if it was already claimed or finished.
func (s *Store) CancelOutbound(ctx context.Context, ownerID, opID string) (OutboundOp, bool, error) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	var op OutboundOp
	var cancelled bool
	err := s.Durable.Write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE outbound_operations
			SET status = 'cancelled', updated_at = ?
			WHERE id = ? AND owner_id = ? AND status = 'queued'`, now, opID, ownerID)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		cancelled = n > 0
		row := tx.QueryRowContext(ctx, `SELECT `+outboundSelectCols+` FROM outbound_operations WHERE id = ? AND owner_id = ?`, opID, ownerID)
		op, err = scanOutboundRow(row)
		if err != nil || !cancelled {
			return err
		}
		return restoreSnapshot(ctx, tx, op)
	})
	return op, cancelled, err
}

// ClaimDueOutbound atomically claims the next due 'queued' outbound op (send_after <= now)
// by transitioning it to 'sending'. Returns (op, true, nil) if claimed.
func (s *Store) ClaimDueOutbound(ctx context.Context, now time.Time) (OutboundOp, bool, error) {
	nowStr := now.UTC().Format(time.RFC3339Nano)
	var op OutboundOp
	var found bool
	err := s.Durable.Write(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, `
			SELECT `+outboundSelectCols+`
			FROM outbound_operations
			WHERE status = 'queued' AND send_after <= ?
			ORDER BY send_after ASC LIMIT 1`, nowStr)
		var err error
		op, err = scanOutboundRow(row)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE outbound_operations SET status = 'sending', updated_at = ?
			WHERE id = ? AND status = 'queued'`, nowStr, op.ID); err != nil {
			return err
		}
		op.Status = "sending"
		op.UpdatedAt = nowStr
		found = true
		return nil
	})
	return op, found, err
}

// MarkOutboundSent marks an outbound op as sent along with its IMAP Sent APPEND state.
func (s *Store) MarkOutboundSent(ctx context.Context, opID, appendState, lastErr string) error {
	at := time.Now().UTC()
	now := at.Format(time.RFC3339Nano)
	return s.Durable.Write(ctx, func(tx *sql.Tx) error {
		if err := rememberOutbound(ctx, tx, opID, at.Unix()); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			UPDATE outbound_operations
			SET status = 'sent', sent_append_state = ?, last_error = ?, updated_at = ?, draft_snapshot = ''
			WHERE id = ?`, appendState, lastErr, now, opID)
		return err
	})
}

// MarkOutboundFailed marks an outbound op as failed with the exact SMTP error (no silent fallback).
func (s *Store) MarkOutboundFailed(ctx context.Context, opID, lastErr string) error {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	return s.Durable.Write(ctx, func(tx *sql.Tx) error {
		op, err := scanOutboundRow(tx.QueryRowContext(ctx, `UPDATE outbound_operations
			SET status = 'failed', last_error = ?, updated_at = ?
			WHERE id = ? AND status = 'sending' RETURNING `+outboundSelectCols, lastErr, now, opID))
		if err != nil {
			return err
		}
		return restoreSnapshot(ctx, tx, op)
	})
}

// GetOutbound returns one outbound op scoped strictly to ownerID.
func (s *Store) GetOutbound(ctx context.Context, ownerID, opID string) (OutboundOp, error) {
	var op OutboundOp
	err := s.Durable.Read(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, `SELECT `+outboundSelectCols+` FROM outbound_operations WHERE id = ? AND owner_id = ?`, opID, ownerID)
		var err error
		op, err = scanOutboundRow(row)
		return err
	})
	return op, err
}

// ListActiveOutbound returns queued, sending, or failed outbound ops for ownerID (for the Undo / error bar).
func (s *Store) ListActiveOutbound(ctx context.Context, ownerID string) ([]OutboundOp, error) {
	var out []OutboundOp
	err := s.Durable.Read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT `+outboundSelectCols+`
			FROM outbound_operations
			WHERE owner_id = ? AND (status IN ('queued', 'sending', 'failed', 'uncertain')
				OR (status = 'sent' AND sent_append_state = 'failed'))
			ORDER BY created_at DESC LIMIT 10`, ownerID)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			o, err := scanOutboundRow(rows)
			if err != nil {
				return err
			}
			out = append(out, o)
		}
		return rows.Err()
	})
	return out, err
}

// DismissOutbound removes a failed outbound notification once acknowledged by the user.
func (s *Store) DismissOutbound(ctx context.Context, ownerID, opID string) error {
	return s.Durable.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			DELETE FROM outbound_operations
			WHERE id = ? AND owner_id = ? AND status IN ('failed', 'cancelled', 'uncertain')`, opID, ownerID)
		return err
	})
}

// RemoteMutation represents one durable IMAP writeback operation (mark_read, mark_unread, archive, unarchive).
type RemoteMutation struct {
	ID          string
	OwnerID     string
	AccountID   string
	LocalMsgID  string
	Op          string // mark_read | mark_unread | archive | unarchive
	PayloadJSON string
	Status      string // pending | done | failed
	Attempts    int
	NextRetryAt string
	LastError   string
	CreatedAt   string
	UpdatedAt   string
}

// EnqueueRemoteMutation persists a remote IMAP writeback mutation.
func (s *Store) EnqueueRemoteMutation(ctx context.Context, m RemoteMutation) error {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if m.PayloadJSON == "" {
		m.PayloadJSON = "{}"
	}
	return s.Durable.Write(ctx, func(tx *sql.Tx) error {
		// Workflow intent and its remote write must survive a crash together.
		switch m.Op {
		case "archive", "unarchive":
			view := "archive"
			if m.Op == "unarchive" {
				view = ""
			} else {
				// The ledger will follow the move. Commit its origin with the
				// intent so even an immediate Undo knows where to return.
				if _, err := tx.ExecContext(ctx, `DELETE FROM alias_returns WHERE owner_id=? AND account_id=? AND local_msg_id=? AND EXISTS (
					SELECT 1 FROM identity_ledger WHERE owner_id=? AND local_msg_id=? AND mailbox_name='INBOX')`, m.OwnerID, m.AccountID, m.LocalMsgID, m.OwnerID, m.LocalMsgID); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO alias_returns(owner_id,account_id,local_msg_id,name,uidvalidity)
					SELECT i.owner_id,i.account_id,i.local_msg_id,i.mailbox_name,i.uidvalidity FROM identity_ledger i JOIN accounts a ON a.id=i.account_id AND a.owner_id=i.owner_id
					WHERE i.owner_id=? AND i.account_id=? AND i.local_msg_id=? AND i.mailbox_name NOT IN ('INBOX',a.sent_mailbox,a.archive_mailbox)`, m.OwnerID, m.AccountID, m.LocalMsgID); err != nil {
					return err
				}
			}
			if err := setWorkflowTx(ctx, tx, m.OwnerID, m.LocalMsgID, view); err != nil {
				return err
			}
		case "mark_read", "mark_unread":
		default:
			return errors.New("unsupported remote mutation")
		}
		// A delayed retry must never reverse a subsequent action or Undo.
		if _, err := tx.ExecContext(ctx, `DELETE FROM remote_mutations
			WHERE owner_id = ? AND account_id = ? AND local_msg_id = ? AND status = 'pending'
			AND ((op IN ('archive','unarchive') AND ? IN ('archive','unarchive'))
			  OR (op IN ('mark_read','mark_unread') AND ? IN ('mark_read','mark_unread')))`,
			m.OwnerID, m.AccountID, m.LocalMsgID, m.Op, m.Op); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO remote_mutations (
				id, owner_id, account_id, local_msg_id, op, payload_json,
				status, attempts, next_retry_at, last_error, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, 'pending', 0, ?, '', ?, ?)`,
			m.ID, m.OwnerID, m.AccountID, m.LocalMsgID, m.Op, m.PayloadJSON, now, now, now)
		return err
	})
}

// NextRemoteRetry bounds IDLE by the oldest outstanding mutation, including
// work left over after processing a full batch.
func (s *Store) NextRemoteRetry(ctx context.Context, accountID string) (time.Time, bool, error) {
	var next string
	err := s.Durable.Read(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT next_retry_at FROM remote_mutations WHERE account_id = ? AND status = 'pending' ORDER BY next_retry_at LIMIT 1`, accountID).Scan(&next)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil || next == "" {
		return time.Time{}, true, err
	}
	when, err := time.Parse(time.RFC3339Nano, next)
	return when, true, err
}

// ListPendingRemoteMutations returns pending remote mutations due for accountID.
func (s *Store) ListPendingRemoteMutations(ctx context.Context, accountID string, now time.Time) ([]RemoteMutation, error) {
	nowStr := now.UTC().Format(time.RFC3339Nano)
	var out []RemoteMutation
	err := s.Durable.Read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT id, owner_id, account_id, local_msg_id, op, payload_json,
			       status, attempts, next_retry_at, last_error, created_at, updated_at
			FROM remote_mutations
			WHERE account_id = ? AND status = 'pending' AND (next_retry_at = '' OR next_retry_at <= ?)
			ORDER BY op IN ('archive','unarchive'), rowid LIMIT 50`, accountID, nowStr)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var m RemoteMutation
			if err := rows.Scan(
				&m.ID, &m.OwnerID, &m.AccountID, &m.LocalMsgID, &m.Op, &m.PayloadJSON,
				&m.Status, &m.Attempts, &m.NextRetryAt, &m.LastError, &m.CreatedAt, &m.UpdatedAt,
			); err != nil {
				return err
			}
			out = append(out, m)
		}
		return rows.Err()
	})
	return out, err
}

// MarkRemoteMutationDone marks a remote IMAP mutation completed.
func (s *Store) MarkRemoteMutationDone(ctx context.Context, id string) error {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	return s.Durable.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			UPDATE remote_mutations SET status = 'done', last_error = '', updated_at = ?
			WHERE id = ?`, now, id)
		return err
	})
}

// MarkRemoteMutationRetry records a transient writeback failure and schedules backoff retry.
func (s *Store) MarkRemoteMutationRetry(ctx context.Context, id, lastErr string, nextRetry time.Time) error {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	return s.Durable.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			UPDATE remote_mutations
			SET attempts = attempts + 1, next_retry_at = ?, last_error = ?, updated_at = ?
			WHERE id = ?`, nextRetry.UTC().Format(time.RFC3339Nano), lastErr, now, id)
		return err
	})
}

// MarkRemoteMutationFailed marks a remote mutation permanently failed (e.g. after max retries or safety violation).
func (s *Store) MarkRemoteMutationFailed(ctx context.Context, id, lastErr string) error {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	return s.Durable.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			UPDATE remote_mutations SET status = 'failed', last_error = ?, updated_at = ?
			WHERE id = ?`, lastErr, now, id)
		return err
	})
}

// IdentityRecord represents one row in durable.db's identity_ledger.
type IdentityRecord struct {
	LocalMsgID   string
	OwnerID      string
	AccountID    string
	RFCMessageID string
	MailboxName  string
	UIDValidity  int64
	UID          int64
}

// LookupIdentityByLocalID fetches the remote IMAP mailbox & UID for a local_msg_id.
func (s *Store) LookupIdentityByLocalID(ctx context.Context, ownerID, localMsgID string) (IdentityRecord, error) {
	var rec IdentityRecord
	err := s.Durable.Read(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `
			SELECT local_msg_id, owner_id, account_id, rfc_message_id, mailbox_name, uidvalidity, uid
			FROM identity_ledger
			WHERE owner_id = ? AND local_msg_id = ?`, ownerID, localMsgID).
			Scan(&rec.LocalMsgID, &rec.OwnerID, &rec.AccountID, &rec.RFCMessageID, &rec.MailboxName, &rec.UIDValidity, &rec.UID)
	})
	return rec, err
}

// SetWorkflowOverride upserts a durable workflow override for localMsgID.
func (s *Store) SetWorkflowOverride(ctx context.Context, ownerID, localMsgID, view string) error {
	return s.Durable.Write(ctx, func(tx *sql.Tx) error { return setWorkflowTx(ctx, tx, ownerID, localMsgID, view) })
}

func setWorkflowTx(ctx context.Context, tx *sql.Tx, ownerID, localMsgID, view string) error {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	archivedAt := ""
	if view == "archive" {
		archivedAt = now
	}
	_, err := tx.ExecContext(ctx, `
			INSERT INTO workflow_overrides (local_msg_id, owner_id, view, archived_at, updated_at)
			VALUES (?, ?, ?, ?, ?)
			ON CONFLICT(local_msg_id) DO UPDATE SET
				view = excluded.view,
				archived_at = excluded.archived_at,
				defer_until = '', defer_label = '',
				updated_at = excluded.updated_at
			WHERE workflow_overrides.owner_id = excluded.owner_id`,
		localMsgID, ownerID, view, archivedAt, now)
	return err
}

// ClearWorkflowOverride removes a workflow override (e.g. when moved back to Inbox).
func (s *Store) ClearWorkflowOverride(ctx context.Context, ownerID, localMsgID string) error {
	return s.Durable.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM workflow_overrides WHERE owner_id = ? AND local_msg_id = ?`, ownerID, localMsgID)
		return err
	})
}

// UpdateMessageUnread optimistically updates a message's unread flag in mailcache.db and bumps cache_revision.
func (s *Store) UpdateMessageUnread(ctx context.Context, ownerID, localMsgID string, unread bool) (uint64, error) {
	var rev uint64
	err := s.Cache().Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`UPDATE messages SET unread = ? WHERE owner_id = ? AND local_msg_id = ?`,
			boolInt(unread), ownerID, localMsgID); err != nil {
			return err
		}
		var err error
		rev, err = s.BumpCacheRevisionTx(ctx, tx, ownerID)
		return err
	})
	return rev, err
}

// UpdateMessageView optimistically updates a message's view in mailcache.db and bumps cache_revision.
func (s *Store) UpdateMessageView(ctx context.Context, ownerID, localMsgID, view string) (uint64, error) {
	var rev uint64
	err := s.Cache().Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`UPDATE messages SET view = ?, defer_until = '', defer_label = '' WHERE owner_id = ? AND local_msg_id = ?`,
			view, ownerID, localMsgID); err != nil {
			return err
		}
		var err error
		rev, err = s.BumpCacheRevisionTx(ctx, tx, ownerID)
		return err
	})
	return rev, err
}

// BumpOwnerRevision increments the owner's cache_revision without modifying message rows
// (used when durable drafts or outbound_operations change so SSE clients refresh cleanly).
func (s *Store) BumpOwnerRevision(ctx context.Context, ownerID string) (uint64, error) {
	var rev uint64
	err := s.Cache().Write(ctx, func(tx *sql.Tx) error {
		var err error
		rev, err = s.BumpCacheRevisionTx(ctx, tx, ownerID)
		return err
	})
	return rev, err
}
