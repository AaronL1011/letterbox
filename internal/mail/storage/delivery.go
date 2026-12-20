package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// Wire MIME cannot recover the local reply link or exact editor contents.
// Consume the snapshot in the same transaction as cancellation/rejection.
func restoreSnapshot(ctx context.Context, tx *sql.Tx, op OutboundOp) error {
	if op.DraftSnapshot == "" {
		return nil
	}
	var d Draft
	if err := json.Unmarshal([]byte(op.DraftSnapshot), &d); err != nil {
		return err
	}
	d.ID, d.OwnerID = op.DraftID, op.OwnerID
	// Restore at a new revision, invalidating every tab open before Send.
	var previous int64
	err := tx.QueryRowContext(ctx, `DELETE FROM closed_drafts WHERE owner_id=? AND id=? RETURNING revision`, d.OwnerID, d.ID).Scan(&previous)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	d.Revision = 0
	if err := saveDraftTx(ctx, tx, d); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE drafts SET revision=? WHERE owner_id=? AND id=?`, previous+2, d.OwnerID, d.ID); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE outbound_operations SET draft_snapshot = '' WHERE id = ?`, op.ID)
	return err
}

// RecoverInterrupted runs once, before the single outbound worker starts.
// A crashed process could have received the SMTP 250 but not committed it.
// Never put such an operation back into the submission queue.
func (s *Store) RecoverInterrupted(ctx context.Context) (map[string]bool, error) {
	owners := make(map[string]bool)
	err := s.Durable.Write(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `UPDATE outbound_operations SET status = 'uncertain',
			last_error = 'Delivery was interrupted before the result could be saved.', updated_at = ?
			WHERE status = 'sending' RETURNING owner_id`, time.Now().UTC().Format(time.RFC3339Nano))
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			owners[id] = true
		}
		return rows.Err()
	})
	return owners, err
}

func (s *Store) MarkOutboundUncertain(ctx context.Context, opID, detail string) error {
	return s.Durable.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE outbound_operations SET status = 'uncertain',
			last_error = ?, updated_at = ? WHERE id = ? AND status = 'sending'`, detail, time.Now().UTC().Format(time.RFC3339Nano), opID)
		return err
	})
}

// ClaimSentAppend leases only SMTP-accepted operations. A crash leaves a
// recoverable Sent copy, never a second SMTP submission.
func (s *Store) ClaimSentAppend(ctx context.Context, now time.Time) (OutboundOp, bool, error) {
	var op OutboundOp
	err := s.Durable.Write(ctx, func(tx *sql.Tx) error {
		var err error
		op, err = scanOutboundRow(tx.QueryRowContext(ctx, `UPDATE outbound_operations
			SET append_after = ?, append_attempts = append_attempts + 1
			WHERE id = (SELECT id FROM outbound_operations
			 WHERE status = 'sent' AND sent_append_state IN ('pending','failed') AND append_after <= ?
			 ORDER BY append_after, created_at LIMIT 1) RETURNING `+outboundSelectCols,
			now.Add(2*time.Minute).Unix(), now.Unix()))
		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		return OutboundOp{}, false, nil
	}
	return op, err == nil, err
}

func (s *Store) RecordAppendFailure(ctx context.Context, op OutboundOp, detail string) error {
	// Cap retries at one per hour; retain the MIME and visible warning.
	delay := min(5*time.Second<<min(op.AppendAttempts, 10), time.Hour)
	now := time.Now().UTC()
	return s.Durable.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE outbound_operations SET sent_append_state = 'failed',
			append_after = ?, last_error = ?, updated_at = ? WHERE id = ? AND status = 'sent'`,
			now.Add(delay).Unix(), detail, now.Format(time.RFC3339Nano), op.ID)
		return err
	})
}
