package syncer

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/aaronl1011/letterbox/internal/mail/accounts"
)

// AliasFolder keeps remote observations separate from completed work. Low..High
// is the contiguous range inspected, including UIDs deliberately not imported.
type AliasFolder struct {
	FolderInfo
	Candidates                     []string
	Choice, Excluded, Problem      string
	Missing                        bool
	Checked, Polled, RetryAt       int64
	Completed                      FolderStamp
	Signature                      string
	Low, High                      uint32
	Remaining, Matched, Unresolved int
}

type AliasReport struct {
	Enabled    bool `json:"-"`
	Compatible bool `json:"-"`
	Checked    int64
	Problem    string
	ListFailed bool
	Backlog    bool
	Folders    map[string]*AliasFolder
}

func (r AliasReport) Matched() int {
	n := 0
	for _, f := range r.Folders {
		if f.active() && f.Matched > 0 {
			n++
		}
	}
	return n
}

type aliasPreference struct {
	choice   string
	revision int64
}

func (m *Manager) aliasPreferences(ctx context.Context, a accounts.Account) (map[string]aliasPreference, error) {
	choices := make(map[string]aliasPreference)
	err := m.store.Durable.Read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT name,choice,revision FROM alias_preferences WHERE owner_id=? AND account_id=?`, a.OwnerID, a.ID)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var name string
			var choice aliasPreference
			if err := rows.Scan(&name, &choice.choice, &choice.revision); err != nil {
				return err
			}
			choices[name] = choice
		}
		return rows.Err()
	})
	return choices, err
}

func (m *Manager) readAliasReport(ctx context.Context, a accounts.Account) (AliasReport, error) {
	r := AliasReport{Folders: make(map[string]*AliasFolder)}
	err := m.store.Cache().Read(ctx, func(tx *sql.Tx) error {
		var raw string
		err := tx.QueryRowContext(ctx, `SELECT snapshot FROM alias_scans WHERE owner_id=? AND account_id=?`, a.OwnerID, a.ID).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		return json.Unmarshal([]byte(raw), &r)
	})
	return r, err
}

func (m *Manager) saveAliasReport(ctx context.Context, a accounts.Account, r AliasReport) error {
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return m.store.Cache().Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO alias_scans(owner_id,account_id,snapshot) VALUES(?,?,?) ON CONFLICT(owner_id,account_id) DO UPDATE SET snapshot=excluded.snapshot`, a.OwnerID, a.ID, string(raw))
		return err
	})
}

func (m *Manager) AliasStatus(ctx context.Context, owner, id string) (AliasReport, error) {
	a, err := m.accts.Get(ctx, owner, id)
	if err != nil {
		return AliasReport{}, err
	}
	r, err := m.readAliasReport(ctx, a)
	if err != nil {
		return r, err
	}
	choices, err := m.aliasPreferences(ctx, a)
	if err != nil {
		return r, err
	}
	rules, err := m.addrs.ListRulesByAccount(ctx, owner, id)
	if err != nil {
		return r, err
	}
	r.Enabled = choices[""].choice == "on"
	r.Compatible = len(aliasCandidates(id, "example", rules)) > 0
	for name, f := range r.Folders {
		plan := planAlias(a, f.FolderInfo, rules, choices[name].choice)
		f.Choice, f.Candidates, f.Excluded = plan.Choice, plan.Candidates, plan.Excluded
	}
	return r, nil
}

// SetAliasChoice accepts only folders previously listed for this owner and
// concrete candidates still covered by a rule. It never issues IMAP commands.
func (m *Manager) SetAliasChoice(ctx context.Context, owner, id, name, choice string) error {
	r, err := m.AliasStatus(ctx, owner, id)
	if err != nil {
		return err
	}
	if name == "" {
		if choice != "off" && (choice != "on" || !r.Compatible) {
			return errors.New("add a wildcard or plus-tag rule first")
		}
	} else {
		f := r.Folders[name]
		if !r.Enabled || f == nil || f.Excluded != "" || f.Missing || (choice != "" && choice != "ignore" && !slices.Contains(f.Candidates, choice)) {
			return errors.New("folder or address no longer available")
		}
	}
	err = m.store.Durable.Write(ctx, func(tx *sql.Tx) error {
		if choice == "off" || name != "" {
			var pending bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM remote_mutations m JOIN identity_ledger i USING(owner_id,account_id,local_msg_id)
				LEFT JOIN alias_returns r USING(owner_id,account_id,local_msg_id) JOIN accounts a ON a.id=m.account_id AND a.owner_id=m.owner_id
				WHERE m.owner_id=? AND m.account_id=? AND m.status='pending'
				AND ((i.mailbox_name NOT IN ('INBOX',a.sent_mailbox,a.archive_mailbox) AND (?='' OR i.mailbox_name=?))
				OR (m.op='unarchive' AND r.name IS NOT NULL AND (?='' OR r.name=?))))`, owner, id, name, name, name, name).Scan(&pending); err != nil {
				return err
			}
			if pending {
				return errors.New("finish syncing pending folder actions before changing this setting")
			}
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO alias_preferences(owner_id,account_id,name,choice) VALUES(?,?,?,?) ON CONFLICT(owner_id,account_id,name) DO UPDATE SET choice=excluded.choice,revision=revision+1 WHERE choice!=excluded.choice`, owner, id, name, choice)
		return err
	})
	if err != nil {
		return err
	}
	if name != "" && choice != "ignore" {
		_, err = m.ReattributeAccount(ctx, owner, id)
		return err
	}
	defer m.TriggerSync(id)
	if choice == "off" || choice == "ignore" {
		pass := syncPass{manager: m, account: accounts.Account{OwnerID: owner, ID: id}}
		defer pass.publish()
		for folder, f := range r.Folders {
			if (name == "" || name == folder) && (f.Matched > 0 || f.Problem != "") {
				if err := pass.retireFolder(ctx, folder); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// Forget only this source's cache rows. The durable ledger and user decisions
// survive; the membership trigger prunes content only after the last copy goes.
func (p *syncPass) retireFolder(ctx context.Context, name string) error {
	a := p.account
	return p.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM message_memberships WHERE owner_id=? AND account_id=? AND mailbox_id IN (SELECT id FROM mailboxes WHERE owner_id=? AND account_id=? AND name=? AND special_use='alias')`, a.OwnerID, a.ID, a.OwnerID, a.ID, name)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM mailboxes WHERE owner_id=? AND account_id=? AND name=? AND special_use='alias'`, a.OwnerID, a.ID, name)
		return err
	})
}

func (m *Manager) aliasReturn(ctx context.Context, a accounts.Account, id string) (string, uint32, error) {
	var name string
	var validity uint32
	err := m.store.Durable.Read(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT name,uidvalidity FROM alias_returns WHERE owner_id=? AND account_id=? AND local_msg_id=?`, a.OwnerID, a.ID, id).Scan(&name, &validity)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, nil
	}
	return name, validity, err
}

// RestoreUnavailable lets the reader offer an explicit INBOX alternative.
func (m *Manager) RestoreUnavailable(ctx context.Context, owner, account, id string) (bool, error) {
	name, validity, err := m.aliasReturn(ctx, accounts.Account{ID: account, OwnerID: owner}, id)
	if err != nil || name == "" {
		return false, err
	}
	r, err := m.AliasStatus(ctx, owner, account)
	if err != nil {
		return false, err
	}
	f := r.Folders[name]
	return !r.Enabled || !f.active() || f.Completed.Validity != validity || f.Problem != "" || r.ListFailed, nil
}

func (f *AliasFolder) failed() {
	f.Problem = "Could not check this folder. Retrying."
	f.RetryAt = time.Now().Add(time.Minute).Unix()
}
