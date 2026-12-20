package storage

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Editor is also embedded in the immutable send snapshot. The old address
// arrays remain readable for pre-M5 drafts; raw fields can be incomplete.
type Editor struct {
	Mode, Source, To, Cc, Bcc, Signature, Quote string
	SignatureEdited                             bool
	Omitted                                     string // oversized files not retained in the message cache
	Files                                       []AttachmentMeta
}

func (e Editor) Value() (driver.Value, error) { b, err := json.Marshal(e); return string(b), err }
func (e *Editor) Scan(src any) error          { return json.Unmarshal([]byte(fmt.Sprint(src)), e) }

var ErrDraftConflict = errors.New("draft changed in another tab or was closed; your edits are still here")

func checkDraft(ctx context.Context, tx *sql.Tx, owner, id string, expected *int64) error {
	var rev int64
	var actor string
	err := tx.QueryRowContext(ctx, `SELECT owner_id,revision FROM drafts WHERE id=? UNION ALL SELECT owner_id,-1 FROM closed_drafts WHERE owner_id=? AND id=? LIMIT 1`, id, owner, id).Scan(&actor, &rev)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if rev < 0 || (actor != "" && actor != owner) || (expected != nil && *expected != rev) {
		return ErrDraftConflict
	}
	return nil
}
func closeDraft(ctx context.Context, tx *sql.Tx, owner, id string, expected *int64) error {
	if err := checkDraft(ctx, tx, owner, id, expected); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO closed_drafts VALUES(?,?,coalesce((SELECT revision FROM drafts WHERE owner_id=? AND id=?),0))`, owner, id, owner, id); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM drafts WHERE owner_id=? AND id=?`, owner, id)
	return err
}
func (s *Store) DiscardDraft(ctx context.Context, owner, id string, expected *int64) error {
	return s.Durable.Write(ctx, func(tx *sql.Tx) error { return closeDraft(ctx, tx, owner, id, expected) })
}

// StageFile hands the browser an opaque, owner-scoped handle, never a blob
// key. Unfinished uploads expire even if the browser vanishes before Save.
func (s *Store) StageFile(ctx context.Context, owner string, f AttachmentMeta) (AttachmentMeta, error) {
	f.OwnerID = owner
	if f.ID == "" {
		f.ID = newM3ID("file")
	}
	err := s.Durable.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO editor_files VALUES(?,?,?,?,?,?,?) ON CONFLICT(id) DO NOTHING`, f.ID, owner, f.Filename, f.ContentType, f.SizeBytes, f.BlobKey, time.Now().Add(24*time.Hour).Unix())
		return err
	})
	return f, err
}
func (s *Store) EditorFile(ctx context.Context, owner, id string) (AttachmentMeta, error) {
	f := AttachmentMeta{ID: id, OwnerID: owner}
	err := s.Durable.Read(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT filename,media_type,size_bytes,blob_key FROM editor_files WHERE id=? AND owner_id=?`, id, owner).Scan(&f.Filename, &f.ContentType, &f.SizeBytes, &f.BlobKey)
	})
	return f, err
}
func pinFiles(ctx context.Context, tx *sql.Tx, owner string, files []AttachmentMeta) error {
	for _, f := range files {
		res, err := tx.ExecContext(ctx, `UPDATE editor_files SET staged_until=0 WHERE id=? AND owner_id=? AND blob_key=?`, f.ID, owner, f.BlobKey)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return errors.New("attachment expired; please attach it again")
		}
	}
	return nil
}
func (s *Store) reapFiles(ctx context.Context) error {
	return s.Durable.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM editor_files WHERE staged_until <= ? AND id NOT IN (
 SELECT json_extract(f.value,'$.ID') FROM drafts d,json_each(d.editor,'$.Files') f WHERE f.type='object'
 UNION ALL SELECT json_extract(f.value,'$.ID') FROM outbound_operations o,json_each(nullif(o.draft_snapshot,''),'$.Editor.Files') f WHERE f.type='object')`, time.Now().Unix())
		return err
	})
}

func (s *Store) SetAreaFrom(ctx context.Context, owner, area, address string) error {
	return s.Durable.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE areas SET default_send_address_id=? WHERE owner_id=? AND id=?`, address, owner, area)
		return err
	})
}

type Correspondent struct{ Name, Email string }

func (s *Store) Suggest(ctx context.Context, owner, token string) ([]Correspondent, error) {
	var out []Correspondent
	seen := map[string]bool{}
	add := func(name, email string) {
		email = strings.ToLower(email)
		if email != "" && !seen[email] && len(out) < 6 {
			out = append(out, Correspondent{name, email})
			seen[email] = true
		}
	}
	err := s.Durable.Read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT r.value FROM outbound_operations o,json_each(o.rcpt_json) r WHERE o.owner_id=? AND o.status='sent' AND instr(lower(r.value),?)>0 GROUP BY r.value ORDER BY max(o.created_at) DESC LIMIT 6`, owner, token)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var addr string
			if err := rows.Scan(&addr); err != nil {
				return err
			}
			add("", addr)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	err = s.Cache().Read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT sender_name,sender_email FROM messages WHERE owner_id=? AND is_sent=0 AND instr(lower(sender_name||' '||sender_email),?)>0 GROUP BY sender_email ORDER BY max(received_at) DESC LIMIT 12`, owner, token)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var c Correspondent
			if err := rows.Scan(&c.Name, &c.Email); err != nil {
				return err
			}
			add(c.Name, c.Email)
		}
		return rows.Err()
	})
	return out, err
}
