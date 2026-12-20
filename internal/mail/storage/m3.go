package storage

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"
	"time"
)

// WorkflowOverride holds durable user workflow state for a single message (survives cache wipe & restart).
type WorkflowOverride struct {
	LocalMsgID        string
	OwnerID           string
	View              string // inbox | reading | receipts | later | archive | screening
	ArchivedAt        string
	DeferUntil        string // RFC3339 UTC or "" for indefinite Later
	DeferLabel        string // human label e.g. "Tomorrow morning", "Monday morning", "When I have time"
	SenderReviewState string // none | pending | accepted | declined
	AllowRemoteImages bool
	UpdatedAt         string
}

// SenderDecision records a scoped screening decision for (owner, delivered_to, sender_email).
type SenderDecision struct {
	ID          string
	OwnerID     string
	DeliveredTo string
	SenderEmail string
	Destination string // inbox | reading | receipts | archive
	CreatedAt   string
	UpdatedAt   string
}

// DueLaterResult describes a deferred message returned to Inbox when its timer fired.
type DueLaterResult struct {
	OwnerID    string
	AccountID  string
	LocalMsgID string
	Revision   uint64
}

// GetWorkflowOverride returns the durable workflow override for localMsgID, if any.
func (s *Store) GetWorkflowOverride(ctx context.Context, ownerID, localMsgID string) (WorkflowOverride, bool, error) {
	var o WorkflowOverride
	var allowImg int
	var found bool
	err := s.Durable.Read(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `
			SELECT local_msg_id, owner_id, view, archived_at, defer_until, defer_label,
			       sender_review_state, allow_remote_images, updated_at
			FROM workflow_overrides
			WHERE owner_id = ? AND local_msg_id = ?`, ownerID, localMsgID).
			Scan(&o.LocalMsgID, &o.OwnerID, &o.View, &o.ArchivedAt, &o.DeferUntil, &o.DeferLabel,
				&o.SenderReviewState, &allowImg, &o.UpdatedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		o.AllowRemoteImages = allowImg != 0
		found = true
		return nil
	})
	return o, found, err
}

// SetLaterOverride durably defers localMsgID to the Later view with an optional return timer and label,
// and updates the cached message row atomically.
func (s *Store) SetLaterOverride(ctx context.Context, ownerID, localMsgID, deferUntil, deferLabel string) (uint64, error) {
	now := time.Now().UTC().Format(time.RFC3339)
	if err := s.Durable.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO workflow_overrides (
				local_msg_id, owner_id, view, archived_at, defer_until, defer_label, sender_review_state, updated_at
			) VALUES (?, ?, 'later', '', ?, ?, 'none', ?)
			ON CONFLICT(local_msg_id) DO UPDATE SET
				view = 'later',
				archived_at = '',
				defer_until = excluded.defer_until,
				defer_label = excluded.defer_label,
				updated_at = excluded.updated_at
			WHERE workflow_overrides.owner_id = excluded.owner_id`,
			localMsgID, ownerID, deferUntil, deferLabel, now)
		return err
	}); err != nil {
		return 0, err
	}

	var rev uint64
	err := s.Cache().Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			UPDATE messages SET view = 'later', defer_until = ?, defer_label = ?
			WHERE owner_id = ? AND local_msg_id = ?`,
			deferUntil, deferLabel, ownerID, localMsgID); err != nil {
			return err
		}
		var err error
		rev, err = s.BumpCacheRevisionTx(ctx, tx, ownerID)
		return err
	})
	return rev, err
}

// ClearLaterOverride moves a message out of Later into destView, clearing defer_until & defer_label
// while preserving allow_remote_images and sender_review_state.
func (s *Store) ClearLaterOverride(ctx context.Context, ownerID, localMsgID, destView string) (uint64, error) {
	if destView == "" {
		destView = "inbox"
	}
	now := time.Now().UTC().Format(time.RFC3339)
	if err := s.Durable.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO workflow_overrides (
				local_msg_id, owner_id, view, archived_at, defer_until, defer_label, sender_review_state, updated_at
			) VALUES (?, ?, ?, '', '', '', 'none', ?)
			ON CONFLICT(local_msg_id) DO UPDATE SET
				view = excluded.view,
				defer_until = '',
				defer_label = '',
				updated_at = excluded.updated_at
			WHERE workflow_overrides.owner_id = excluded.owner_id`,
			localMsgID, ownerID, destView, now)
		return err
	}); err != nil {
		return 0, err
	}

	var rev uint64
	err := s.Cache().Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			UPDATE messages SET view = ?, defer_until = '', defer_label = ''
			WHERE owner_id = ? AND local_msg_id = ?`,
			destView, ownerID, localMsgID); err != nil {
			return err
		}
		var err error
		rev, err = s.BumpCacheRevisionTx(ctx, tx, ownerID)
		return err
	})
	return rev, err
}

// ProcessDueLaterReminders returns all Later messages whose durable defer_until <= now
// back to Inbox (marking them unread so they surface gently) and bumps each owner's cache revision.
func (s *Store) ProcessDueLaterReminders(ctx context.Context, now time.Time) ([]DueLaterResult, error) {
	cutoff := now.UTC().Format(time.RFC3339)
	type dueRow struct {
		ownerID    string
		localMsgID string
	}
	var due []dueRow
	if err := s.Durable.Write(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT owner_id, local_msg_id FROM workflow_overrides
			WHERE view = 'later' AND defer_until != '' AND defer_until <= ?`, cutoff)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var r dueRow
			if err := rows.Scan(&r.ownerID, &r.localMsgID); err != nil {
				return err
			}
			due = append(due, r)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for _, d := range due {
			if _, err := tx.ExecContext(ctx, `
				UPDATE workflow_overrides
				SET view = 'inbox', defer_until = '', defer_label = '', updated_at = ?
				WHERE owner_id = ? AND local_msg_id = ?`,
				cutoff, d.ownerID, d.localMsgID); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if len(due) == 0 {
		return nil, nil
	}

	results := make([]DueLaterResult, 0, len(due))
	err := s.Cache().Write(ctx, func(tx *sql.Tx) error {
		for _, d := range due {
			var accountID string
			_ = tx.QueryRowContext(ctx,
				`SELECT account_id FROM messages WHERE owner_id = ? AND local_msg_id = ?`,
				d.ownerID, d.localMsgID).Scan(&accountID)
			if _, err := tx.ExecContext(ctx, `
				UPDATE messages
				SET view = 'inbox', unread = 1, defer_until = '', defer_label = ''
				WHERE owner_id = ? AND local_msg_id = ?`,
				d.ownerID, d.localMsgID); err != nil {
				return err
			}
			rev, err := s.BumpCacheRevisionTx(ctx, tx, d.ownerID)
			if err != nil {
				return err
			}
			results = append(results, DueLaterResult{
				OwnerID:    d.ownerID,
				AccountID:  accountID,
				LocalMsgID: d.localMsgID,
				Revision:   rev,
			})
		}
		return nil
	})
	return results, err
}

// SetMessageRemoteImages persists a per-message remote image opt-in in durable.db.
func (s *Store) SetMessageRemoteImages(ctx context.Context, ownerID, localMsgID string, allow bool) error {
	now := time.Now().UTC().Format(time.RFC3339)
	return s.Durable.Write(ctx, func(tx *sql.Tx) error {
		var existing int
		err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM workflow_overrides WHERE owner_id = ? AND local_msg_id = ?`,
			ownerID, localMsgID).Scan(&existing)
		if err != nil {
			return err
		}
		if existing > 0 {
			_, err = tx.ExecContext(ctx, `
				UPDATE workflow_overrides SET allow_remote_images = ?, updated_at = ?
				WHERE owner_id = ? AND local_msg_id = ?`,
				boolInt(allow), now, ownerID, localMsgID)
			return err
		}
		// Keep view empty so computeView does not override natural routing when only toggling remote images.
		_, err = tx.ExecContext(ctx, `
			INSERT INTO workflow_overrides (
				local_msg_id, owner_id, view, archived_at, defer_until, defer_label,
				sender_review_state, allow_remote_images, updated_at
			) VALUES (?, ?, '', '', '', '', 'none', ?, ?)`,
			localMsgID, ownerID, boolInt(allow), now)
		return err
	})
}

// --- Sender screening (per-delivered-address) ---

// GetSenderDecision looks up a durable screening decision for (ownerID, deliveredTo, senderEmail).
func (s *Store) GetSenderDecision(ctx context.Context, ownerID, deliveredTo, senderEmail string) (SenderDecision, bool, error) {
	del := strings.ToLower(strings.TrimSpace(deliveredTo))
	snd := strings.ToLower(strings.TrimSpace(senderEmail))
	if del == "" || snd == "" {
		return SenderDecision{}, false, nil
	}
	var d SenderDecision
	var found bool
	err := s.Durable.Read(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `
			SELECT id, owner_id, delivered_to, sender_email, destination, created_at, updated_at
			FROM sender_decisions
			WHERE owner_id = ? AND delivered_to = ? AND sender_email = ?`,
			ownerID, del, snd).
			Scan(&d.ID, &d.OwnerID, &d.DeliveredTo, &d.SenderEmail, &d.Destination, &d.CreatedAt, &d.UpdatedAt)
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

// UpsertSenderDecision records a durable sender screening decision scoped strictly to (owner, delivered_to, sender_email).
func (s *Store) UpsertSenderDecision(ctx context.Context, ownerID, deliveredTo, senderEmail, destination string) error {
	del := strings.ToLower(strings.TrimSpace(deliveredTo))
	snd := strings.ToLower(strings.TrimSpace(senderEmail))
	if del == "" || snd == "" {
		return errors.New("delivered_to and sender_email are required")
	}
	switch destination {
	case "inbox", "reading", "receipts", "archive":
	default:
		destination = "inbox"
	}
	now := time.Now().UTC().Format(time.RFC3339)
	id := newM3ID("sdec")
	return s.Durable.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO sender_decisions (id, owner_id, delivered_to, sender_email, destination, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(owner_id, delivered_to, sender_email) DO UPDATE SET
				destination = excluded.destination,
				updated_at = excluded.updated_at`,
			id, ownerID, del, snd, destination, now, now)
		return err
	})
}

// DeleteSenderDecision removes a scoped sender decision (used for Undo).
func (s *Store) DeleteSenderDecision(ctx context.Context, ownerID, deliveredTo, senderEmail string) error {
	del := strings.ToLower(strings.TrimSpace(deliveredTo))
	snd := strings.ToLower(strings.TrimSpace(senderEmail))
	return s.Durable.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			DELETE FROM sender_decisions
			WHERE owner_id = ? AND delivered_to = ? AND sender_email = ?`,
			ownerID, del, snd)
		return err
	})
}

// HasPriorSentTo reports whether ownerID has previously sent a message to senderEmail.
func (s *Store) HasPriorSentTo(ctx context.Context, ownerID, senderEmail string) bool {
	snd := strings.ToLower(strings.TrimSpace(senderEmail))
	if snd == "" {
		return false
	}
	var n int
	_ = s.Cache().Read(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM messages
			WHERE owner_id = ? AND is_sent = 1 AND LOWER(to_header) LIKE ?`,
			ownerID, "%"+snd+"%").Scan(&n)
	})
	return n > 0
}

// ListScreeningMessages returns messages waiting in the New senders review queue, optionally filtered by areaID.
func (s *Store) ListScreeningMessages(ctx context.Context, ownerID, areaID string) ([]CachedMessage, error) {
	return s.ListMessages(ctx, ownerID, "screening", areaID, "")
}

// ResolveScreeningDecision applies a decision to the sender/address pair, except
// for "once", which dismisses just this message without touching sender rules.
func (s *Store) ResolveScreeningDecision(ctx context.Context, ownerID, localMsgID, destView string) (CachedMessage, uint64, error) {
	msg, err := s.GetMessage(ctx, ownerID, localMsgID)
	if err != nil {
		return CachedMessage{}, 0, err
	}
	once := destView == "once"
	switch destView {
	case "once":
		destView = "archive"
	case "inbox", "reading", "receipts", "archive":
	default:
		destView = "inbox"
	}
	reviewState := "accepted"
	if destView == "archive" {
		reviewState = "declined"
	}
	if once {
		reviewState = "dismissed"
	} else if err := s.UpsertSenderDecision(ctx, ownerID, msg.DeliveredTo, msg.SenderEmail, destView); err != nil {
		return CachedMessage{}, 0, err
	}
	now := time.Now().UTC().Format(time.RFC3339)
	archivedAt := ""
	if destView == "archive" {
		archivedAt = now
	}
	if err := s.Durable.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO workflow_overrides (
				local_msg_id, owner_id, view, archived_at, defer_until, defer_label, sender_review_state, updated_at
			) VALUES (?, ?, ?, ?, '', '', ?, ?)
			ON CONFLICT(local_msg_id) DO UPDATE SET
				view = excluded.view,
				archived_at = excluded.archived_at,
				sender_review_state = excluded.sender_review_state,
				updated_at = excluded.updated_at
			WHERE workflow_overrides.owner_id = excluded.owner_id`,
			localMsgID, ownerID, destView, archivedAt, reviewState, now)
		return err
	}); err != nil {
		return CachedMessage{}, 0, err
	}

	var rev uint64
	err = s.Cache().Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			UPDATE messages
			SET view = ?, sender_review_state = ?
			WHERE owner_id = ? AND (
				local_msg_id = ?
				OR (NOT ? AND view = 'screening' AND LOWER(delivered_to) = LOWER(?) AND LOWER(sender_email) = LOWER(?))
			)`,
			destView, reviewState, ownerID, localMsgID, once, msg.DeliveredTo, msg.SenderEmail); err != nil {
			return err
		}
		var err error
		rev, err = s.BumpCacheRevisionTx(ctx, tx, ownerID)
		return err
	})
	return msg, rev, err
}

// UndoScreeningDecision restores localMsgID back to the New senders screening queue and deletes
// the scoped sender_decisions entry.
func (s *Store) UndoScreeningDecision(ctx context.Context, ownerID, localMsgID string) (CachedMessage, uint64, error) {
	msg, err := s.GetMessage(ctx, ownerID, localMsgID)
	if err != nil {
		return CachedMessage{}, 0, err
	}
	if msg.SenderReviewState != "dismissed" {
		if err := s.DeleteSenderDecision(ctx, ownerID, msg.DeliveredTo, msg.SenderEmail); err != nil {
			return CachedMessage{}, 0, err
		}
	}
	now := time.Now().UTC().Format(time.RFC3339)
	if err := s.Durable.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO workflow_overrides (
				local_msg_id, owner_id, view, archived_at, defer_until, defer_label, sender_review_state, updated_at
			) VALUES (?, ?, 'screening', '', '', '', 'pending', ?)
			ON CONFLICT(local_msg_id) DO UPDATE SET
				view = 'screening',
				archived_at = '',
				sender_review_state = 'pending',
				updated_at = excluded.updated_at
			WHERE workflow_overrides.owner_id = excluded.owner_id`,
			localMsgID, ownerID, now)
		return err
	}); err != nil {
		return CachedMessage{}, 0, err
	}
	var rev uint64
	err = s.Cache().Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			UPDATE messages SET view = 'screening', sender_review_state = 'pending'
			WHERE owner_id = ? AND local_msg_id = ?`, ownerID, localMsgID); err != nil {
			return err
		}
		var err error
		rev, err = s.BumpCacheRevisionTx(ctx, tx, ownerID)
		return err
	})
	return msg, rev, err
}

func newM3ID(prefix string) string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return prefix + "_" + hex.EncodeToString(b[:])
}
