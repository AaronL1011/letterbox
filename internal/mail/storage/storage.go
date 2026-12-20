// Package storage manages Letterbox's two-plane data ownership on top of SQLite:
//
//   - Durable store (durable.db): owner-owned configuration, areas, address rules
//     (exact / wildcard / sparse overrides), sender decisions, workflow overrides,
//     local identity ledger, drafts, outbound operations, and pending remote mutations.
//     NEVER wiped during a cache rebuild.
//   - Mail cache (mailcache.db): synced mailbox checkpoints, message metadata,
//     parsed/sanitized body cache, mailbox memberships, FTS5 search index, and a
//     monotonic per-owner cache revision counter for the cache→SSE bridge.
//     Completely rebuildable from upstream IMAP + retained blobs.
//   - Secrets (secrets.db): AES-256-GCM encrypted credentials via platform/secrets.
//   - Blobs (blobs/): content-addressed raw .eml files, attachments, and frozen MIME.
package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/aaronl1011/letterbox/internal/platform/blob"
	"github.com/aaronl1011/letterbox/internal/platform/db"
	"github.com/aaronl1011/letterbox/internal/platform/secrets"
)

//go:embed migrations/durable/*.sql migrations/cache/*.sql
var migrationsFS embed.FS

// Store bundles Letterbox's separated durable, cache, secrets, and blob stores.
type Store struct {
	dataDir string
	Secrets *secrets.Store
	Blobs   blob.Store

	Durable *db.DB

	cacheMu sync.RWMutex
	cache   *db.DB
}

// Open initializes all Letterbox storage planes inside dataDir.
func Open(ctx context.Context, dataDir string, secretKey []byte) (*Store, error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, fmt.Errorf("storage: mkdir %s: %w", dataDir, err)
	}
	sec, err := secrets.Open(ctx, filepath.Join(dataDir, "secrets.db"), secretKey)
	if err != nil {
		return nil, err
	}
	blobs := blob.Dir{Root: filepath.Join(dataDir, "blobs")}
	durableDB, err := openMigrated(ctx, filepath.Join(dataDir, "durable.db"), "durable", "migrations/durable")
	if err != nil {
		_ = sec.Close()
		return nil, err
	}
	cacheDB, err := openMigrated(ctx, filepath.Join(dataDir, "mailcache.db"), "cache", "migrations/cache")
	if err != nil {
		_ = durableDB.Close()
		_ = sec.Close()
		return nil, err
	}
	return &Store{
		dataDir: dataDir,
		Secrets: sec,
		Blobs:   blobs,
		Durable: durableDB,
		cache:   cacheDB,
	}, nil
}

// Cache returns the current rebuildable mailcache DB handle.
func (s *Store) Cache() *db.DB {
	s.cacheMu.RLock()
	defer s.cacheMu.RUnlock()
	return s.cache
}

// PutBlob stores content-addressed bytes scoped to ownerID and returns the SHA-256 hex hash.
func (s *Store) PutBlob(ctx context.Context, ownerID, contentType string, data []byte) (string, error) {
	sum := sha256.Sum256(data)
	hash := hex.EncodeToString(sum[:])
	key := blob.Key(ownerID, hash)
	if _, err := s.Blobs.Stat(ctx, key); err == nil {
		return hash, nil
	}
	if err := s.Blobs.Put(ctx, key, bytes.NewReader(data), blob.Info{Size: int64(len(data)), Type: contentType}); err != nil {
		return "", fmt.Errorf("storage: put blob: %w", err)
	}
	return hash, nil
}

// OpenBlob opens a content-addressed blob strictly scoped to ownerID.
func (s *Store) OpenBlob(ctx context.Context, ownerID, hash string) (blob.Object, error) {
	return s.Blobs.Open(ctx, blob.Key(ownerID, hash))
}

// Close closes every SQLite pool cleanly.
func (s *Store) Close() error {
	s.cacheMu.Lock()
	c := s.cache
	s.cache = nil
	s.cacheMu.Unlock()

	var errs []error
	if c != nil {
		errs = append(errs, c.Close())
	}
	if s.Durable != nil {
		errs = append(errs, s.Durable.Close())
	}
	if s.Secrets != nil {
		errs = append(errs, s.Secrets.Close())
	}
	return errors.Join(errs...)
}

// ResetCache destroys and recreates mailcache.db cleanly while leaving durable.db,
// secrets.db, and blobs/ completely untouched.
func (s *Store) ResetCache(ctx context.Context) error {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()

	if s.cache != nil {
		if err := s.cache.Close(); err != nil {
			return fmt.Errorf("storage: close cache: %w", err)
		}
		s.cache = nil
	}
	base := filepath.Join(s.dataDir, "mailcache.db")
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err := os.Remove(base + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("storage: remove %s: %w", base+suffix, err)
		}
	}
	reopened, err := openMigrated(ctx, base, "cache", "migrations/cache")
	if err != nil {
		return err
	}
	s.cache = reopened
	return nil
}

func openMigrated(ctx context.Context, file, name, subdir string) (*db.DB, error) {
	database, err := db.Open(file)
	if err != nil {
		return nil, fmt.Errorf("storage: open %s: %w", name, err)
	}
	sub, err := fs.Sub(migrationsFS, subdir)
	if err != nil {
		_ = database.Close()
		return nil, fmt.Errorf("storage: sub %s: %w", subdir, err)
	}
	database.Migrations(name, sub)
	if err := database.Migrate(ctx); err != nil {
		_ = database.Close()
		return nil, fmt.Errorf("storage: migrate %s: %w", name, err)
	}
	return database, nil
}

// Draft is a durable mutable draft stored in durable.db.
type Draft struct {
	Editor        Editor
	ID            string
	OwnerID       string
	AccountID     string
	FromAddress   string
	ToJSON        string
	CcJSON        string
	BccJSON       string
	Subject       string
	BodyText      string
	ReplyToMsgID  string
	InReplyTo     string
	ReferencesHdr string
	Revision      int64
	UpdatedAt     string
}

// SaveDraft inserts or updates a draft in durable.db.
func (s *Store) SaveDraft(ctx context.Context, d Draft) error {
	return s.Durable.Write(ctx, func(tx *sql.Tx) error { return saveDraftTx(ctx, tx, d) })
}

func saveDraftTx(ctx context.Context, tx *sql.Tx, d Draft) error {
	if err := checkDraft(ctx, tx, d.OwnerID, d.ID, &d.Revision); err != nil {
		return err
	}
	if err := pinFiles(ctx, tx, d.OwnerID, d.Editor.Files); err != nil {
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if d.ToJSON == "" {
		d.ToJSON = "[]"
	}
	if d.CcJSON == "" {
		d.CcJSON = "[]"
	}
	if d.BccJSON == "" {
		d.BccJSON = "[]"
	}
	_, err := tx.ExecContext(ctx, `
			INSERT INTO drafts (
				id, owner_id, account_id, from_address, to_json, cc_json, bcc_json,
				subject, body_text, reply_to_msg_id, in_reply_to, references_hdr, revision, updated_at, editor
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET
				account_id = excluded.account_id,
				from_address = excluded.from_address,
				to_json = excluded.to_json,
				cc_json = excluded.cc_json,
				bcc_json = excluded.bcc_json,
				subject = excluded.subject,
				body_text = excluded.body_text,
				reply_to_msg_id = excluded.reply_to_msg_id,
				in_reply_to = excluded.in_reply_to,
				references_hdr = excluded.references_hdr,
				revision = drafts.revision + 1, editor = excluded.editor,
				updated_at = excluded.updated_at
			WHERE drafts.owner_id = excluded.owner_id`,
		d.ID, d.OwnerID, d.AccountID, d.FromAddress, d.ToJSON, d.CcJSON, d.BccJSON,
		d.Subject, d.BodyText, d.ReplyToMsgID, d.InReplyTo, d.ReferencesHdr, d.Revision+1, now, d.Editor)
	return err
}

// GetDraft fetches a draft scoped to ownerID.
func (s *Store) GetDraft(ctx context.Context, ownerID, id string) (Draft, error) {
	var d Draft
	err := s.Durable.Read(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `
			SELECT id, owner_id, account_id, from_address, to_json, cc_json, bcc_json,
			       subject, body_text, reply_to_msg_id, in_reply_to, references_hdr, revision, updated_at, editor
			FROM drafts WHERE id = ? AND owner_id = ?`, id, ownerID).
			Scan(&d.ID, &d.OwnerID, &d.AccountID, &d.FromAddress, &d.ToJSON, &d.CcJSON, &d.BccJSON,
				&d.Subject, &d.BodyText, &d.ReplyToMsgID, &d.InReplyTo, &d.ReferencesHdr, &d.Revision, &d.UpdatedAt, &d.Editor)
	})
	return d, err
}

// RecordIdentity upserts a durable local message identity mapping in durable.db.
func (s *Store) RecordIdentity(ctx context.Context, localMsgID, ownerID, accountID, rfcMsgID, mailbox string, uidValidity, uid int64) error {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	return s.Durable.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO identity_ledger (local_msg_id, owner_id, account_id, rfc_message_id, mailbox_name, uidvalidity, uid, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(local_msg_id) DO UPDATE SET
				mailbox_name = excluded.mailbox_name,
				uidvalidity = excluded.uidvalidity,
				uid = excluded.uid,
				updated_at = excluded.updated_at
			WHERE identity_ledger.owner_id = excluded.owner_id`,
			localMsgID, ownerID, accountID, rfcMsgID, mailbox, uidValidity, uid, now, now)
		return err
	})
}

// LookupIdentity returns the local_msg_id for an (owner, account, mailbox, uidvalidity, uid) tuple.
func (s *Store) LookupIdentity(ctx context.Context, ownerID, accountID, mailbox string, uidValidity, uid int64) (string, error) {
	var localID string
	err := s.Durable.Read(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `
			SELECT local_msg_id FROM identity_ledger
			WHERE owner_id = ? AND account_id = ? AND mailbox_name = ? AND uidvalidity = ? AND uid = ?`,
			ownerID, accountID, mailbox, uidValidity, uid).Scan(&localID)
	})
	return localID, err
}

// CachedMessage represents a message row stored in mailcache.db.
type CachedMessage struct {
	LocalMsgID            string
	OwnerID               string
	AccountID             string
	ConversationID        string
	RFCMessageID          string
	InReplyTo             string
	SenderName            string
	SenderEmail           string
	DeliveredTo           string
	AttributionConfidence string
	MatchedRuleID         string
	MatchedRulePattern    string
	AttributionEvidence   string
	AreaID                string
	View                  string
	Subject               string
	Preview               string
	BodyText              string
	SanitizedHTML         string
	BlockedRemoteImages   int
	RawBlobKey            string
	ReplyToHeader         string
	ToHeader              string
	CcHeader              string
	ReferencesHdr         string
	HasAttachments        bool
	Unread                bool
	IsSent                bool
	ReceivedAt            string
	DeferUntil            string
	DeferLabel            string
	SenderReviewState     string
}

// AttachmentMeta describes an attachment or inline CID resource stored in blobs/.
type AttachmentMeta struct {
	ID          string
	OwnerID     string
	LocalMsgID  string
	Filename    string
	ContentType string
	ContentID   string
	IsInline    bool
	SizeBytes   int64
	BlobKey     string
}

// UpsertCachedMessage commits a message into mailcache.db, refreshes FTS5 via triggers,
// and atomically increments the owner's cache_revision, returning the new revision.
func (s *Store) UpsertCachedMessage(ctx context.Context, m CachedMessage) (uint64, error) {
	var rev uint64
	err := s.Cache().Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO messages (
				local_msg_id, owner_id, account_id, conversation_id, rfc_message_id, in_reply_to,
				sender_name, sender_email, delivered_to, attribution_confidence, matched_rule_id,
				area_id, view, subject, preview, body_text, sanitized_html, blocked_remote_images,
				raw_blob_key, has_attachments, unread, is_sent, received_at, to_header, cc_header, reply_to_header, references_hdr
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(local_msg_id) DO UPDATE SET
				area_id = excluded.area_id,
				view = excluded.view,
				subject = excluded.subject,
				preview = excluded.preview,
				body_text = excluded.body_text,
				sanitized_html = excluded.sanitized_html,
				blocked_remote_images = excluded.blocked_remote_images,
				unread = excluded.unread, to_header=excluded.to_header,cc_header=excluded.cc_header,reply_to_header=excluded.reply_to_header,references_hdr=excluded.references_hdr
			WHERE messages.owner_id = excluded.owner_id`,
			m.LocalMsgID, m.OwnerID, m.AccountID, m.ConversationID, m.RFCMessageID, m.InReplyTo,
			m.SenderName, m.SenderEmail, m.DeliveredTo, m.AttributionConfidence, m.MatchedRuleID,
			m.AreaID, m.View, m.Subject, m.Preview, m.BodyText, m.SanitizedHTML, m.BlockedRemoteImages,
			m.RawBlobKey, boolInt(m.HasAttachments), boolInt(m.Unread), boolInt(m.IsSent), m.ReceivedAt, m.ToHeader, m.CcHeader, m.ReplyToHeader, m.ReferencesHdr)
		if err != nil {
			return err
		}
		rev, err = s.BumpCacheRevisionTx(ctx, tx, m.OwnerID)
		return err
	})
	return rev, err
}

// BumpCacheRevisionTx atomically increments ownerID's monotonic cache_revision inside tx.
func (s *Store) BumpCacheRevisionTx(ctx context.Context, tx *sql.Tx, ownerID string) (uint64, error) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO cache_revisions (owner_id, revision, updated_at)
		VALUES (?, 1, ?)
		ON CONFLICT(owner_id) DO UPDATE SET revision = revision + 1, updated_at = excluded.updated_at`,
		ownerID, now); err != nil {
		return 0, err
	}
	var rev uint64
	if err := tx.QueryRowContext(ctx, `SELECT revision FROM cache_revisions WHERE owner_id = ?`, ownerID).Scan(&rev); err != nil {
		return 0, err
	}
	return rev, nil
}

// CacheRevision returns the owner's current monotonic cache revision (0 if none yet).
func (s *Store) CacheRevision(ctx context.Context, ownerID string) (uint64, error) {
	var rev uint64
	err := s.Cache().Read(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `SELECT revision FROM cache_revisions WHERE owner_id = ?`, ownerID).Scan(&rev)
		if errors.Is(err, sql.ErrNoRows) {
			rev = 0
			return nil
		}
		return err
	})
	return rev, err
}

const messageSelectCols = `
	m.local_msg_id, m.owner_id, m.account_id, m.conversation_id, m.rfc_message_id, m.in_reply_to,
	m.sender_name, m.sender_email, m.delivered_to, m.attribution_confidence, m.matched_rule_id,
	m.matched_rule_pattern, m.attribution_evidence,
	m.area_id, m.view, m.subject, m.preview, m.body_text, m.sanitized_html, m.blocked_remote_images,
	m.raw_blob_key, m.reply_to_header, m.to_header, m.cc_header, m.references_hdr, m.has_attachments, m.unread, m.is_sent, m.received_at,
	m.defer_until, m.defer_label, m.sender_review_state`

// ListMessages lists cached messages for ownerID, optionally filtered by view, areaID, or FTS5 query.
// In "Everything" (areaID == "" or "all"), duplicate copies of the same RFC Message-ID across
// different mailboxes are visually deduplicated.
func (s *Store) ListMessages(ctx context.Context, ownerID, view, areaID, query string) ([]CachedMessage, error) {
	var out []CachedMessage
	q := strings.TrimSpace(query)
	allAreas := areaID == "" || areaID == "all"
	err := s.Cache().Read(ctx, func(tx *sql.Tx) error {
		var (
			rows *sql.Rows
			err  error
		)
		if q != "" {
			ftsQuery := formatFTSQuery(q)
			if !allAreas {
				rows, err = tx.QueryContext(ctx, `
					SELECT `+messageSelectCols+`
					FROM messages m
					JOIN messages_fts f ON f.rowid = m.rowid
					WHERE m.owner_id = ? AND m.area_id = ? AND m.view != 'screening' AND messages_fts MATCH ?
					ORDER BY m.received_at DESC LIMIT 120`, ownerID, areaID, ftsQuery)
			} else {
				rows, err = tx.QueryContext(ctx, `
					SELECT `+messageSelectCols+`
					FROM messages m
					JOIN messages_fts f ON f.rowid = m.rowid
					WHERE m.owner_id = ? AND m.view != 'screening' AND messages_fts MATCH ?
					ORDER BY m.received_at DESC LIMIT 120`, ownerID, ftsQuery)
			}
		} else {
			if !allAreas {
				rows, err = tx.QueryContext(ctx, `
					SELECT `+messageSelectCols+`
					FROM messages m
					WHERE m.owner_id = ? AND m.view = ? AND m.area_id = ?
					ORDER BY m.received_at DESC LIMIT 120`, ownerID, view, areaID)
			} else {
				rows, err = tx.QueryContext(ctx, `
					SELECT `+messageSelectCols+`
					FROM messages m
					WHERE m.owner_id = ? AND m.view = ?
					ORDER BY m.received_at DESC LIMIT 120`, ownerID, view)
			}
		}
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		seenRFC := make(map[string]struct{})
		for rows.Next() {
			m, err := scanMessage(rows)
			if err != nil {
				return err
			}
			if allAreas && m.RFCMessageID != "" {
				if _, dup := seenRFC[m.RFCMessageID]; dup {
					continue
				}
				seenRFC[m.RFCMessageID] = struct{}{}
			}
			out = append(out, m)
		}
		return rows.Err()
	})
	return out, err
}

// GetMessage returns one cached message scoped to ownerID.
func (s *Store) GetMessage(ctx context.Context, ownerID, localMsgID string) (CachedMessage, error) {
	var m CachedMessage
	err := s.Cache().Read(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, `
			SELECT `+messageSelectCols+`
			FROM messages m WHERE m.owner_id = ? AND m.local_msg_id = ?`, ownerID, localMsgID)
		var err error
		m, err = scanMessageRow(row)
		return err
	})
	return m, err
}

// ListAttachments returns downloadable (non-inline) attachments for a message scoped to ownerID.
func (s *Store) ListAttachments(ctx context.Context, ownerID, localMsgID string) ([]AttachmentMeta, error) {
	var out []AttachmentMeta
	err := s.Cache().Read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT id, owner_id, local_msg_id, filename, content_type, content_id, is_inline, size_bytes, blob_key
			FROM message_attachments
			WHERE owner_id = ? AND local_msg_id = ? AND is_inline = 0
			ORDER BY id ASC`, ownerID, localMsgID)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var a AttachmentMeta
			var inl int
			if err := rows.Scan(&a.ID, &a.OwnerID, &a.LocalMsgID, &a.Filename, &a.ContentType, &a.ContentID, &inl, &a.SizeBytes, &a.BlobKey); err != nil {
				return err
			}
			a.IsInline = inl != 0
			out = append(out, a)
		}
		return rows.Err()
	})
	return out, err
}

// GetAttachment fetches one attachment metadata row scoped strictly to ownerID and localMsgID.
func (s *Store) GetAttachment(ctx context.Context, ownerID, localMsgID, attID string) (AttachmentMeta, error) {
	var a AttachmentMeta
	err := s.Cache().Read(ctx, func(tx *sql.Tx) error {
		var inl int
		err := tx.QueryRowContext(ctx, `
			SELECT id, owner_id, local_msg_id, filename, content_type, content_id, is_inline, size_bytes, blob_key
			FROM message_attachments
			WHERE owner_id = ? AND local_msg_id = ? AND id = ?`, ownerID, localMsgID, attID,
		).Scan(&a.ID, &a.OwnerID, &a.LocalMsgID, &a.Filename, &a.ContentType, &a.ContentID, &inl, &a.SizeBytes, &a.BlobKey)
		a.IsInline = inl != 0
		return err
	})
	return a, err
}

// GetCIDAttachment fetches an inline CID resource scoped strictly to ownerID and localMsgID.
func (s *Store) GetCIDAttachment(ctx context.Context, ownerID, localMsgID, cid string) (AttachmentMeta, error) {
	var a AttachmentMeta
	err := s.Cache().Read(ctx, func(tx *sql.Tx) error {
		var inl int
		err := tx.QueryRowContext(ctx, `
			SELECT id, owner_id, local_msg_id, filename, content_type, content_id, is_inline, size_bytes, blob_key
			FROM message_attachments
			WHERE owner_id = ? AND local_msg_id = ? AND content_id = ? LIMIT 1`, ownerID, localMsgID, cid,
		).Scan(&a.ID, &a.OwnerID, &a.LocalMsgID, &a.Filename, &a.ContentType, &a.ContentID, &inl, &a.SizeBytes, &a.BlobKey)
		a.IsInline = inl != 0
		return err
	})
	return a, err
}

// CountViews returns unread counts for Inbox and totals for Later and screening.
// A present Inbox key with a zero count means it contains only read mail.
func (s *Store) CountViews(ctx context.Context, ownerID, areaID string) (map[string]int, error) {
	counts := make(map[string]int)
	allAreas := areaID == "" || areaID == "all"
	err := s.Cache().Read(ctx, func(tx *sql.Tx) error {
		var (
			rows *sql.Rows
			err  error
		)
		if allAreas {
			rows, err = tx.QueryContext(ctx,
				`SELECT view,
				        SUM(CASE WHEN view = 'inbox' THEN CASE WHEN unread = 1 THEN 1 ELSE 0 END ELSE 1 END)
				 FROM messages
				 WHERE owner_id = ? AND view IN ('inbox', 'later', 'screening')
				 GROUP BY view`, ownerID)
		} else {
			rows, err = tx.QueryContext(ctx,
				`SELECT view,
				        SUM(CASE WHEN view = 'inbox' THEN CASE WHEN unread = 1 THEN 1 ELSE 0 END ELSE 1 END)
				 FROM messages
				 WHERE owner_id = ? AND area_id = ? AND view IN ('inbox', 'later', 'screening')
				 GROUP BY view`, ownerID, areaID)
		}
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var v string
			var n int
			if err := rows.Scan(&v, &n); err != nil {
				return err
			}
			counts[v] = n
		}
		return rows.Err()
	})
	return counts, err
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanMessage(rows *sql.Rows) (CachedMessage, error) { return scanMessageRow(rows) }

func scanMessageRow(s rowScanner) (CachedMessage, error) {
	var m CachedMessage
	var hasAtt, unread, isSent int
	err := s.Scan(
		&m.LocalMsgID, &m.OwnerID, &m.AccountID, &m.ConversationID, &m.RFCMessageID, &m.InReplyTo,
		&m.SenderName, &m.SenderEmail, &m.DeliveredTo, &m.AttributionConfidence, &m.MatchedRuleID,
		&m.MatchedRulePattern, &m.AttributionEvidence,
		&m.AreaID, &m.View, &m.Subject, &m.Preview, &m.BodyText, &m.SanitizedHTML, &m.BlockedRemoteImages,
		&m.RawBlobKey, &m.ReplyToHeader, &m.ToHeader, &m.CcHeader, &m.ReferencesHdr, &hasAtt, &unread, &isSent, &m.ReceivedAt,
		&m.DeferUntil, &m.DeferLabel, &m.SenderReviewState,
	)
	m.HasAttachments = hasAtt != 0
	m.Unread = unread != 0
	m.IsSent = isSent != 0
	return m, err
}

// formatFTSQuery quotes user tokens safely for FTS5 prefix search so punctuation cannot cause syntax errors.
func formatFTSQuery(raw string) string {
	fields := strings.Fields(raw)
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		clean := strings.ReplaceAll(f, `"`, "")
		if clean == "" {
			continue
		}
		out = append(out, `"`+clean+`"*`)
	}
	if len(out) == 0 {
		return `""`
	}
	return strings.Join(out, " AND ")
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
