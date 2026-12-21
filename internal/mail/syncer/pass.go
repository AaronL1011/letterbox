package syncer

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"github.com/aaronl1011/letterbox/internal/mail/accounts"
)

// A pass owns its observations, not a long-running database transaction. Take
// inventory before importing: on an Archive -> INBOX move the old membership
// may still be cached when we see the destination, and vice versa.
type inventory struct {
	meta MailboxMeta
	uids []uint32 // ascending
}

type syncPass struct {
	manager       *Manager
	account       accounts.Account
	folders       map[string]inventory
	revision      uint64
	pendingUnread map[string]bool
	aliasReport   *AliasReport
	aliasOnly     bool
}

func (p *syncPass) scan(ctx context.Context, sess Session, targets []folderTarget) error {
	p.folders = make(map[string]inventory)
	for _, t := range targets {
		meta, err := sess.Select(ctx, t.name)
		var uids []uint32
		if err == nil {
			uids, err = sess.SearchAllUIDs(ctx)
		}
		if err != nil {
			if t.required || ctx.Err() != nil {
				return fmt.Errorf("scan %s: %w", t.name, err)
			}
			if t.alias != nil {
				t.alias.failed()
			}
			p.manager.log.Debug("syncer: optional mailbox unavailable", "mailbox", t.name, "err", err)
			continue
		}
		slices.Sort(uids)
		p.folders[t.name] = inventory{meta: meta, uids: uids}
	}
	return nil
}

// A failed flag write may need a fresh UID. Keep the optimistic state until
// the intent is confirmed, superseded, or permanently failed. Membership
// flags still record the actual server observation.
func (p *syncPass) loadPendingFlags(ctx context.Context) error {
	p.pendingUnread = make(map[string]bool)
	return p.manager.store.Durable.Read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT local_msg_id, op FROM remote_mutations
			WHERE owner_id = ? AND account_id = ? AND status = 'pending' AND op IN ('mark_read','mark_unread')`, p.account.OwnerID, p.account.ID)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id, op string
			if err := rows.Scan(&id, &op); err != nil {
				return err
			}
			p.pendingUnread[id] = op == "mark_unread"
		}
		return rows.Err()
	})
}

func (p *syncPass) unread(id string, flags []string) bool {
	if desired, ok := p.pendingUnread[id]; ok {
		return desired
	}
	return !hasFlag(flags, `\Seen`)
}

// Commit the cursor with the corresponding changes. Remember only committed
// cursors, including when a later fetch, folder or checkpoint fails.
func (p *syncPass) write(ctx context.Context, fn func(*sql.Tx) error) error {
	var rev uint64
	store := p.manager.store
	err := store.Cache().Write(ctx, func(tx *sql.Tx) error {
		if err := fn(tx); err != nil {
			return err
		}
		var err error
		rev, err = store.BumpCacheRevisionTx(ctx, tx, p.account.OwnerID)
		return err
	})
	if err == nil {
		p.revision = rev
	}
	return err
}

func (p *syncPass) publish() {
	if p.revision != 0 {
		// An expunge or move can affect any derived view, not just its IMAP folder.
		p.manager.publishRev(p.account.OwnerID, p.account.ID, p.revision, nil)
	}
}

// Message-ID is evidence for a move/reset, not a primary key. Never borrow a
// live copy's identity or infer a move from a failed SELECT. In particular,
// sending to oneself creates two independent copies with the same Message-ID.
func (p *syncPass) resolveLocalMsgID(ctx context.Context, rfcID, mailbox string, validity, uid uint32) (string, error) {
	a := p.account
	store := p.manager.store
	id, err := store.LookupIdentity(ctx, a.OwnerID, a.ID, mailbox, int64(validity), int64(uid))
	if !errors.Is(err, sql.ErrNoRows) {
		return id, err
	}
	if rfcID == "" {
		return newID("msg"), nil
	}
	var candidates []string
	err = store.Durable.Read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT local_msg_id, mailbox_name, uidvalidity, uid
			FROM identity_ledger WHERE owner_id = ? AND account_id = ? AND rfc_message_id = ?`, a.OwnerID, a.ID, rfcID)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var oldID, source string
			var generation, oldUID uint32
			if err := rows.Scan(&oldID, &source, &generation, &oldUID); err != nil {
				return err
			}
			old, ok := p.folders[source]
			if !ok || (source == a.SentMailbox) != (mailbox == a.SentMailbox) {
				continue
			}
			if generation == old.meta.UIDValidity {
				if _, present := slices.BinarySearch(old.uids, oldUID); present || source == mailbox {
					continue
				}
			}
			candidates = append(candidates, oldID)
		}
		return rows.Err()
	})
	if err != nil {
		return "", err
	}
	if len(candidates) == 1 {
		return candidates[0], nil
	}
	return newID("msg"), nil
}
