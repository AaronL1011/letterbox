package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/mail"
	"strings"
	"time"
)

type Correspondent struct{ Name, Email string }

func usableRecipient(email string) bool {
	parsed, err := mail.ParseAddress(email)
	return err == nil && parsed.Address == email && !strings.ContainsAny(email, "\r\n,; <>")
}

// Replaying the same Sent folder after a cache rebuild must neither advance
// recency nor replace a known name with the bare address from a Sent copy.
func rememberRecipient(ctx context.Context, tx *sql.Tx, owner, account string, c Correspondent, when int64, visible bool) error {
	email := strings.ToLower(strings.TrimSpace(c.Email))
	if !usableRecipient(email) {
		return nil
	}
	name := strings.TrimSpace(c.Name)
	if strings.EqualFold(name, email) || strings.ContainsAny(name, "\r\n") {
		name = ""
	}
	var named int64
	if name != "" {
		named = when
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO recipient_history(owner_id,account_id,email,name,name_key,name_at,last_used,visible)
		VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(owner_id,account_id,email) DO UPDATE SET
		last_used=max(last_used,excluded.last_used), visible=max(visible,excluded.visible),
		name=CASE WHEN excluded.name!='' AND excluded.name_at>=name_at THEN excluded.name ELSE name END,
		name_key=CASE WHEN excluded.name!='' AND excluded.name_at>=name_at THEN excluded.name_key ELSE name_key END,
		name_at=max(name_at,excluded.name_at)`, owner, account, email, name, strings.ToLower(name), named, when, visible)
	return err
}

func recipientNames(fields ...string) map[string]string {
	names := map[string]string{}
	for _, raw := range fields {
		if raw == "" {
			continue
		}
		list, err := mail.ParseAddressList(raw)
		if err != nil {
			list, _ = mail.ParseAddressList(strings.ReplaceAll(raw, ";", ","))
		}
		for _, a := range list {
			email := strings.ToLower(a.Address)
			if names[email] == "" || a.Name != "" {
				names[email] = a.Name
			}
		}
	}
	return names
}

// Only successful SMTP delivery teaches the composer. The send snapshot
// contains display names until the same transaction clears it. APPEND retries
// see an already-sent operation and don't count as fresh correspondence.
func rememberOutbound(ctx context.Context, tx *sql.Tx, id string, when int64) error {
	var owner, account, recipients, snapshot string
	err := tx.QueryRowContext(ctx, `SELECT owner_id,account_id,rcpt_json,draft_snapshot FROM outbound_operations WHERE id=? AND status!='sent'`, id).Scan(&owner, &account, &recipients, &snapshot)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var emails []string
	var d Draft
	// Legacy snapshots may lack raw fields. A missing name must not turn
	// accepted mail into a failed delivery, nor disclose a blind recipient.
	if !json.Valid([]byte(recipients)) {
		return nil
	}
	_ = json.Unmarshal([]byte(recipients), &emails)
	_ = json.Unmarshal([]byte(snapshot), &d)
	visible := recipientNames(d.Editor.To, d.Editor.Cc)
	blind := recipientNames(d.Editor.Bcc)
	for _, email := range emails {
		name, ok := visible[email]
		if !ok {
			name = blind[email]
		}
		if err := rememberRecipient(ctx, tx, owner, account, Correspondent{name, email}, when, ok); err != nil {
			return err
		}
	}
	return nil
}

// IndexSentRecipients consumes the upgrade backlog and newly synced Sent mail
// in bounded transactions. A crash after the durable upsert can safely replay.
func (s *Store) IndexSentRecipients(ctx context.Context, owner string) error {
	type sent struct{ id, account, to, cc, date string }
	const limit = 128
	for {
		var batch []sent
		err := s.Cache().Read(ctx, func(tx *sql.Tx) error {
			rows, err := tx.QueryContext(ctx, `SELECT m.local_msg_id,m.account_id,m.to_header,m.cc_header,m.received_at FROM pending_sent_recipients p JOIN messages m USING(owner_id,local_msg_id) WHERE p.owner_id=? AND m.is_sent=1 LIMIT ?`, owner, limit)
			if err != nil {
				return err
			}
			defer func() { _ = rows.Close() }()
			for rows.Next() {
				var m sent
				if err := rows.Scan(&m.id, &m.account, &m.to, &m.cc, &m.date); err != nil {
					return err
				}
				batch = append(batch, m)
			}
			return rows.Err()
		})
		if err != nil || len(batch) == 0 {
			return err
		}
		err = s.Durable.Write(ctx, func(tx *sql.Tx) error {
			for _, m := range batch {
				at, _ := time.Parse(time.RFC3339, m.date)
				for email, name := range recipientNames(m.to, m.cc) {
					if err := rememberRecipient(ctx, tx, owner, m.account, Correspondent{name, email}, max(0, at.Unix()), true); err != nil {
						return err
					}
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		err = s.Cache().Write(ctx, func(tx *sql.Tx) error {
			for _, m := range batch {
				if _, err := tx.ExecContext(ctx, `DELETE FROM pending_sent_recipients WHERE owner_id=? AND local_msg_id=? AND EXISTS(SELECT 1 FROM messages WHERE local_msg_id=? AND to_header=? AND cc_header=?)`, owner, m.id, m.id, m.to, m.cc); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil || len(batch) < limit {
			return err
		}
	}
}

// Suggest returns owner-private recents on focus, and also matches incoming
// correspondents when searching. Incoming names never replace sent names.
func (s *Store) Suggest(ctx context.Context, owner, token string) ([]Correspondent, error) {
	token = strings.ToLower(strings.TrimSpace(token))
	if err := s.IndexSentRecipients(ctx, owner); err != nil {
		return nil, err
	}
	var out []Correspondent
	seen := map[string]int{}
	add := func(c Correspondent) {
		c.Email = strings.ToLower(strings.TrimSpace(c.Email))
		if !usableRecipient(c.Email) {
			return
		}
		if idx, ok := seen[c.Email]; ok {
			if out[idx].Name == "" {
				out[idx].Name = c.Name
			}
			return
		}
		if len(out) < 6 {
			seen[c.Email] = len(out)
			out = append(out, c)
		}
	}
	err := s.Durable.Read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT name,email FROM recipient_history
			WHERE owner_id=?1 AND ((?2='' AND visible=1) OR
			(?2 != '' AND (instr(email,?2)>0 OR instr(name_key,?2)>0)))
			ORDER BY last_used DESC,name_at DESC,email LIMIT 24`, owner, token)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var c Correspondent
			if err := rows.Scan(&c.Name, &c.Email); err != nil {
				return err
			}
			add(c)
		}
		return rows.Err()
	})
	if err != nil || token == "" {
		return out, err
	}
	err = s.Cache().Read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT sender_name,sender_email FROM messages
			WHERE owner_id=? AND is_sent=0 AND view!='screening' AND sender_review_state!='declined'
			AND instr(lower(sender_name||' '||sender_email),?)>0
			GROUP BY sender_email ORDER BY max(received_at) DESC LIMIT 12`, owner, token)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var c Correspondent
			if err := rows.Scan(&c.Name, &c.Email); err != nil {
				return err
			}
			add(c)
		}
		return rows.Err()
	})
	return out, err
}
